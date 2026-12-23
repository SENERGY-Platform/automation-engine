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
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/modules"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	devicerepository "github.com/SENERGY-Platform/device-repository/v3/lib/client"
	permmodel "github.com/SENERGY-Platform/permissions-v2/pkg/model"
	"github.com/SENERGY-Platform/service-commons/pkg/jwt"
	"github.com/google/uuid"
	"github.com/robfig/cron/v3"
)

// The dependency list of a deployment version (DEP-13) names what the version fixes: the
// selection of each element, the model and the ids module tasks name literally. The devices of a
// device group are entries under it, the members the owner may use. A direct entry that is not
// usable any more is defective (DEP-14): the deployment starts nothing while its current version
// has one, and the running instances of the affected version end with an incident.
//
// A defect ends running instances, so it comes only from what is known for sure: a DELETE
// message, a read of device-repository that answers with the group, two 404 at least the recheck
// interval apart, or the right of the owner read again from permissions-v2 (SNRGY-3936). A read
// that fails, times out or is refused (401, 403, a token that cannot be had) changes nothing and
// is repeated later.

// endsOnFirstSight decides whether a defect that the engine finds without a fresh event, e.g. in
// the first list of a version in use after the update that introduced the lists or through the
// periodic read of defective entries, ends the running instances of the version (true) or only
// marks the deployment, which refuses new starts (false). Decided 2026-12-22: only mark, and log
// how many instances it would have ended; incidents come only from a DELETE or rights message
// and the read it causes.
const endsOnFirstSight = false

// DependencySettings time the reads of device groups and devices for the lists (DEP-13).
type DependencySettings struct {
	// how long after an announcement a device group or device is read, so that a burst of
	// messages is one read
	Delay time.Duration
	// a 404 counts as deleted only when a read at least this much later still has it; defective
	// entries are read again in this interval, so that a repair is noticed without a message
	Recheck time.Duration
	// when every device and device group of the lists is read again with the rights of the
	// owners, also without a message (SNRGY-3936); nil for never
	AccessCheck cron.Schedule
	// the owner of deployments that became defective or whose instances a defect ended is told,
	// once for all of them (SNRGY-3936)
	NotifyOwners bool
}

// DefaultDependencySettings are those of the configuration defaults.
func DefaultDependencySettings() DependencySettings {
	return DependencySettings{Delay: 2 * time.Second, Recheck: 10 * time.Minute, NotifyOwners: true}
}

// Rights reads the rights of a user on resources of a topic of permissions-v2, as its client
// does. The kinds devices and device-groups of the lists are the names of their topics.
type Rights interface {
	CheckMultiplePermissionsContext(ctx context.Context, token string, topicId string, ids []string, permissions ...permmodel.Permission) (map[string]bool, error, int)
}

// dependencySource reads the device groups and devices of the lists
type dependencySource struct {
	// read without cache, a change of a group has to be seen at once; nil lists groups without
	// members and decides nothing about them
	groups devicerepository.Interface
	// tokens of the owners, for the members they may use
	tokens auth.UserTokenSource
	// the token of the engine, for the groups that contain a device and whether a device exists;
	// nil leaves both out
	adminToken auth.TokenSource
	// the rights of the owners on the devices and device groups that selections name directly
	// (SNRGY-3936); nil checks none
	rights   Rights
	settings DependencySettings
	logger   *slog.Logger
}

// SetDependencies enables the dependency lists (DEP-13); without, nothing is listed and nothing
// becomes defective, as on a gateway, which does not know the mark. groups, adminToken and rights
// may be nil.
func (this *Controller) SetDependencies(groups devicerepository.Interface, tokens auth.UserTokenSource, adminToken auth.TokenSource, rights Rights, settings DependencySettings, logger *slog.Logger) {
	if settings.Recheck <= 0 {
		settings.Recheck = DefaultDependencySettings().Recheck
	}
	this.dependencies = &dependencySource{groups: groups, tokens: tokens, adminToken: adminToken, rights: rights, settings: settings, logger: logger}
}

// readState is what a read of device-repository learned about a resource
type readState int

const (
	// nothing: no device-repository, a failure, a timeout or a refusal; nothing changes
	readUnknown readState = iota
	// the resource exists
	readFound
	// 404: deleted only once confirmed
	readMissing
)

// groupRead is what reads of a device group learned for an owner
type groupRead struct {
	state readState
	name  string
	// the devices stored in the group, read with the token of the engine, which sees them
	// unfiltered
	members []string
	// those of them the owner may use, read with the token of the owner
	usable map[string]bool
	// the owner may not execute the group itself (SNRGY-3936); what of it the owner may use is
	// not read then, and members and usable are not known
	denied bool
	// why nothing was learned, for the log
	err error
}

// read reads a device group with token, uncached
func (this *dependencySource) read(ctx context.Context, token string, groupId string) groupRead {
	group, err, code := this.groups.ReadDeviceGroup(ctx, groupId, token, false)
	switch {
	case code == http.StatusNotFound:
		return groupRead{state: readMissing}
	case err != nil:
		// also 401 and 403: a missing right on the group is the matter of SNRGY-3936
		return groupRead{err: fmt.Errorf("device group %v: %w", groupId, err)}
	}
	members := slices.Clone(group.DeviceIds)
	slices.Sort(members)
	return groupRead{state: readFound, name: group.Name, members: slices.Compact(members)}
}

