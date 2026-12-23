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

package store_test

import (
	"context"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
)

// group is the entry of a device group with one member
func group(id string, defect string) []store.Dependency {
	entry := store.Dependency{Dependency: model.Dependency{Id: id, Kind: model.ResourceKindDeviceGroups, ResourceId: "g", Name: "lamps",
		ElementIds: []string{"lamp"}, Source: model.DependencySelection, UpdatedAt: t0}}
	if defect != "" {
		since := t0.Add(time.Minute)
		entry.Defect, entry.DefectSince = defect, &since
	}
	member := store.Dependency{ParentId: id, Dependency: model.Dependency{Id: id + "-m", Kind: model.ResourceKindDevices, ResourceId: "dev", Source: model.DependencySelection, UpdatedAt: t0}}
	return []store.Dependency{entry, member}
}

func dependencyIds(tx *store.Tx, version int) ([]string, error) {
	entries, err := tx.Dependencies("d", version)
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.Id)
	}
	return ids, err
}

// The list of a version goes with the version, when the cleanup removes it and when the
// deployment is deleted; an entry of a version that does not exist is refused (DEP-13).
func TestDependenciesGoWithTheirVersion(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if err := seedVersions(tx, "processes"); err != nil {
				return err
			}
			for _, version := range []int{4, 5} {
				if err := tx.ReplaceDependencies("d", version, group(fmt.Sprint("v", version), "")); err != nil {
					return err
				}
			}
			entries, err := tx.Dependencies("d", 5)
			if err != nil {
				return err
			}
			if len(entries) != 2 || entries[0].Id != "v5" || entries[1].ParentId != "v5" || !slices.Equal(entries[0].ElementIds, []string{"lamp"}) || entries[0].Name != "lamps" {
				return fmt.Errorf("the entry and its member are read back, direct first: %+v", entries)
			}
			if err = tx.RemoveUnusedVersions("d", nil, t0); err != nil {
				return err
			}
			if ids, err := dependencyIds(tx, 4); err != nil || len(ids) != 0 {
				return fmt.Errorf("the list of a removed version goes with it: %v %v", ids, err)
			}
			if ids, err := dependencyIds(tx, 5); err != nil || len(ids) != 2 {
				return fmt.Errorf("the current version keeps its list: %v %v", ids, err)
			}
			return nil
		})
		err := s.Tx(ctx, func(tx *store.Tx) error { return tx.ReplaceDependencies("d", 9, group("v9", "")) })
		if err == nil {
			t.Fatal("an entry of a version that does not exist is refused")
		}
		tx(t, s, func(tx *store.Tx) error {
			if err := tx.DeleteDeployment("d"); err != nil {
				return err
			}
			on, err := tx.DependenciesOn(model.ResourceKindDeviceGroups, "g", true)
			if err != nil || len(on) != 0 {
				return fmt.Errorf("the lists go with the deployment: %+v %v", on, err)
			}
			return nil
		})
	})
}

