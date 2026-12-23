/*
 * Copyright 2026 InfAI (CC SES)
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *    http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	devicerepomodel "github.com/SENERGY-Platform/device-repository/v3/lib/model"
)

// The messages of device-repository and permissions-v2 on device-groups and devices only queue a
// read of the device group or device (dependency_refreshes); a loop on every replica claims what
// is due and reads it (DEP-13). Many messages for the same resource become one read, a message
// during a read makes it read again, and a read that fails is repeated with backoff.

// dependencyClaim is how long a replica holds the reads it claimed; a group is read once per
// owner of the versions that list it, each read bounded by the timeout of device-repository
const dependencyClaim = 5 * time.Minute

// dependencyRefreshBatch is how many reads one claim takes
const dependencyRefreshBatch = 20

// dependencyBackoff is the first wait after a failed read; it doubles up to the recheck interval
const dependencyBackoff = 10 * time.Second

// DeviceGroupAnnounced follows a message on device-groups (PUT, DELETE, RIGHTS) for the lists
// that name the group: a DELETE marks their entries deleted at once, any message queues a read.
// It calls no other service.
func (this *Controller) DeviceGroupAnnounced(ctx context.Context, command string, groupId string) error {
	if this.dependencies == nil {
		return nil
	}
	listed := false
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if listed, err = tx.HasDependenciesOn(model.ResourceKindDeviceGroups, groupId, true); err != nil || !listed {
			return err
		}
		if command == "DELETE" {
			if err = markDeleted(tx, model.ResourceKindDeviceGroups, groupId, time.Now()); err != nil {
				return err
			}
		}
		return this.enqueue(tx, model.ResourceKindDeviceGroups, groupId, false)
	})
	if err != nil || !listed || command != "DELETE" {
		return err
	}
	return this.setDefects(ctx, model.ResourceKindDeviceGroups, groupId, endFresh, func(store.Dependency) (string, bool) { return model.DefectDeleted, true })
}

// DeviceAnnounced follows a message on devices for the lists: a DELETE marks the direct entries
// of the device deleted at once; DELETE and RIGHTS of a device that lists name queue a read of
// the groups that have it as a member. Whether a directly selected device is still usable after
// RIGHTS is left to SNRGY-3936. It calls no other service.
func (this *Controller) DeviceAnnounced(ctx context.Context, command string, deviceId string) error {
	if this.dependencies == nil || (command != "DELETE" && command != "RIGHTS") {
		return nil
	}
	direct := false
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if direct, err = tx.HasDependenciesOn(model.ResourceKindDevices, deviceId, true); err != nil {
			return err
		}
		listed, err := tx.HasDependenciesOn(model.ResourceKindDevices, deviceId, false)
		if err != nil {
			return err
		}
		if command == "DELETE" && listed {
			if err = markDeleted(tx, model.ResourceKindDevices, deviceId, time.Now()); err != nil {
				return err
			}
		}
		if !listed {
			return nil
		}
		return this.enqueue(tx, model.ResourceKindDevices, deviceId, false)
	})
	if err != nil || !direct || command != "DELETE" {
		return err
	}
	return this.setDefects(ctx, model.ResourceKindDevices, deviceId, endFresh, func(store.Dependency) (string, bool) { return model.DefectDeleted, true })
}

// markDeleted confirms the deletion of a device group or device, keeping the earlier 404
func markDeleted(tx *store.Tx, kind string, id string, now time.Time) error {
	state, _, err := tx.GetDependencyRefresh(kind, id)
	if err != nil {
		return err
	}
	return tx.SetDependencyResourceState(kind, id, state.MissingSince, &now)
}

// enqueue queues a read after the delay of the settings
func (this *Controller) enqueue(tx *store.Tx, kind string, id string, quiet bool) error {
	return tx.EnqueueDependencyRefresh(kind, id, time.Now().Add(this.dependencies.settings.Delay), quiet)
}

// RunDependencyRefreshes reads what is due every poll and, once per recheck interval for all
// replicas together, queues a read of the device groups and devices with defective entries, so
// that a repair is noticed without a message, until ctx is done.
func (this *Controller) RunDependencyRefreshes(ctx context.Context, poll time.Duration) {
	if this.dependencies == nil || poll <= 0 {
		return
	}
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	// asked more often than the interval, so that one replica queues it close to it; the database
	// lets one of them do it per interval
	every := this.dependencies.settings.Recheck / 4
	var lastAsked time.Time
	for {
		now := time.Now()
		if now.Sub(lastAsked) >= every {
			lastAsked = now
			if err := this.RecheckDependencies(ctx, now); err != nil && ctx.Err() == nil {
				this.dependencies.logger.WarnContext(ctx, "defective dependencies not queued for a read", "error", err)
			}
		}
		if err := this.ProcessDependencyRefreshes(ctx, now); err != nil && ctx.Err() == nil {
			this.dependencies.logger.WarnContext(ctx, "dependency reads incomplete, repeated later", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RecheckDependencies queues a quiet read of every device group and device with a defective direct
// entry and of every group with a defective member, due at now, and removes the state of
// resources no list names any more; once per recheck interval for all replicas together, a call
// before that does nothing. A quiet read only marks: what it finds ends no instance.
func (this *Controller) RecheckDependencies(ctx context.Context, now time.Time) error {
	if this.dependencies == nil {
		return nil
	}
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		claimed, err := tx.ClaimDependencyRecheck(now, this.dependencies.settings.Recheck)
		if err != nil || !claimed {
			return err
		}
		defective, err := tx.DefectiveResources()
		if err != nil {
			return err
		}
		for _, r := range defective {
			if err = tx.EnqueueDependencyRefresh(r.Kind, r.Id, now, true); err != nil {
				return err
			}
		}
		return tx.RemoveUnlistedDependencyRefreshes()
	})
}

// ProcessDependencyRefreshes claims the reads due at now and does them; now is a parameter so
// that tests can let time pass.
func (this *Controller) ProcessDependencyRefreshes(ctx context.Context, now time.Time) error {
	if this.dependencies == nil {
		return nil
	}
	var claimed []store.DependencyRefresh
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		claimed, err = tx.ClaimDependencyRefreshes(now, now.Add(dependencyClaim), dependencyRefreshBatch)
		return err
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range claimed {
		var err error
		switch r.Kind {
		case model.ResourceKindDeviceGroups:
			err = this.refreshGroup(ctx, r, now)
		case model.ResourceKindDevices:
			err = this.refreshDevice(ctx, r, now)
		default:
			err = this.store.Tx(ctx, func(tx *store.Tx) error { return tx.FinishDependencyRefresh(r, nil, 0) })
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%v %v: %w", r.Kind, r.ResourceId, err))
		}
	}
	return errors.Join(errs...)
}

// backoff is when to read again after attempts failed reads
func (this *Controller) backoff(now time.Time, attempts int) time.Time {
	wait := dependencyBackoff
	for i := 1; i < attempts && wait < this.dependencies.settings.Recheck; i++ {
		wait *= 2
	}
	return now.Add(min(wait, this.dependencies.settings.Recheck))
}

// current reports whether no enqueue overtook the claimed read; otherwise its result is not
// written and the next read decides
func current(tx *store.Tx, claimed store.DependencyRefresh) (bool, error) {
	now, _, err := tx.GetDependencyRefresh(claimed.Kind, claimed.ResourceId)
	return err == nil && now.Generation == claimed.Generation, err
}

// refreshGroup reads a device group, with the token of the engine for the devices stored in it
// and with the token of each owner of the versions that list it for those the owner may use, and
// writes what it learned: the members, a member the owner may not use (no_access), no usable
// member at all, which is a defect of the group, and the existence. A 404 is a deletion only
// after a DELETE message or a second 404 at least the recheck interval later; a read that fails
// changes nothing.
func (this *Controller) refreshGroup(ctx context.Context, claimed store.DependencyRefresh, now time.Time) error {
	var entries []store.Dependency
	owners := map[string]string{}
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if entries, err = tx.DependenciesOn(model.ResourceKindDeviceGroups, claimed.ResourceId, true); err != nil {
			return err
		}
		for _, e := range entries {
			if _, ok := owners[e.DeploymentId]; ok {
				continue
			}
			d, err := tx.GetDeployment(e.DeploymentId, false)
			if err != nil && !isNotFound(err) {
				return err
			}
			owners[e.DeploymentId] = d.Owner
		}
		return nil
	})
	if err != nil {
		return err
	}
	source := this.dependencies
	reads := map[string]groupRead{}
	var unknown []error
	found, missing := false, false
	if len(entries) > 0 {
		stored, haveStored := source.readStored(ctx, claimed.ResourceId)
		for _, deploymentId := range sortedKeys(owners) {
			owner := owners[deploymentId]
			if _, done := reads[owner]; done || owner == "" {
				continue
			}
			read := stored
			if !haveStored || stored.state == readFound {
				read = combine(stored, haveStored, source.readUsable(ctx, owner, claimed.ResourceId))
			}
			reads[owner] = read
			switch read.state {
			case readFound:
				found = true
			case readMissing:
				missing = true
			default:
				if read.err == nil {
					read.err = errors.New("no device-repository")
				}
				unknown = append(unknown, read.err)
			}
		}
	}
	missingSince, deletedAt := claimed.MissingSince, claimed.DeletedAt
	var next *time.Time
	switch {
	case found:
		missingSince, deletedAt = nil, nil
	case missing && deletedAt == nil && missingSince == nil:
		missingSince = &now
		recheck := now.Add(source.settings.Recheck)
		next = &recheck
	case missing && deletedAt == nil && now.Sub(*missingSince) >= source.settings.Recheck:
		deletedAt = &now
	case missing && deletedAt == nil:
		recheck := missingSince.Add(source.settings.Recheck)
		next = &recheck
	}
	attempts := 0
	if len(unknown) > 0 {
		attempts = claimed.Attempts + 1
		retry := this.backoff(now, attempts)
		if next == nil || next.After(retry) {
			next = &retry
		}
		source.logger.WarnContext(ctx, "device group of dependency lists not read, read again later", "device_group_id", claimed.ResourceId, "attempts", attempts, "error", errors.Join(unknown...))
	}
	byDeployment := map[string][]store.Dependency{}
	for _, e := range entries {
		byDeployment[e.DeploymentId] = append(byDeployment[e.DeploymentId], e)
	}
	var errs []error
	overtaken, confirm := false, false
	for _, deploymentId := range sortedKeys(byDeployment) {
		read := reads[owners[deploymentId]]
		if read.state != readFound && deletedAt == nil {
			continue
		}
		err := this.store.Tx(ctx, func(tx *store.Tx) error {
			if ok, err := current(tx, claimed); err != nil || !ok {
				overtaken = err == nil
				return err
			}
			d, err := tx.GetDeployment(deploymentId, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			states, groupDefect := []store.Member(nil), model.DefectDeleted
			if read.state == readFound {
				deleted, err := tx.DeletedResources(model.ResourceKindDevices, read.members)
				if err != nil {
					return err
				}
				states, groupDefect = memberStates(read, deleted)
			}
			// ends: defects confirmed by this read after a change; quiet: found by a first read or
			// a quiet one, which only mark
			ends, quiet := map[int][]store.Dependency{}, map[int][]store.Dependency{}
			for _, e := range byDeployment[deploymentId] {
				entry, err := tx.GetDependency(e.Id)
				if isNotFound(err) {
					continue
				}
				if err != nil {
					return err
				}
				if _, err = tx.SyncMembers(entry, states, now); err != nil {
					return err
				}
				observedBefore, before := entry.ObservedAt != nil, entry.Defect
				if read.state == readFound {
					entry.Name = read.name
					observed := now
					entry.ObservedAt = &observed
				}
				fresh := observedBefore && !claimed.Quiet
				switch {
				case groupDefect == "":
					setDefect(&entry, "", now)
					entry.Unconfirmed = false
				case groupDefect == model.DefectDeleted:
					// confirmed already: a DELETE message or two 404 a recheck interval apart
					entry.Unconfirmed = false
					if setDefect(&entry, groupDefect, now) {
						if fresh {
							ends[entry.Version] = append(ends[entry.Version], entry)
						} else {
							quiet[entry.Version] = append(quiet[entry.Version], entry)
						}
					}
				case before == "":
					// a change: marked now, it ends instances once a second read confirms it
					setDefect(&entry, groupDefect, now)
					if fresh {
						entry.Unconfirmed = true
						confirm = true
					} else {
						quiet[entry.Version] = append(quiet[entry.Version], entry)
					}
				case entry.Unconfirmed && before == groupDefect:
					entry.Unconfirmed = false
					ends[entry.Version] = append(ends[entry.Version], entry)
				case entry.Unconfirmed:
					// another reason: one more read
					setDefect(&entry, groupDefect, now)
					confirm = true
				default:
					setDefect(&entry, groupDefect, now)
				}
				entry.UpdatedAt = now
				if err = tx.UpdateDependency(entry); err != nil {
					return err
				}
			}
			for _, version := range sortedVersions(quiet) {
				if err := this.endWithDefects(tx, d, version, quiet[version], endQuiet); err != nil {
					return err
				}
			}
			return this.carryDefects(tx, d, ends, endFresh)
		})
		errs = append(errs, err)
		if overtaken || err != nil {
			break
		}
	}
	errs = append(errs, this.store.Tx(ctx, func(tx *store.Tx) error {
		if ok, err := current(tx, claimed); err != nil {
			return err
		} else if ok && !overtaken {
			if err = tx.SetDependencyResourceState(model.ResourceKindDeviceGroups, claimed.ResourceId, missingSince, deletedAt); err != nil {
				return err
			}
		}
		if confirm && !overtaken {
			// the second read, after the delay of a message, stays a read a message asked for
			again := now.Add(source.settings.Delay)
			if next == nil || next.After(again) {
				next = &again
			}
		}
		return tx.FinishDependencyRefresh(claimed, next, attempts)
	}))
	return errors.Join(errs...)
}

// refreshDevice queues a read of the device groups whose entries list a device as a member, e.g.
// after its rights changed; the members stay listed while the owner may not use them, so a
// regranted device is found that way. A device deleted by a DELETE message is usable again only
// once device-repository answers with it to the token of the engine.
func (this *Controller) refreshDevice(ctx context.Context, claimed store.DependencyRefresh, now time.Time) error {
	var memberOf []string
	var deletedDirect bool
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if memberOf, err = this.groupsWithMember(tx, claimed.ResourceId); err != nil {
			return err
		}
		direct, err := tx.DependenciesOn(model.ResourceKindDevices, claimed.ResourceId, true)
		deletedDirect = slices.ContainsFunc(direct, func(e store.Dependency) bool { return e.Defect == model.DefectDeleted })
		return err
	})
	if err != nil {
		return err
	}
	source := this.dependencies
	var unknown error
	exists := false
	if deletedDirect && source.groups != nil && source.adminToken != nil {
		token, err := source.adminToken()
		if err != nil {
			unknown = fmt.Errorf("token of the engine: %w", err)
		} else if _, err, code := source.groups.ReadDevice(ctx, claimed.ResourceId, token, devicerepomodel.READ); err == nil {
			exists = true
		} else if code != http.StatusNotFound {
			unknown = fmt.Errorf("device: %w", err)
		}
	}
	attempts := 0
	var next *time.Time
	if unknown != nil {
		attempts = claimed.Attempts + 1
		retry := this.backoff(now, attempts)
		next = &retry
		source.logger.WarnContext(ctx, "device of dependency lists not read, read again later", "device_id", claimed.ResourceId, "attempts", attempts, "error", unknown)
	}
	errs := []error{this.store.Tx(ctx, func(tx *store.Tx) error {
		ok, err := current(tx, claimed)
		if err != nil {
			return err
		}
		if ok {
			for _, groupId := range memberOf {
				if err = tx.EnqueueDependencyRefresh(model.ResourceKindDeviceGroups, groupId, now, claimed.Quiet); err != nil {
					return err
				}
			}
			if exists {
				if err = tx.SetDependencyResourceState(model.ResourceKindDevices, claimed.ResourceId, nil, nil); err != nil {
					return err
				}
			}
		}
		return tx.FinishDependencyRefresh(claimed, next, attempts)
	})}
	if exists {
		// only lifts, which ends nothing
		errs = append(errs, this.setDefects(ctx, model.ResourceKindDevices, claimed.ResourceId, endQuiet, func(e store.Dependency) (string, bool) {
			return "", e.Defect == model.DefectDeleted
		}))
	}
	return errors.Join(errs...)
}

// groupsWithMember lists the device groups whose entries list the device as a member
func (this *Controller) groupsWithMember(tx *store.Tx, deviceId string) (result []string, err error) {
	members, err := tx.DependenciesOn(model.ResourceKindDevices, deviceId, false)
	if err != nil {
		return nil, err
	}
	for _, m := range members {
		parent, err := tx.GetDependency(m.ParentId)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !slices.Contains(result, parent.ResourceId) {
			result = append(result, parent.ResourceId)
		}
	}
	slices.Sort(result)
	return result, nil
}