// readStored reads the devices stored in a device group with the token of the engine; stored
// is false without that token, and the devices the owner may use count as stored then
func (this *dependencySource) readStored(ctx context.Context, groupId string) (read groupRead, stored bool) {
	if this.groups == nil || this.adminToken == nil {
		return groupRead{}, false
	}
	token, err := this.adminToken()
	if err != nil {
		return groupRead{err: fmt.Errorf("token of the engine: %w", err)}, true
	}
	return this.read(ctx, token, groupId), true
}

// readUsable reads the devices of a device group the owner may use (device-repository filters
// them by the execute right)
func (this *dependencySource) readUsable(ctx context.Context, owner string, groupId string) groupRead {
	if this.groups == nil {
		return groupRead{}
	}
	if this.tokens == nil {
		return groupRead{err: fmt.Errorf("no token source for the owner %v", owner)}
	}
	token, err := this.tokens(owner)
	if err != nil {
		return groupRead{err: fmt.Errorf("unable to get a token of the owner: %w", err)}
	}
	return this.read(ctx, token, groupId)
}

// combine joins the read of the stored devices and that of the owner: the group is found only
// when both answered with it and agree, missing when the stored read says so. A device the owner
// may use that is not stored means the group changed between the two requests: nothing is
// learned then.
func combine(stored groupRead, haveStored bool, usable groupRead) groupRead {
	if !haveStored {
		stored = usable
	}
	switch {
	case stored.state != readFound:
		return stored
	case usable.state != readFound:
		err := usable.err
		if err == nil {
			err = errors.New("the owner does not find the group")
		}
		return groupRead{err: err}
	}
	result := groupRead{state: readFound, name: stored.name, members: stored.members, usable: map[string]bool{}}
	for _, id := range usable.members {
		if !slices.Contains(stored.members, id) {
			// the group changed between the two reads; a later read sees it as one
			return groupRead{err: fmt.Errorf("the group changed between the reads, %v is not stored in it", id)}
		}
		result.usable[id] = true
	}
	return result
}

// readGroup reads a device group a selection names for owner: the devices stored in it, whether
// the owner may execute the group and the devices of it the owner may use
func (this *dependencySource) readGroup(ctx context.Context, owner string, groupId string) groupRead {
	stored, haveStored := this.readStored(ctx, groupId)
	return this.readFor(ctx, owner, groupId, stored, haveStored, true)
}

// readFor reads a device group for owner after the read of its stored devices; with checkAccess,
// as for a group a selection names, first whether the owner may execute it, as the deploy
// requires (SNRGY-3936)
func (this *dependencySource) readFor(ctx context.Context, owner string, groupId string, stored groupRead, haveStored bool, checkAccess bool) groupRead {
	if haveStored && stored.state != readFound {
		return stored
	}
	if checkAccess {
		access, err := this.access(ctx, owner, model.ResourceKindDeviceGroups, []string{groupId}, permmodel.Execute)
		switch {
		case err != nil:
			return groupRead{err: fmt.Errorf("right on device group %v: %w", groupId, err)}
		case access != nil && !access[groupId]:
			return groupRead{state: readFound, name: stored.name, denied: true}
		}
	}
	return combine(stored, haveStored, this.readUsable(ctx, owner, groupId))
}

// access reads the right of owner on resources of a kind of the lists, whose name is the topic
// in permissions-v2, as prepare.Access checks it at the deploy: an administrator may use every
// resource, as the deploy does not check one. nil without a source of rights, which decides
// nothing.
func (this *dependencySource) access(ctx context.Context, owner string, kind string, ids []string, permission permmodel.Permission) (map[string]bool, error) {
	if this.rights == nil {
		return nil, nil
	}
	if this.tokens == nil {
		return nil, fmt.Errorf("no token source for the owner %v", owner)
	}
	token, err := this.tokens(owner)
	if err != nil {
		return nil, fmt.Errorf("unable to get a token of the owner: %w", err)
	}
	result := map[string]bool{}
	if parsed, err := jwt.Parse(token); err == nil && parsed.IsAdmin() {
		for _, id := range ids {
			result[id] = true
		}
		return result, nil
	}
	access, err, code := this.rights.CheckMultiplePermissionsContext(ctx, token, kind, ids, permission)
	if err != nil {
		return nil, fmt.Errorf("permissions-v2 (%v): %w", code, err)
	}
	for _, id := range ids {
		result[id] = access[id]
	}
	return result, nil
}

// memberStates are the members of a device group as read: the devices stored in it; one the
// owner may not use is defective (no_access), one whose deletion is confirmed as well (deleted),
// device-repository keeps it in the group. The group itself is empty without members and has no
// usable member when none of its members is usable.
func memberStates(read groupRead, deleted map[string]bool) (members []store.Member, defect string) {
	usable := false
	for _, id := range read.members {
		m := store.Member{DeviceId: id}
		switch {
		case deleted[id]:
			m.Defect = model.DefectDeleted
		case read.usable[id]:
			usable = true
		default:
			m.Defect = model.DefectNoAccess
		}
		members = append(members, m)
	}
	switch {
	case len(members) == 0:
		defect = model.DefectEmpty
	case !usable:
		defect = model.DefectNoUsableMember
	}
	return members, defect
}

