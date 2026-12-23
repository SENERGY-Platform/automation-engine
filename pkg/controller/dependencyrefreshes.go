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
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	devicerepomodel "github.com/SENERGY-Platform/device-repository/v3/lib/model"
	permmodel "github.com/SENERGY-Platform/permissions-v2/pkg/model"
	"github.com/robfig/cron/v3"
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
// that name the group and the deployments whose events depend on it: a DELETE marks their entries
// deleted at once, any message queues a read, which derives the event descriptions again (DEP-08).
// It calls no other service. queued is false when it queued nothing, e.g. without the lists; the
// caller then derives the descriptions itself.
func (this *Controller) DeviceGroupAnnounced(ctx context.Context, command string, groupId string) (queued bool, err error) {
	if this.dependencies == nil {
		return false, nil
	}
	listed := false
	err = this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if listed, err = tx.HasDependenciesOn(model.ResourceKindDeviceGroups, groupId, true); err != nil {
			return err
		}
		if !listed {
			// a version without list, e.g. written by an engine before the lists, has events on it
			if deployments, err := tx.DeploymentsOfDeviceGroup(groupId); err != nil || len(deployments) == 0 {
				return err
			}
		}
		if listed && command == "DELETE" {
			if err = markDeleted(tx, model.ResourceKindDeviceGroups, groupId, time.Now()); err != nil {
				return err
			}
		}
		queued = true
		return this.enqueue(tx, model.ResourceKindDeviceGroups, groupId, false)
	})
	if err != nil || !listed || command != "DELETE" {
		return queued, err
	}
	return queued, this.setDefects(ctx, model.ResourceKindDeviceGroups, groupId, endFresh, func(store.Dependency) (string, bool) { return model.DefectDeleted, true })
}

// DeviceAnnounced follows a message on devices for the lists: a DELETE marks the direct entries
// of the device deleted at once; DELETE and RIGHTS of a device that lists name queue a read of
// it, which reads the right of the owners of the versions that select it directly and the groups
// that have it as a member, also as a member the owner may not use (SNRGY-3936). The content of
// the message is not trusted, a duplicate or a regrant only causes another read. It calls no
// other service.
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

// lastOccurrence is the last occurrence of schedule after since and at or before now, zero for
// none
func lastOccurrence(schedule cron.Schedule, since time.Time, now time.Time) (result time.Time) {
	for next := schedule.Next(since); !next.IsZero() && !next.After(now); next = schedule.Next(next) {
		result = next
	}
	return result
}

// lockOrder sorts resources by kind and id as Go compares strings, the order in which every
// transaction that queues several reads enqueues them: device groups before devices, ids in
// ascending bytes (the collation of Postgres may order differently), so that two of them lock the
// rows in the same order and do not deadlock
func lockOrder(resources []model.SelectedResource) []model.SelectedResource {
	result := slices.Clone(resources)
	slices.SortFunc(result, func(a, b model.SelectedResource) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Id, b.Id))
	})
	return result
}

// enqueue queues a read after the delay of the settings
func (this *Controller) enqueue(tx *store.Tx, kind string, id string, quiet bool) error {
	return tx.EnqueueDependencyRefresh(kind, id, time.Now().Add(this.dependencies.settings.Delay), quiet)
}

// RunDependencyRefreshes reads what is due every poll and, once per recheck interval for all
// replicas together, queues a read of the device groups and devices with defective entries, so
// that a repair is noticed without a message, and at every occurrence of the schedule of the
// access check a read of all of them (SNRGY-3936), until ctx is done.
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
	// the first access check is the next occurrence after the start
	accessSince := time.Now()
	for {
		now := time.Now()
		if now.Sub(lastAsked) >= every {
			lastAsked = now
			if err := this.RecheckDependencies(ctx, now); err != nil && ctx.Err() == nil {
				this.dependencies.logger.WarnContext(ctx, "defective dependencies not queued for a read", "error", err)
			}
		}
		if err := this.CheckDependencyAccess(ctx, accessSince, now); err != nil {
			if ctx.Err() == nil {
				this.dependencies.logger.WarnContext(ctx, "devices and device groups of the dependency lists not queued for the access check", "error", err)
			}
		} else {
			accessSince = now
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
		for _, r := range lockOrder(defective) {
			if err = tx.EnqueueDependencyRefresh(r.Kind, r.Id, now, true); err != nil {
				return err
			}
		}
		return tx.RemoveUnlistedDependencyRefreshes()
	})
}