// A defective direct entry of the current version marks the deployment, which then starts
// nothing by message or timer; a defect of an older version does not, and the mark goes with the
// repair (DEP-14). Inserting a deployment does not take over a mark, e.g. from the cloud.
func TestADefectiveEntryOfTheCurrentVersionMarksTheDeployment(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		since := t0.Add(time.Hour)
		tx(t, s, func(tx *store.Tx) error {
			d := model.Deployment{Id: "d", Namespace: "processes", Name: "d", Owner: "alice", Version: 2, CreatedAt: t0, UpdatedAt: t0, DefectiveSince: &since}
			if err := tx.InsertDeployment(d); err != nil {
				return err
			}
			for version := 1; version <= 2; version++ {
				if err := tx.InsertDeploymentVersion(model.DeploymentVersion{DeploymentId: "d", Version: version, Xml: "<x/>", CreatedAt: t0}); err != nil {
					return err
				}
			}
			due := t0
			return tx.ReplaceStartEvents("d", []store.StartEvent{{Version: 2, ElementId: "byMessage", Kind: "message", MessageName: "go"}, {Version: 2, ElementId: "hourly", Kind: "timer", DueAt: &due}})
		})
		starts := func(tx *store.Tx) (int, error) {
			messages, err := tx.MessageStartEvents("go", "", 0)
			if err != nil {
				return 0, err
			}
			timers, err := tx.DueStartTimers(t0.Add(time.Hour), 10)
			return len(messages) + len(timers), err
		}
		tx(t, s, func(tx *store.Tx) error {
			d, err := tx.GetDeployment("d", false)
			if err != nil || d.DefectiveSince != nil {
				return fmt.Errorf("a new deployment has no mark: %+v %v", d.DefectiveSince, err)
			}
			if err = tx.ReplaceDependencies("d", 1, group("old", model.DefectDeleted)); err != nil {
				return err
			}
			if _, after, err := tx.SyncDeploymentDefect("d"); err != nil || after != nil {
				return fmt.Errorf("a defect of an older version does not mark: %v %v", after, err)
			}
			if err = tx.ReplaceDependencies("d", 2, group("current", model.DefectNoUsableMember)); err != nil {
				return err
			}
			before, after, err := tx.SyncDeploymentDefect("d")
			if err != nil || before != nil || after == nil || !after.Equal(t0.Add(time.Minute)) {
				return fmt.Errorf("a defect of the current version marks it since the defect: %v %v %v", before, after, err)
			}
			if n, err := starts(tx); err != nil || n != 0 {
				return fmt.Errorf("a defective deployment starts nothing by message or timer: %v %v", n, err)
			}
			defects, err := tx.DeploymentDefects([]string{"d", "other"})
			if err != nil {
				return err
			}
			expected := []model.Defect{{Kind: model.ResourceKindDeviceGroups, Id: "g", Name: "lamps", ElementIds: []string{"lamp"}, Reason: model.DefectNoUsableMember, Since: t0.Add(time.Minute)}}
			if len(defects) != 1 || fmt.Sprint(defects["d"]) != fmt.Sprint(expected) {
				return fmt.Errorf("the defects are those of the current version: %+v", defects)
			}
			if err = tx.ReplaceDependencies("d", 2, group("current", "")); err != nil {
				return err
			}
			if before, after, err = tx.SyncDeploymentDefect("d"); err != nil || before == nil || after != nil {
				return fmt.Errorf("the repair lifts the mark: %v %v %v", before, after, err)
			}
			if n, err := starts(tx); err != nil || n != 2 {
				return fmt.Errorf("a repaired deployment starts again: %v %v", n, err)
			}
			return nil
		})
	})
}

// Many enqueues of the same resource are one read, due at the earliest time; a message is not
// quiet; a claim hides the read from other replicas, and an enqueue during the claim keeps it due
// after the claim instead of removing it (DEP-13).
func TestDependencyRefreshesCoalesceAndSurviveAnOvertakenRead(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		later, earlier := t0.Add(time.Minute), t0.Add(time.Second)
		tx(t, s, func(tx *store.Tx) error {
			for _, enqueue := range []struct {
				due   time.Time
				quiet bool
			}{{later, true}, {earlier, false}, {later, true}} {
				if err := tx.EnqueueDependencyRefresh(model.ResourceKindDeviceGroups, "g", enqueue.due, enqueue.quiet); err != nil {
					return err
				}
			}
			r, found, err := tx.GetDependencyRefresh(model.ResourceKindDeviceGroups, "g")
			if err != nil || !found || !r.DueAt.Equal(earlier) || r.Quiet || r.Generation != 3 {
				return fmt.Errorf("one read at the earliest time, not quiet: %+v %v", r, err)
			}
			return nil
		})
		var claimed []store.DependencyRefresh
		tx(t, s, func(tx *store.Tx) (err error) {
			if claimed, err = tx.ClaimDependencyRefreshes(t0, t0.Add(time.Hour), 10); err != nil || len(claimed) != 0 {
				return fmt.Errorf("nothing is due before its time: %+v %v", claimed, err)
			}
			if claimed, err = tx.ClaimDependencyRefreshes(earlier, earlier.Add(time.Hour), 10); err != nil || len(claimed) != 1 {
				return fmt.Errorf("the due read is claimed: %+v %v", claimed, err)
			}
			again, err := tx.ClaimDependencyRefreshes(earlier.Add(time.Minute), earlier.Add(time.Hour), 10)
			if err != nil || len(again) != 0 {
				return fmt.Errorf("a claimed read is not claimed again: %+v %v", again, err)
			}
			return tx.EnqueueDependencyRefresh(model.ResourceKindDeviceGroups, "g", earlier, false)
		})
		tx(t, s, func(tx *store.Tx) error {
			if err := tx.FinishDependencyRefresh(claimed[0], nil, 0); err != nil {
				return err
			}
			r, found, err := tx.GetDependencyRefresh(model.ResourceKindDeviceGroups, "g")
			if err != nil || !found || r.DueAt == nil || !r.ClaimedUntil.Equal(time.UnixMilli(0).UTC()) {
				return fmt.Errorf("the overtaken read is due again: %+v %v", r, err)
			}
			next, err := tx.ClaimDependencyRefreshes(earlier, earlier.Add(time.Hour), 10)
			if err != nil || len(next) != 1 {
				return fmt.Errorf("and claimed after the first claim ended: %+v %v", next, err)
			}
			if err = tx.FinishDependencyRefresh(next[0], nil, 0); err != nil {
				return err
			}
			if _, found, err = tx.GetDependencyRefresh(model.ResourceKindDeviceGroups, "g"); err != nil || found {
				return fmt.Errorf("a finished read without state goes: %v %v", found, err)
			}
			return nil
		})
	})
}