// selectedRead is what a deploy read of the device groups and devices its selections name
type selectedRead struct {
	// by id
	groups map[string]groupRead
	// whether the owner has the right a selection needs, by device id; missing when not read
	// (SNRGY-3936)
	devices map[string]bool
}

// readSelected reads the device groups and the rights on the devices of selections for the owner
// at a deploy, outside its transaction; what cannot be read now is read by the queue after the
// version is written
func (this *Controller) readSelected(ctx context.Context, owner string, selections map[string]model.Selection) selectedRead {
	return selectedRead{groups: this.readGroups(ctx, owner, selections), devices: this.readDevices(ctx, owner, selections)}
}

// readDevices reads whether the owner has the right on the devices of selections the deploy
// checks (prepare.Access), so that a right granted again since the last read is not taken over by
// the new version, and a later loss is told from a right never had (SNRGY-3936)
func (this *Controller) readDevices(ctx context.Context, owner string, selections map[string]model.Selection) map[string]bool {
	result := map[string]bool{}
	if this.dependencies == nil {
		return result
	}
	byRight := map[permmodel.Permission][]string{}
	for _, elementId := range sortedKeys(selections) {
		s := selections[elementId]
		for _, id := range []string{s.DeviceId, s.ConnectionDeviceId} {
			right := neededRight(selections, sortedKeys(selections), id)
			if id != "" && !slices.Contains(byRight[right], id) {
				byRight[right] = append(byRight[right], id)
			}
		}
	}
	for _, right := range []permmodel.Permission{permmodel.Execute, permmodel.Read} {
		if len(byRight[right]) == 0 {
			continue
		}
		access, err := this.dependencies.access(ctx, owner, model.ResourceKindDevices, byRight[right], right)
		if err != nil {
			this.dependencies.logger.WarnContext(ctx, "rights on selected devices not read at the deploy, queued", "devices", byRight[right], "error", err)
			continue
		}
		for id, granted := range access {
			result[id] = granted
		}
	}
	return result
}

// readGroups reads the device groups of selections for the owner at a deploy; a group that cannot
// be read now is read by the queue after the version is written
func (this *Controller) readGroups(ctx context.Context, owner string, selections map[string]model.Selection) map[string]groupRead {
	result := map[string]groupRead{}
	if this.dependencies == nil {
		return result
	}
	for _, elementId := range sortedKeys(selections) {
		id := selections[elementId].DeviceGroupId
		if _, done := result[id]; id == "" || done {
			continue
		}
		read := this.dependencies.readGroup(ctx, owner, id)
		if read.state == readUnknown && read.err != nil {
			this.dependencies.logger.WarnContext(ctx, "device group of a dependency list not read at the deploy, queued", "device_group_id", id, "error", read.err)
		}
		result[id] = read
	}
	return result
}