// CheckDependencyAccess runs the access check when its schedule has an occurrence after since and
// at or before now: it queues a quiet read of every device group and device a direct entry of a
// list names, due at now, which reads the rights of the owners and the members again, so that a
// missed message or a right lost through a Keycloak group, which publishes nothing, is noticed
// (SNRGY-3936). Of several occurrences in between only the last runs; of the replicas exactly one
// runs an occurrence, and a replica that looks first after a later start runs none before it.
// With the check switched off it does nothing. A quiet read only marks: what it finds ends no
// instance.
func (this *Controller) CheckDependencyAccess(ctx context.Context, since time.Time, now time.Time) error {
	if this.dependencies == nil || this.dependencies.settings.AccessCheck == nil {
		return nil
	}
	occurrence := lastOccurrence(this.dependencies.settings.AccessCheck, since, now)
	if occurrence.IsZero() {
		return nil
	}
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		claimed, err := tx.ClaimDependencyAccessCheck(occurrence)
		if err != nil || !claimed {
			return err
		}
		resources, err := tx.DirectResources()
		if err != nil {
			return err
		}
		for _, r := range lockOrder(resources) {
			if err = tx.EnqueueDependencyRefresh(r.Kind, r.Id, now, true); err != nil {
				return err
			}
		}
		this.dependencies.logger.Info("devices and device groups of the dependency lists queued for the access check", "resources", len(resources))
		return nil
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
		case kindOwners:
			err = this.sendOwnerNotification(ctx, r, now)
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

// verdict is what a successful read means for the running instances of an entry it changed
type verdict int

const (
	// nothing ends
	verdictNone verdict = iota
	// confirmed: the running instances of the version end
	verdictEnds
	// found by a first read of the entry or a quiet one: it only marks (endsOnFirstSight)
	verdictQuiet
	// a change: marked now, it ends instances once a second read after the delay confirms it
	verdictConfirm
)

// judge sets on a direct entry the defect a successful read found, empty for none; fresh tells
// that the entry had been read successfully before and a message asked for this read. A deletion
// is confirmed already (a DELETE message or two 404 a recheck interval apart); any other defect a
// change caused ends instances only when a second read finds the same (DEP-14).
func judge(entry *store.Dependency, defect string, fresh bool, now time.Time) verdict {
	before := entry.Defect
	switch {
	case defect == "":
		setDefect(entry, "", now)
		entry.Unconfirmed = false
	case defect == model.DefectDeleted:
		entry.Unconfirmed = false
		if setDefect(entry, defect, now) {
			if fresh {
				return verdictEnds
			}
			return verdictQuiet
		}
	case before == "":
		setDefect(entry, defect, now)
		if fresh {
			entry.Unconfirmed = true
			return verdictConfirm
		}
		return verdictQuiet
	case entry.Unconfirmed && before == defect:
		entry.Unconfirmed = false
		return verdictEnds
	case entry.Unconfirmed:
		// another reason: one more read
		setDefect(entry, defect, now)
		return verdictConfirm
	default:
		setDefect(entry, defect, now)
	}
	return verdictNone
}

// refreshGroup reads a device group, with the token of the engine for the devices stored in it
// and with the token of each owner of the versions that list it for those the owner may use, and
// writes what it learned: the members, a member the owner may not use (no_access), no usable
// member at all, which is a defect of the group, and the existence. For an owner whose version
// selects the group, the right on the group itself is read first from permissions-v2; without it
// the entry of the selection is no_access and the members stay as they were (SNRGY-3936). A 404
// is a deletion only after a DELETE message or a second 404 at least the recheck interval later;
// a read that fails changes nothing. The event descriptions of the deployments with events on the
// group are derived again when the members, those the owner may use or the defect changed (DEP-08),
// for a version without list after every read a message asked for.
func (this *Controller) refreshGroup(ctx context.Context, claimed store.DependencyRefresh, now time.Time) error {
	var entries []store.Dependency
	owners := map[string]string{}
	// owners with an entry of a selection, whose right on the group is read
	selecting := map[string]bool{}
	var withEvents []string
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if entries, err = tx.DependenciesOn(model.ResourceKindDeviceGroups, claimed.ResourceId, true); err != nil {
			return err
		}
		for _, e := range entries {
			if _, ok := owners[e.DeploymentId]; !ok {
				d, err := tx.GetDeployment(e.DeploymentId, false)
				if err != nil && !isNotFound(err) {
					return err
				}
				owners[e.DeploymentId] = d.Owner
			}
			if e.Source == model.DependencySelection {
				selecting[owners[e.DeploymentId]] = true
			}
		}
		withEvents, err = tx.DeploymentsOfDeviceGroup(claimed.ResourceId)
		return err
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
				read = source.readFor(ctx, owner, claimed.ResourceId, stored, haveStored, selecting[owner])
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
	// deployments whose usable members or defect changed
	changed := map[string]bool{}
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
			switch {
			case read.state == readFound && read.denied:
				groupDefect = model.DefectNoAccess
			case read.state == readFound:
				deleted, err := tx.DeletedResources(model.ResourceKindDevices, read.members)
				if err != nil {
					return err
				}
				states, groupDefect = memberStates(read, deleted)
			}
			// ends: defects confirmed by this read after a change; quiet: found by a first read or
			// a quiet one, which only mark; became: an entry of the current version became defective
			ends, quiet := map[int][]store.Dependency{}, map[int][]store.Dependency{}
			became := false
			for _, e := range byDeployment[deploymentId] {
				if read.denied && e.Source != model.DependencySelection {
					// the right on the group concerns the selection; for this entry nothing was read
					continue
				}
				entry, err := tx.GetDependency(e.Id)
				if isNotFound(err) {
					continue
				}
				if err != nil {
					return err
				}
				if !read.denied {
					membersChanged, err := tx.SyncMembers(entry, states, now)
					if err != nil {
						return err
					}
					changed[deploymentId] = changed[deploymentId] || membersChanged
				}
				observedBefore, before := entry.ObservedAt != nil, entry.Defect
				if read.state == readFound {
					if read.name != "" {
						entry.Name = read.name
					}
					observed := now
					entry.ObservedAt = &observed
				}
				switch judge(&entry, groupDefect, observedBefore && !claimed.Quiet, now) {
				case verdictEnds:
					ends[entry.Version] = append(ends[entry.Version], entry)
				case verdictQuiet:
					quiet[entry.Version] = append(quiet[entry.Version], entry)
				case verdictConfirm:
					confirm = true
				}
				changed[deploymentId] = changed[deploymentId] || entry.Defect != before
				became = became || (before == "" && entry.Defect != "" && entry.Version == d.Version)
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
			if became {
				if err := this.notifyOwner(tx, d.Owner, time.Now()); err != nil {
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
	for _, deploymentId := range withEvents {
		switch {
		case claimed.Attempts > 0:
			// an earlier attempt may have written a change without deriving the descriptions again
			changed[deploymentId] = true
		case !claimed.Quiet && len(byDeployment[deploymentId]) == 0:
			// a version without list, e.g. written by an engine before the lists: whether its
			// members changed is not known, a message on the group may have changed them
			changed[deploymentId] = true
		}
	}
	for deploymentId := range changed {
		if !slices.Contains(withEvents, deploymentId) {
			// no event waits for the group
			delete(changed, deploymentId)
		}
	}
	if err := this.describeAgain(ctx, changed); err != nil {
		attempts = max(attempts, claimed.Attempts+1)
		retry := this.backoff(now, attempts)
		if next == nil || next.After(retry) {
			next = &retry
		}
		source.logger.WarnContext(ctx, "event descriptions of a changed device group not derived again, tried again later", "device_group_id", claimed.ResourceId, "attempts", attempts, "error", err)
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

// describeAgain derives the event descriptions of the changed deployments again (SNRGY-3936)
func (this *Controller) describeAgain(ctx context.Context, changed map[string]bool) error {
	var errs []error
	for _, deploymentId := range sortedKeys(changed) {
		if !changed[deploymentId] {
			continue
		}
		if err := this.RecomputeEvents(ctx, deploymentId); err != nil {
			errs = append(errs, fmt.Errorf("deployment %v: %w", deploymentId, err))
		}
	}
	return errors.Join(errs...)
}

// neededRight is the right a selection needs on a device, as prepare.Access checks it at the
// deploy: execute to command it or to wait for its events, read for its connection state only
func neededRight(selections map[string]model.Selection, elementIds []string, deviceId string) permmodel.Permission {
	for _, elementId := range elementIds {
		if selections[elementId].DeviceId == deviceId {
			return permmodel.Execute
		}
	}
	return permmodel.Read
}

// refreshDevice reads what the lists need of a device after a message about it or periodically.
// It queues a read of the device groups whose entries list it as a member, e.g. after its rights
// changed; the members stay listed while the owner may not use them, so a regranted device is
// found that way. A device deleted by a DELETE message is usable again only once device-repository
// answers with it to the token of the engine. For a version that selects it directly, it reads the
// right of the owner from permissions-v2 again, never trusting what the message said: without the
// right the deploy requires, the entry is no_access, a defect of the deployment that ends the
// running instances once a second read confirms it, like a defect of a group; with the right again
// the defect is lifted (SNRGY-3936). A deleted device stays deleted whatever its rights. When an
// entry changed, the event descriptions of its deployment are derived again.
func (this *Controller) refreshDevice(ctx context.Context, claimed store.DependencyRefresh, now time.Time) error {
	var memberOf []string
	var direct []store.Dependency
	owners := map[string]string{}
	// the right each entry of a selection needs, by entry id
	needs := map[string]permmodel.Permission{}
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		if memberOf, err = this.groupsWithMember(tx, claimed.ResourceId); err != nil {
			return err
		}
		if direct, err = tx.DependenciesOn(model.ResourceKindDevices, claimed.ResourceId, true); err != nil {
			return err
		}
		for _, e := range direct {
			if _, ok := owners[e.DeploymentId]; !ok {
				d, err := tx.GetDeployment(e.DeploymentId, false)
				if err != nil && !isNotFound(err) {
					return err
				}
				owners[e.DeploymentId] = d.Owner
			}
			if e.Source != model.DependencySelection {
				continue
			}
			v, err := tx.GetDeploymentVersion(e.DeploymentId, e.Version)
			if isNotFound(err) {
				continue
			}
			if err != nil {
				return err
			}
			needs[e.Id] = neededRight(v.Selections, e.ElementIds, claimed.ResourceId)
		}
		return nil
	})
	if err != nil {
		return err
	}
	deletedDirect := slices.ContainsFunc(direct, func(e store.Dependency) bool { return e.Defect == model.DefectDeleted })
	source := this.dependencies
	var unknown []error
	exists := false
	if deletedDirect && source.groups != nil && source.adminToken != nil {
		token, err := source.adminToken()
		if err != nil {
			unknown = append(unknown, fmt.Errorf("token of the engine: %w", err))
		} else if _, err, code := source.groups.ReadDevice(ctx, claimed.ResourceId, token, devicerepomodel.READ); err == nil {
			exists = true
		} else if code != http.StatusNotFound {
			unknown = append(unknown, fmt.Errorf("device: %w", err))
		}
	}
	// the rights read, by owner and right
	type right struct {
		owner string
		right permmodel.Permission
	}
	granted := map[right]bool{}
	for _, id := range sortedKeys(needs) {
		owner := owners[direct[slices.IndexFunc(direct, func(e store.Dependency) bool { return e.Id == id })].DeploymentId]
		key := right{owner, needs[id]}
		if _, done := granted[key]; done || owner == "" {
			continue
		}
		access, err := source.access(ctx, owner, model.ResourceKindDevices, []string{claimed.ResourceId}, needs[id])
		switch {
		case err != nil:
			unknown = append(unknown, fmt.Errorf("right of %v: %w", owner, err))
		case access != nil:
			granted[key] = access[claimed.ResourceId]
		}
	}
	attempts := 0
	var next *time.Time
	if len(unknown) > 0 {
		attempts = claimed.Attempts + 1
		retry := this.backoff(now, attempts)
		next = &retry
		source.logger.WarnContext(ctx, "device of dependency lists not read, read again later", "device_id", claimed.ResourceId, "attempts", attempts, "error", errors.Join(unknown...))
	}
	byDeployment := map[string][]store.Dependency{}
	for _, e := range direct {
		byDeployment[e.DeploymentId] = append(byDeployment[e.DeploymentId], e)
	}
	var errs []error
	overtaken, confirm := false, false
	// deployments whose entry changed
	changed := map[string]bool{}
	for _, deploymentId := range sortedKeys(byDeployment) {
		err := this.store.Tx(ctx, func(tx *store.Tx) error {
			if ok, err := current(tx, claimed); err != nil || !ok {
				overtaken = err == nil
				return err
			}
			d, err := tx.GetDeployment(deploymentId, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			ends, quiet := map[int][]store.Dependency{}, map[int][]store.Dependency{}
			written, became := false, false
			for _, e := range byDeployment[deploymentId] {
				entry, err := tx.GetDependency(e.Id)
				if isNotFound(err) {
					continue
				}
				if err != nil {
					return err
				}
				defect, decided := "", false
				need, selected := needs[entry.Id]
				access, read := granted[right{d.Owner, need}]
				read = read && selected
				switch {
				case entry.Defect == model.DefectDeleted && !exists:
					// deleted by a message, whatever its rights
				case read:
					decided = true
					if !access {
						defect = model.DefectNoAccess
					}
				case entry.Defect == model.DefectDeleted:
					// device-repository answers with it again
					decided = true
				}
				if !decided {
					continue
				}
				observedBefore, before := entry.ObservedAt != nil, entry.Defect
				if read {
					observed := now
					entry.ObservedAt = &observed
				}
				switch judge(&entry, defect, observedBefore && !claimed.Quiet, now) {
				case verdictEnds:
					ends[entry.Version] = append(ends[entry.Version], entry)
				case verdictQuiet:
					quiet[entry.Version] = append(quiet[entry.Version], entry)
				case verdictConfirm:
					confirm = true
				}
				changed[deploymentId] = changed[deploymentId] || entry.Defect != before
				became = became || (before == "" && entry.Defect != "" && entry.Version == d.Version)
				entry.UpdatedAt = now
				if err = tx.UpdateDependency(entry); err != nil {
					return err
				}
				written = true
			}
			if !written {
				return nil
			}
			for _, version := range sortedVersions(quiet) {
				if err := this.endWithDefects(tx, d, version, quiet[version], endQuiet); err != nil {
					return err
				}
			}
			if became {
				if err := this.notifyOwner(tx, d.Owner, time.Now()); err != nil {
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
	if claimed.Attempts > 0 {
		// an earlier attempt may have written a change without deriving the descriptions again
		for deploymentId := range byDeployment {
			changed[deploymentId] = true
		}
	}
	if err := this.describeAgain(ctx, changed); err != nil {
		attempts = max(attempts, claimed.Attempts+1)
		retry := this.backoff(now, attempts)
		if next == nil || next.After(retry) {
			next = &retry
		}
		source.logger.WarnContext(ctx, "event descriptions of a changed device not derived again, tried again later", "device_id", claimed.ResourceId, "attempts", attempts, "error", err)
	}
	errs = append(errs, this.store.Tx(ctx, func(tx *store.Tx) error {
		ok, err := current(tx, claimed)
		if err != nil {
			return err
		}
		if ok && !overtaken {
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