// What reads learned stays without a due read; a confirmed deletion is found by its kind (DEP-14).
func TestDependencyResourceStateStays(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if err := tx.SetDependencyResourceState(model.ResourceKindDevices, "dev", nil, &t0); err != nil {
				return err
			}
			deleted, err := tx.DeletedResources(model.ResourceKindDevices, []string{"dev", "other"})
			if err != nil || !deleted["dev"] || deleted["other"] {
				return fmt.Errorf("the deleted device: %v %v", deleted, err)
			}
			if deleted, err = tx.DeletedResources(model.ResourceKindDeviceGroups, []string{"dev"}); err != nil || len(deleted) != 0 {
				return fmt.Errorf("of its kind only: %v %v", deleted, err)
			}
			if err = tx.SetDependencyResourceState(model.ResourceKindDevices, "dev", nil, nil); err != nil {
				return err
			}
			if _, found, err := tx.GetDependencyRefresh(model.ResourceKindDevices, "dev"); err != nil || found {
				return fmt.Errorf("without state and read the row goes: %v %v", found, err)
			}
			return nil
		})
	})
}

// Members are synchronised by difference: those that stay keep their entries, a defect that stays
// its time (DEP-13).
func TestSyncMembersWritesOnlyTheDifference(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if err := seedVersions(tx, "processes"); err != nil {
				return err
			}
			if err := tx.ReplaceDependencies("d", 5, group("p", "")); err != nil {
				return err
			}
			parent, err := tx.GetDependency("p")
			if err != nil {
				return err
			}
			if changed, err := tx.SyncMembers(parent, []store.Member{{DeviceId: "dev"}}, t0); err != nil || changed {
				return fmt.Errorf("the same members change nothing: %v %v", changed, err)
			}
			if changed, err := tx.SyncMembers(parent, []store.Member{{DeviceId: "dev", Defect: model.DefectNoAccess}, {DeviceId: "dev-2"}}, t0); err != nil || !changed {
				return fmt.Errorf("a new member and a defect: %v %v", changed, err)
			}
			if changed, err := tx.SyncMembers(parent, []store.Member{{DeviceId: "dev", Defect: model.DefectNoAccess}, {DeviceId: "dev-2"}}, t0.Add(time.Hour)); err != nil || changed {
				return fmt.Errorf("a defect that stays changes nothing: %v %v", changed, err)
			}
			entries, err := tx.Dependencies("d", 5)
			if err != nil || len(entries) != 3 {
				return fmt.Errorf("the group and two members: %+v %v", entries, err)
			}
			kept := entries[slices.IndexFunc(entries, func(e store.Dependency) bool { return e.ResourceId == "dev" })]
			if kept.Id != "p-m" || kept.Defect != model.DefectNoAccess || kept.DefectSince == nil || !kept.DefectSince.Equal(t0) {
				return fmt.Errorf("the member that stays keeps its entry, its defect its time: %+v", kept)
			}
			return nil
		})
	})
}