func sortedKeys[T any](m map[string]T) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func sortedVersions[T any](m map[int]T) []int {
	keys := make([]int, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// dependencyKey identifies a direct entry across rebuilds of a list
func dependencyKey(d store.Dependency) string {
	return d.Source + "|" + d.Kind + "|" + d.ResourceId
}

// changedGone is the reason of a resource the resource check of SMS-15 found deleted
const changedGone = "gone"

// changedKinds are the kinds of the resource check (SMS-15) by the kinds of the lists
var changedKinds = map[string]string{
	model.ResourceKindProcessModels: model.ChangedProcessModel,
	model.ResourceKindFlows:         model.ChangedFlow,
	model.ResourceKindImportTypes:   model.ChangedImportType,
}

// learned is what a build of a list knows besides the content of the version
type learned struct {
	// device groups read at the deploy, by id
	groups map[string]groupRead
	// the rights on selected devices read at the deploy, by id
	devices map[string]bool
	// device groups and devices whose deletion is confirmed, by kind
	deleted map[string]map[string]bool
}

// buildDependencies derives the list of a version from its selections, its model and the ids its
// module tasks name literally. What the build does not learn itself it takes from previous, the
// list of the version or of an older one: the defect of a device group or device and the members
// of a group, so that an unread entry neither sets nor lifts a defect. It returns the entries and
// the device groups the build could not read.
func buildDependencies(tx *store.Tx, d model.Deployment, v model.DeploymentVersion, process *bpmn.Process, known learned, previous []store.Dependency, now time.Time) (result []store.Dependency, unread []string) {
	var direct []*store.Dependency
	index := map[string]*store.Dependency{}
	add := func(source string, kind string, id string, elementId string) {
		key := source + "|" + kind + "|" + id
		entry, ok := index[key]
		if !ok {
			entry = &store.Dependency{Dependency: model.Dependency{Id: uuid.NewString(), Kind: kind, ResourceId: id, Source: source, UpdatedAt: now}}
			index[key] = entry
			direct = append(direct, entry)
		}
		if elementId != "" && !slices.Contains(entry.ElementIds, elementId) {
			entry.ElementIds = append(entry.ElementIds, elementId)
		}
	}
	for _, elementId := range sortedKeys(v.Selections) {
		for _, r := range v.Selections[elementId].Resources() {
			add(model.DependencySelection, r.Kind, r.Id, elementId)
		}
	}
	if d.ModelId != "" && v.ModelVersion > 0 {
		// the deployment names only its current model; an older version is assumed to have
		// been made of it as well
		add(model.DependencyModel, model.ResourceKindProcessModels, d.ModelId, "")
	}
	if process != nil {
		for _, use := range modules.ResourceUses(process) {
			add(model.DependencyTask, use.Kind, use.Id, use.ElementId)
		}
	}
	same := map[string]store.Dependency{}
	// the state of a device group or device, whichever entry of the previous list names it
	state := map[string]store.Dependency{}
	members := map[string][]store.Dependency{}
	for _, p := range previous {
		if p.ParentId != "" {
			members[p.ParentId] = append(members[p.ParentId], p)
			continue
		}
		same[dependencyKey(p)] = p
		if _, ok := state[p.Kind+"|"+p.ResourceId]; !ok || p.Defect != "" {
			state[p.Kind+"|"+p.ResourceId] = p
		}
	}
	for _, entry := range direct {
		if old, ok := same[dependencyKey(*entry)]; ok {
			entry.Name = old.Name
			if old.Version == v.Version {
				// the id stays, so that a client can follow an entry
				entry.Id = old.Id
			}
		}
		switch {
		case entry.Kind == model.ResourceKindDeviceGroups:
			old, carried := carriedState(state, entry)
			if carried {
				entry.Defect, entry.DefectSince = old.Defect, old.DefectSince
				entry.ObservedAt, entry.Unconfirmed = old.ObservedAt, old.Unconfirmed
				if entry.Name == "" {
					entry.Name = old.Name
				}
			}
			read := known.groups[entry.ResourceId]
			carryMembers := func() {
				if carried {
					for _, m := range members[old.Id] {
						m.Id, m.ParentId = uuid.NewString(), entry.Id
						result = append(result, m)
					}
				}
			}
			switch {
			case read.state == readFound && read.denied && entry.Source == model.DependencySelection:
				// the owner may not execute the group a selection names (SNRGY-3936); what of it
				// the owner may use is not read, the members stay as they were
				if read.name != "" {
					entry.Name = read.name
				}
				observed := now
				entry.ObservedAt = &observed
				setDefect(entry, model.DefectNoAccess, now)
				carryMembers()
			case read.state == readFound && !read.denied:
				entry.Name = read.name
				observed := now
				entry.ObservedAt = &observed
				states, defect := memberStates(read, known.deleted[model.ResourceKindDevices])
				setDefect(entry, defect, now)
				for _, m := range states {
					member := store.Dependency{ParentId: entry.Id,
						Dependency: model.Dependency{Id: uuid.NewString(), Kind: model.ResourceKindDevices, ResourceId: m.DeviceId, Source: entry.Source, Defect: m.Defect, UpdatedAt: now}}
					if m.Defect != "" {
						since := now
						if carried {
							// a defect of the member keeps its time
							if i := slices.IndexFunc(members[old.Id], func(p store.Dependency) bool {
								return p.ResourceId == m.DeviceId && p.Defect == m.Defect && p.DefectSince != nil
							}); i >= 0 {
								since = *members[old.Id][i].DefectSince
							}
						}
						member.DefectSince = &since
					}
					result = append(result, member)
				}
			case known.deleted[entry.Kind][entry.ResourceId]:
				unread = append(unread, entry.ResourceId)
				setDefect(entry, model.DefectDeleted, now)
			default:
				// nothing learned: the entry stays as the previous list has it
				unread = append(unread, entry.ResourceId)
				carryMembers()
			}
		case entry.Kind == model.ResourceKindDevices:
			if old, ok := carriedState(state, entry); ok {
				// also the last read of the right of the owner (SNRGY-3936)
				entry.Defect, entry.DefectSince = old.Defect, old.DefectSince
				entry.ObservedAt, entry.Unconfirmed = old.ObservedAt, old.Unconfirmed
			}
			if granted, read := known.devices[entry.ResourceId]; read && entry.Source == model.DependencySelection && entry.Defect != model.DefectDeleted {
				// read at the deploy: what the version takes over gives way to it
				observed := now
				entry.ObservedAt, entry.Unconfirmed = &observed, false
				defect := ""
				if !granted {
					defect = model.DefectNoAccess
				}
				setDefect(entry, defect, now)
			}
			if known.deleted[entry.Kind][entry.ResourceId] {
				setDefect(entry, model.DefectDeleted, now)
			}
		case changedKinds[entry.Kind] != "" && entry.Source == model.DependencyTask:
			// the resource check of SMS-15 decides, once it saw the resource gone twice
			// (ResourcesChecked); a rebuild keeps what it decided. The model a deployment was made
			// of is not checked, the deployment keeps its copy (MOD-08)
			if old, ok := same[dependencyKey(*entry)]; ok {
				entry.Defect, entry.DefectSince = old.Defect, old.DefectSince
			}
		}
		if entry.Name == "" {
			entry.Name = localName(tx, entry.Kind, entry.ResourceId)
		}
	}
	for _, entry := range direct {
		result = append(result, *entry)
	}
	slices.SortStableFunc(result, func(a, b store.Dependency) int {
		if (a.ParentId == "") != (b.ParentId == "") {
			if a.ParentId == "" {
				return -1
			}
			return 1
		}
		return strings.Compare(dependencyKey(a), dependencyKey(b))
	})
	slices.Sort(unread)
	return result, slices.Compact(unread)
}

// carriedState is the state of a device group or device in the previous list for entry. A missing
// right of the owner concerns only what a selection names, an entry of another source does not
// take it over (SNRGY-3936).
func carriedState(state map[string]store.Dependency, entry *store.Dependency) (store.Dependency, bool) {
	old, ok := state[entry.Kind+"|"+entry.ResourceId]
	if ok && old.Defect == model.DefectNoAccess && entry.Source != model.DependencySelection {
		old.Defect, old.DefectSince, old.Unconfirmed = "", nil, false
	}
	return old, ok
}

// localName is the name of a model or deployment of the engine, empty for other kinds or a
// resource that is gone
func localName(tx *store.Tx, kind string, id string) string {
	switch kind {
	case model.ResourceKindProcessModels:
		if m, err := tx.GetModel(id, false); err == nil {
			return m.Name
		}
	case model.ResourceKindDeployments:
		if d, err := tx.GetDeployment(id, false); err == nil {
			return d.Name
		}
	}
	return ""
}

// setDefect sets the defect of a direct entry, empty clears it; the time stays while the entry
// stays defective, also when the reason changes. It reports whether the entry became defective.
func setDefect(entry *store.Dependency, defect string, now time.Time) bool {
	switch {
	case defect == entry.Defect:
		return false
	case defect == "":
		entry.Defect, entry.DefectSince = "", nil
		return false
	case entry.Defect == "":
		entry.Defect = defect
		since := now
		entry.DefectSince = &since
		return true
	default:
		entry.Defect = defect
		return false
	}
}

// writeDependencies builds and writes the list of a version in the transaction of the caller,
// which holds the lock of the deployment, queues a read of the device groups and the rights it
// could not read and carries defects to the deployment and its instances. quiet tells that no
// event of the resources caused the write, e.g. the first list of a version in use
// (endsOnFirstSight).
func (this *Controller) writeDependencies(tx *store.Tx, d model.Deployment, version int, read selectedRead, quiet bool, now time.Time) error {
	groups := read.groups
	if this.dependencies == nil {
		return nil
	}
	v, err := tx.GetDeploymentVersion(d.Id, version)
	if err != nil {
		return err
	}
	process, err := this.engine.ProcessOf(v)
	if err != nil {
		return err
	}
	previous, err := tx.PreviousDependencies(d.Id, version)
	if err != nil {
		return err
	}
	known := learned{groups: groups, devices: read.devices, deleted: map[string]map[string]bool{}}
	for _, kind := range []string{model.ResourceKindDeviceGroups, model.ResourceKindDevices} {
		var ids []string
		for _, s := range v.Selections {
			for _, r := range s.Resources() {
				if r.Kind == kind {
					ids = append(ids, r.Id)
				}
			}
		}
		for _, use := range modules.ResourceUses(process) {
			if use.Kind == kind {
				ids = append(ids, use.Id)
			}
		}
		for _, g := range groups {
			if kind == model.ResourceKindDevices {
				ids = append(ids, g.members...)
			}
		}
		if known.deleted[kind], err = tx.DeletedResources(kind, ids); err != nil {
			return err
		}
	}
	entries, unread := buildDependencies(tx, d, v, process, known, previous, now)
	if err = tx.ReplaceDependencies(d.Id, version, entries); err != nil {
		return err
	}
	for _, id := range sortedKeys(groups) {
		if groups[id].state == readFound {
			// the group exists; an earlier 404 was none to count
			if err = tx.SetDependencyResourceState(model.ResourceKindDeviceGroups, id, nil, nil); err != nil {
				return err
			}
		}
	}
	if this.dependencies.groups != nil {
		for _, id := range unread {
			if err = tx.EnqueueDependencyRefresh(model.ResourceKindDeviceGroups, id, now.Add(this.dependencies.settings.Delay), quiet); err != nil {
				return err
			}
		}
	}
	if this.dependencies.rights != nil {
		// a selected device whose right was never read is read, so that a later loss of the
		// right is told from one the owner never had (SNRGY-3936); after the groups and by id,
		// as entries are sorted, in the order of lockOrder
		for _, e := range entries {
			if e.ParentId == "" && e.Kind == model.ResourceKindDevices && e.Source == model.DependencySelection && e.ObservedAt == nil {
				if err = tx.EnqueueDependencyRefresh(model.ResourceKindDevices, e.ResourceId, now.Add(this.dependencies.settings.Delay), quiet); err != nil {
					return err
				}
			}
		}
	}
	wasDefective := map[string]bool{}
	for _, p := range previous {
		if p.ParentId == "" && p.Defect != "" {
			wasDefective[dependencyKey(p)] = true
		}
	}
	newly := map[int][]store.Dependency{}
	for _, e := range entries {
		if e.ParentId == "" && e.Defect != "" && !wasDefective[dependencyKey(e)] {
			newly[version] = append(newly[version], e)
		}
	}
	mode := endFresh
	if quiet {
		mode = endQuiet
	}
	return this.carryNewDefects(tx, d, newly, mode)
}

// endMode says whether entries that became defective end the running instances of their version
type endMode int

const (
	// a fresh event: they end
	endFresh endMode = iota
	// found without a fresh event: they end only with endsOnFirstSight
	endQuiet
	// never, e.g. what the resource check of SMS-15 finds: the deployment is only marked
	endNever
)

// endWithDefects ends the running instances of a version with an incident for each entry that
// became defective, except on a gateway, which the cloud cannot reach that way. A defect found
// without a fresh event ends them only with endsOnFirstSight, one of the resource check never;
// otherwise it logs them.
func (this *Controller) endWithDefects(tx *store.Tx, d model.Deployment, version int, newly []store.Dependency, mode endMode) error {
	if d.NetworkId != "" {
		return nil
	}
	if mode == endNever || (mode == endQuiet && !endsOnFirstSight) {
		running, err := tx.RunningInstancesOfVersion(d.Id, version)
		if err != nil || len(running) == 0 {
			return err
		}
		for _, e := range newly {
			this.dependencies.logger.Info("defective dependency found without a fresh event, instances not ended", "deployment_id", d.Id, "version", version,
				"kind", e.Kind, "resource_id", e.ResourceId, "defect", e.Defect, "instances_not_ended", len(running))
		}
		return nil
	}
	for _, e := range newly {
		elementId := ""
		if len(e.ElementIds) > 0 {
			elementId = e.ElementIds[0]
		}
		ended, err := this.engine.EndWithDefect(tx, d.Id, version, elementId, defectMessage(e))
		if err != nil {
			return err
		}
		if ended > 0 {
			this.dependencies.logger.Info("instances ended by a defective dependency", "deployment_id", d.Id, "version", version, "kind", e.Kind, "resource_id", e.ResourceId, "defect", e.Defect, "instances", ended)
			if err = this.notifyEnding(tx, d, version, e, ended, time.Now()); err != nil {
				return err
			}
		}
	}
	return nil
}

// syncDefect sets the mark of the deployment from the list of its current version
func (this *Controller) syncDefect(tx *store.Tx, d model.Deployment) error {
	before, after, err := tx.SyncDeploymentDefect(d.Id)
	if err != nil {
		return ignoreNotFound(err)
	}
	switch {
	case before == nil && after != nil:
		this.dependencies.logger.Info("deployment defective, it starts no instances", "deployment_id", d.Id)
	case before != nil && after == nil:
		this.dependencies.logger.Info("deployment repaired, it starts instances again", "deployment_id", d.Id)
	}
	return nil
}

// carryDefects ends the instances of the versions with entries that became defective and sets
// the mark of the deployment
func (this *Controller) carryDefects(tx *store.Tx, d model.Deployment, newly map[int][]store.Dependency, mode endMode) error {
	for _, version := range sortedVersions(newly) {
		if err := this.endWithDefects(tx, d, version, newly[version], mode); err != nil {
			return err
		}
	}
	return this.syncDefect(tx, d)
}

// carryNewDefects is carryDefects for entries that became defective just now; one of the current
// version is told to the owner (SNRGY-3936)
func (this *Controller) carryNewDefects(tx *store.Tx, d model.Deployment, newly map[int][]store.Dependency, mode endMode) error {
	if len(newly[d.Version]) > 0 {
		if err := this.notifyOwner(tx, d.Owner, time.Now()); err != nil {
			return err
		}
	}
	return this.carryDefects(tx, d, newly, mode)
}

// defectMessage is the message of the incident of an instance ended by a defective entry
func defectMessage(e store.Dependency) string {
	name := e.ResourceId
	if e.Name != "" {
		name = fmt.Sprintf("%v (%v)", e.Name, e.ResourceId)
	}
	what := "was deleted"
	switch e.Defect {
	case model.DefectNoAccess:
		what = "may no longer be used by the owner"
	case model.DefectNoUsableMember:
		what = "has no device the owner may use"
	case model.DefectEmpty:
		what = "has no device"
	}
	return fmt.Sprintf("%v %v of element %v %v; the version cannot run without it", e.Kind, name, strings.Join(e.ElementIds, ", "), what)
}

// RefreshDependencies builds the list of a deployment version again from its content, the last
// resource check and the confirmed deletions, keeps what it does not learn, and queues a read of
// its device groups (DEP-13). It reads nothing itself. A defect it finds counts as found without
// a fresh event (endsOnFirstSight). A version that is gone is no error.
func (this *Controller) RefreshDependencies(ctx context.Context, deploymentId string, version int) error {
	_, err := this.fillDependencies(ctx, deploymentId, version, false)
	return err
}

// fillDependencies is RefreshDependencies; onlyEmpty leaves a version that has a list as it is.
// It reports whether it wrote a list.
func (this *Controller) fillDependencies(ctx context.Context, deploymentId string, version int, onlyEmpty bool) (written bool, err error) {
	if this.dependencies == nil {
		return false, nil
	}
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		d, err := tx.GetDeployment(deploymentId, true)
		if err != nil {
			return err
		}
		if onlyEmpty {
			if filled, err := tx.HasDependencies(deploymentId, version); err != nil || filled {
				return err
			}
		}
		if err = this.writeDependencies(tx, d, version, selectedRead{}, true, time.Now()); err != nil {
			return err
		}
		written = true
		return nil
	})
	return written, ignoreNotFound(err)
}

// SetDependencyDefect sets the defect of the direct entries of all deployment versions that name
// a resource, an empty reason clears it, and carries it to the deployments and the running
// instances of the versions (DEP-14). Only for what is known for sure, e.g. a right read again
// (SNRGY-3936). A reason that an entry has already changes nothing.
func (this *Controller) SetDependencyDefect(ctx context.Context, kind string, resourceId string, reason string) error {
	return this.setDefects(ctx, kind, resourceId, endFresh, func(store.Dependency) (string, bool) { return reason, true })
}

// setDefects sets the defect decide returns on the direct entries of a resource, one transaction
// per deployment; decided false leaves an entry as it is
func (this *Controller) setDefects(ctx context.Context, kind string, resourceId string, mode endMode, decide func(store.Dependency) (reason string, decided bool)) error {
	if this.dependencies == nil {
		return nil
	}
	var entries []store.Dependency
	err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
		entries, err = tx.DependenciesOn(kind, resourceId, true)
		return err
	})
	if err != nil || len(entries) == 0 {
		return err
	}
	byDeployment := map[string][]store.Dependency{}
	for _, e := range entries {
		byDeployment[e.DeploymentId] = append(byDeployment[e.DeploymentId], e)
	}
	var errs []error
	for _, deploymentId := range sortedKeys(byDeployment) {
		errs = append(errs, this.store.Tx(ctx, func(tx *store.Tx) error {
			d, err := tx.GetDeployment(deploymentId, true)
			if err != nil {
				return ignoreNotFound(err)
			}
			_, err = this.applyDefects(tx, d, byDeployment[deploymentId], mode, decide)
			return err
		}))
	}
	return errors.Join(errs...)
}