// A finished read whose row stays for its state is quiet again, so that a later quiet enqueue,
// e.g. the periodic read, is no read a message asked for (DEP-14).
func TestAFinishedReadIsQuietAgain(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if err := tx.EnqueueDependencyRefresh(model.ResourceKindDevices, "dev", t0, false); err != nil {
				return err
			}
			if err := tx.SetDependencyResourceState(model.ResourceKindDevices, "dev", nil, &t0); err != nil {
				return err
			}
			claimed, err := tx.ClaimDependencyRefreshes(t0, t0.Add(time.Hour), 10)
			if err != nil || len(claimed) != 1 || claimed[0].Quiet {
				return fmt.Errorf("the read a message asked for: %+v %v", claimed, err)
			}
			if err = tx.FinishDependencyRefresh(claimed[0], nil, 0); err != nil {
				return err
			}
			if err = tx.EnqueueDependencyRefresh(model.ResourceKindDevices, "dev", t0, true); err != nil {
				return err
			}
			r, found, err := tx.GetDependencyRefresh(model.ResourceKindDevices, "dev")
			if err != nil || !found || !r.Quiet || r.DeletedAt == nil {
				return fmt.Errorf("the next quiet read is quiet: %+v %v", r, err)
			}
			return nil
		})
	})
}

// The periodic read is claimed once per interval for all replicas together (DEP-13).
func TestTheRecheckIsClaimedOncePerInterval(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			for _, step := range []struct {
				at      time.Duration
				claimed bool
			}{{0, true}, {5 * time.Minute, false}, {10 * time.Minute, true}, {19 * time.Minute, false}, {20 * time.Minute, true}} {
				claimed, err := tx.ClaimDependencyRecheck(t0.Add(step.at), 10*time.Minute)
				if err != nil || claimed != step.claimed {
					return fmt.Errorf("at %v: %v %v", step.at, claimed, err)
				}
			}
			return nil
		})
	})
}

// A claim raises the generation: a replica whose claim ran out finds another generation once a
// second replica claimed the read, and writes nothing (DEP-13).
func TestAClaimAfterAnExpiredOneHasANewGeneration(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if err := tx.EnqueueDependencyRefresh(model.ResourceKindDeviceGroups, "g", t0, false); err != nil {
				return err
			}
			first, err := tx.ClaimDependencyRefreshes(t0, t0.Add(time.Minute), 10)
			if err != nil || len(first) != 1 {
				return fmt.Errorf("claimed: %+v %v", first, err)
			}
			second, err := tx.ClaimDependencyRefreshes(t0.Add(2*time.Minute), t0.Add(3*time.Minute), 10)
			if err != nil || len(second) != 1 || second[0].Generation == first[0].Generation {
				return fmt.Errorf("claimed again after the first claim ran out, with another generation: %+v %+v %v", first, second, err)
			}
			return nil
		})
	})
}

// Each occurrence of the access check is claimed by one replica, apart from the recheck, an
// earlier one after a later not at all; it queues every device group and device a direct entry
// names, members not (SNRGY-3936).
func TestTheAccessCheckIsClaimedOncePerOccurrenceAndNamesTheDirectEntries(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if claimed, err := tx.ClaimDependencyRecheck(t0, 10*time.Minute); err != nil || !claimed {
				return fmt.Errorf("precondition: the recheck is claimed: %v %v", claimed, err)
			}
			for _, step := range []struct {
				at      time.Duration
				claimed bool
			}{{0, true}, {0, false}, {24 * time.Hour, true}, {0, false}, {24 * time.Hour, false}} {
				claimed, err := tx.ClaimDependencyAccessCheck(t0.Add(step.at))
				if err != nil || claimed != step.claimed {
					return fmt.Errorf("at %v: %v %v", step.at, claimed, err)
				}
			}
			if err := seedVersions(tx, "processes"); err != nil {
				return err
			}
			device := store.Dependency{Dependency: model.Dependency{Id: "dev-entry", Kind: model.ResourceKindDevices, ResourceId: "dev-direct", Source: model.DependencySelection, UpdatedAt: t0}}
			pipeline := store.Dependency{Dependency: model.Dependency{Id: "p-entry", Kind: model.ResourceKindPipelines, ResourceId: "p", Source: model.DependencySelection, UpdatedAt: t0}}
			if err := tx.ReplaceDependencies("d", 5, append(group("v5", ""), device, pipeline)); err != nil {
				return err
			}
			if err := tx.ReplaceDependencies("d", 4, group("v4", "")); err != nil {
				return err
			}
			resources, err := tx.DirectResources()
			expected := []model.SelectedResource{{Kind: model.ResourceKindDeviceGroups, Id: "g"}, {Kind: model.ResourceKindDevices, Id: "dev-direct"}}
			if err != nil || !slices.Equal(resources, expected) {
				return fmt.Errorf("each group and device of a direct entry once: %+v %v", resources, err)
			}
			return nil
		})
	})
}