// applyDefects sets the defects decide returns on entries of one deployment, whose lock the
// transaction holds, and carries them; it reports whether an entry changed
func (this *Controller) applyDefects(tx *store.Tx, d model.Deployment, entries []store.Dependency, mode endMode, decide func(store.Dependency) (string, bool)) (bool, error) {
	now := time.Now()
	newly := map[int][]store.Dependency{}
	changed := false
	for _, e := range entries {
		entry, err := tx.GetDependency(e.Id)
		if isNotFound(err) {
			continue
		}
		if err != nil {
			return changed, err
		}
		reason, decided := decide(entry)
		if !decided || reason == entry.Defect {
			continue
		}
		if setDefect(&entry, reason, now) {
			newly[entry.Version] = append(newly[entry.Version], entry)
		}
		entry.UpdatedAt = now
		if err = tx.UpdateDependency(entry); err != nil {
			return changed, err
		}
		changed = true
	}
	if !changed {
		return false, nil
	}
	return true, this.carryNewDefects(tx, d, newly, mode)
}

// ResourcesChecked takes the result of the resource check of a version (SMS-15) into its list:
// a process model, flow or import type a module task names is defective when the check confirmed
// it gone, i.e. observed it gone again after an earlier check had, and usable again when the
// check observed it there. A resource the check could not observe stays as it is. Such a defect
// only marks the deployment and refuses starts; it ends no instance, an answer of a repository is
// no fresh event (DEP-14). The model the deployment was made of is not checked.
func (this *Controller) ResourcesChecked(ctx context.Context, deploymentId string, version int, gone []model.ChangedResource, present []model.ChangedResource) error {
	if this.dependencies == nil {
		return nil
	}
	keys := func(list []model.ChangedResource) map[string]bool {
		result := map[string]bool{}
		for _, c := range list {
			result[c.Kind+"|"+c.Id] = true
		}
		return result
	}
	isGone, isPresent := keys(gone), keys(present)
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		d, err := tx.GetDeployment(deploymentId, true)
		if err != nil {
			return ignoreNotFound(err)
		}
		all, err := tx.Dependencies(deploymentId, version)
		if err != nil {
			return err
		}
		_, err = this.applyDefects(tx, d, all, endNever, func(e store.Dependency) (string, bool) {
			kind := changedKinds[e.Kind]
			if e.ParentId != "" || e.Source != model.DependencyTask || kind == "" {
				return "", false
			}
			switch key := kind + "|" + e.ResourceId; {
			case isGone[key]:
				return model.DefectDeleted, true
			case isPresent[key]:
				return "", true
			}
			// not observed by this check: neither confirmed nor cleared
			return "", false
		})
		return err
	})
}

// dependencyBatch is how many deployments FillDependencies reads at once
const dependencyBatch = 1000

// FillDependencies builds the list of every version in use that has none, e.g. once after the
// update that introduced the lists (DEP-13), and queues a read of the selected devices whose right
// was never read (SNRGY-3936). It reads nothing itself: the device groups and devices of the lists
// are queued and read by RunDependencyRefreshes. A version that has a list when its turn
// comes is left as it is, so that replicas starting at the same time do no harm. A defect it
// finds counts as found without a fresh event (endsOnFirstSight).
func (this *Controller) FillDependencies(ctx context.Context) {
	if this.dependencies == nil {
		return
	}
	filled, failed := 0, 0
	for after := ""; ctx.Err() == nil; {
		type candidate struct {
			id      string
			version int
		}
		var candidates []candidate
		var page []model.Deployment
		err := this.store.Tx(ctx, func(tx *store.Tx) (err error) {
			if page, err = tx.AllDeployments(after, dependencyBatch); err != nil {
				return err
			}
			for _, d := range page {
				versions, err := this.engine.VersionsInUse(tx, d)
				if err != nil {
					return err
				}
				for _, v := range versions {
					has, err := tx.HasDependencies(d.Id, v.Version)
					if err != nil {
						return err
					}
					if !has {
						candidates = append(candidates, candidate{id: d.Id, version: v.Version})
					}
				}
			}
			return nil
		})
		if err != nil {
			this.dependencies.logger.WarnContext(ctx, "dependency lists not filled, tried again at the next start", "error", err)
			return
		}
		for _, c := range candidates {
			written, err := this.fillDependencies(ctx, c.id, c.version, true)
			if err != nil {
				failed++
				this.dependencies.logger.WarnContext(ctx, "dependency list of a version not filled, it stays without one until the next start", "deployment_id", c.id, "version", c.version, "error", err)
				continue
			}
			if written {
				filled++
			}
		}
		if len(page) < dependencyBatch {
			break
		}
		after = page[len(page)-1].Id
	}
	this.dependencies.logger.Info("dependency lists filled, their device groups are queued for a read", "versions", filled, "failed", failed)
	if err := this.queueFirstRightReads(ctx); err != nil && ctx.Err() == nil {
		this.dependencies.logger.WarnContext(ctx, "first reads of the rights on selected devices not queued, tried again at the next start", "error", err)
	}
}