// The deployments of an owner with a defective current version are read for the notification of
// the owner (SNRGY-3936).
func TestTheDefectiveDeploymentsOfAnOwner(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if err := seedVersions(tx, "processes"); err != nil {
				return err
			}
			if defective, err := tx.DefectiveDeploymentsOf("alice"); err != nil || len(defective) != 0 {
				return fmt.Errorf("none yet: %+v %v", defective, err)
			}
			if err := tx.ReplaceDependencies("d", 5, group("v5", model.DefectNoAccess)); err != nil {
				return err
			}
			if _, _, err := tx.SyncDeploymentDefect("d"); err != nil {
				return err
			}
			defective, err := tx.DefectiveDeploymentsOf("alice")
			if err != nil || len(defective) != 1 || defective[0].Id != "d" || defective[0].DefectiveSince == nil {
				return fmt.Errorf("the deployment of alice: %+v %v", defective, err)
			}
			if other, err := tx.DefectiveDeploymentsOf("bob"); err != nil || len(other) != 0 {
				return fmt.Errorf("not of bob: %+v %v", other, err)
			}
			return nil
		})
	})
}

// A replica that finishes a read while a message queues the same resource again keeps that
// enqueue: the finish locks the row before it compares the generation, so that an enqueue that
// commits in between is neither overwritten nor deleted (Postgres read committed; SQLite
// transactions are exclusive). Otherwise the owner notification or the read after a RIGHTS message
// that came during a read would be lost.
func TestAnEnqueueDuringTheFinishOfAReadIsKept(t *testing.T) {
	s := storetest.OpenPostgres(t)
	ctx := context.Background()
	tx(t, s, func(tx *store.Tx) error { return tx.EnqueueDependencyRefresh("owners", "alice", t0, false) })
	var claimed store.DependencyRefresh
	tx(t, s, func(tx *store.Tx) error {
		r, err := tx.ClaimDependencyRefreshes(t0, t0.Add(time.Minute), 10)
		if err != nil || len(r) != 1 {
			return fmt.Errorf("claim: %+v %v", r, err)
		}
		claimed = r[0]
		return nil
	})
	enqueued, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 2)
	go func() {
		done <- s.Tx(ctx, func(tx *store.Tx) error {
			if err := tx.EnqueueDependencyRefresh("owners", "alice", t0.Add(time.Minute), false); err != nil {
				return err
			}
			close(enqueued)
			<-release
			return nil
		})
	}()
	<-enqueued
	go func() {
		done <- s.Tx(ctx, func(tx *store.Tx) error { return tx.FinishDependencyRefresh(claimed, nil, 0) })
	}()
	// the finish waits for the row of the enqueue, which commits only now
	time.Sleep(300 * time.Millisecond)
	close(release)
	for i := 0; i < 2; i++ {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	tx(t, s, func(tx *store.Tx) error {
		r, found, err := tx.GetDependencyRefresh("owners", "alice")
		if err != nil || !found || r.DueAt == nil || !r.DueAt.Equal(t0) {
			return fmt.Errorf("the enqueue keeps the row due: %v %+v %v", found, r, err)
		}
		return nil
	})
}

// Descriptions derived again are stored only over those of a derivation whose ticket, taken before
// its reads, is not later, so that two replicas deriving the same version at once leave those of
// the later read (SNRGY-3936).
func TestDescriptionsOfAnEarlierDerivationAreNotStoredOverALaterOne(t *testing.T) {
	storetest.Run(t, func(t *testing.T, s *store.Store) {
		tx(t, s, func(tx *store.Tx) error {
			if err := seedVersions(tx, "processes"); err != nil {
				return err
			}
			earlier, err := tx.DescribeTicket()
			if err != nil {
				return err
			}
			later, err := tx.DescribeTicket()
			if err != nil || later <= earlier {
				return fmt.Errorf("tickets grow: %v %v %v", earlier, later, err)
			}
			description := func(id string) []model.EventDescription {
				return []model.EventDescription{{Id: id, DeploymentId: "d", Version: 5, ElementId: "wait", Namespace: "processes", Owner: "alice",
					MessageName: "d_wait", Topic: "t", Script: "true", ValueVariable: "v"}}
			}
			if written, err := tx.ReplaceEventDescriptionsOf("d", 5, later, description("later"), nil, t0); err != nil || !written {
				return fmt.Errorf("the later read is stored: %v %v", written, err)
			}
			if written, err := tx.ReplaceEventDescriptionsOf("d", 5, earlier, description("earlier"), nil, t0); err != nil || written {
				return fmt.Errorf("the earlier read is not stored over it: %v %v", written, err)
			}
			stored, err := tx.ListEventDescriptions("d", 5)
			if err != nil || len(stored) != 1 || stored[0].Id != "later" {
				return fmt.Errorf("the descriptions of the later read stay: %+v %v", stored, err)
			}
			if written, err := tx.ReplaceEventDescriptionsOf("d", 5, later, description("same"), nil, t0); err != nil || !written {
				return fmt.Errorf("the same ticket writes again: %v %v", written, err)
			}
			return nil
		})
	})
}

// Replicas that claim and finish reads while messages queue single reads and the access check
// queues many, in the order of the controller (kind, then id), neither deadlock nor fail on
// Postgres, where finishing locks the row (SNRGY-3936).
func TestConcurrentClaimsFinishesAndEnqueuesDoNotDeadlock(t *testing.T) {
	s := storetest.OpenPostgres(t)
	ctx := context.Background()
	ids := []string{"a", "b", "c", "d", "e", "f"}
	var mux sync.Mutex
	var failures []error
	note := func(err error) {
		if err != nil {
			mux.Lock()
			failures = append(failures, err)
			mux.Unlock()
		}
	}
	var wg sync.WaitGroup
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(w)))
			for i := 0; i < 60; i++ {
				now := t0.Add(time.Duration(i) * time.Second)
				switch r.Intn(3) {
				case 0:
					var claimed []store.DependencyRefresh
					note(s.Tx(ctx, func(tx *store.Tx) (err error) {
						claimed, err = tx.ClaimDependencyRefreshes(now.Add(time.Hour), now.Add(time.Hour+time.Second), 3)
						return err
					}))
					for _, c := range claimed {
						note(s.Tx(ctx, func(tx *store.Tx) error { return tx.FinishDependencyRefresh(c, nil, 0) }))
					}
				case 1:
					note(s.Tx(ctx, func(tx *store.Tx) error {
						return tx.EnqueueDependencyRefresh(model.ResourceKindDevices, ids[r.Intn(len(ids))], now, false)
					}))
				default:
					note(s.Tx(ctx, func(tx *store.Tx) error {
						for _, kind := range []string{model.ResourceKindDeviceGroups, model.ResourceKindDevices} {
							for _, id := range ids {
								if err := tx.EnqueueDependencyRefresh(kind, id, now, true); err != nil {
									return err
								}
							}
						}
						return nil
					}))
				}
			}
		}(w)
	}
	wg.Wait()
	deadlocks := 0
	for _, err := range failures {
		if strings.Contains(err.Error(), "deadlock") {
			deadlocks++
		}
	}
	if len(failures) > 0 {
		t.Fatalf("%v failures, %v of them deadlocks: %v", len(failures), deadlocks, failures[0])
	}
}