// queueFirstRightReads queues a quiet read of every selected device whose right was never read,
// e.g. in a list an engine before SNRGY-3936 wrote: without it, the first RIGHTS message would be
// the first read, which only marks, and the revocation would end no instance.
func (this *Controller) queueFirstRightReads(ctx context.Context) error {
	if this.dependencies.rights == nil {
		return nil
	}
	return this.store.Tx(ctx, func(tx *store.Tx) error {
		devices, err := tx.UnobservedSelectedDevices()
		if err != nil {
			return err
		}
		// in the order of lockOrder
		slices.Sort(devices)
		for _, id := range devices {
			if err = tx.EnqueueDependencyRefresh(model.ResourceKindDevices, id, time.Now().Add(this.dependencies.settings.Delay), true); err != nil {
				return err
			}
		}
		if len(devices) > 0 {
			this.dependencies.logger.Info("selected devices whose right was never read are queued for a read", "devices", len(devices))
		}
		return nil
	})
}

// GetDeploymentDependencies returns the dependency list of a version of a deployment as a tree,
// of the current version with 0, for whoever may read the deployment (DEP-15).
func (this *Controller) GetDeploymentDependencies(ctx context.Context, token string, namespace string, id string, version int) (result model.DependencyTree, err error) {
	err = this.store.Tx(ctx, func(tx *store.Tx) error {
		d, err := this.readDeployment(ctx, tx, token, namespace, id, Read, false)
		if err != nil {
			return err
		}
		if version == 0 {
			version = d.Version
		}
		if _, err = tx.DeploymentVersionCreated(id, version); err != nil {
			return err
		}
		entries, err := tx.Dependencies(id, version)
		if err != nil {
			return err
		}
		result = model.DependencyTree{DeploymentId: id, Version: version, Dependencies: dependencyTree(entries)}
		return nil
	})
	return result, err
}

// dependencyTree puts the members under their groups, in the order of entries
func dependencyTree(entries []store.Dependency) []model.Dependency {
	members := map[string][]model.Dependency{}
	for _, e := range entries {
		if e.ParentId != "" {
			members[e.ParentId] = append(members[e.ParentId], e.Dependency)
		}
	}
	result := []model.Dependency{}
	for _, e := range entries {
		if e.ParentId == "" {
			entry := e.Dependency
			entry.Members = members[e.Id]
			result = append(result, entry)
		}
	}
	return result
}

// defectiveSince reads the mark of a deployment as the last write of its list left it
func defectiveSince(tx *store.Tx, deploymentId string) (*time.Time, error) {
	d, err := tx.GetDeployment(deploymentId, false)
	return d.DefectiveSince, err
}

// withDefects sets the defects of the current versions on defective deployments, with one query
// for all of them (DEP-14)
func withDefects(tx *store.Tx, deployments []model.Deployment) error {
	var ids []string
	for _, d := range deployments {
		if d.DefectiveSince != nil {
			ids = append(ids, d.Id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	defects, err := tx.DeploymentDefects(ids)
	if err != nil {
		return err
	}
	for i := range deployments {
		deployments[i].Defects = defects[deployments[i].Id]
	}
	return nil
}
