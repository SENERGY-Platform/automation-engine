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

package engine

import (
	"errors"
	"strings"
	"testing"
	"time"

	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
)

// markDefective gives the current version 1 a device group entry with the defect, empty repairs
// it, and sets the mark of the deployment from it (DEP-14)
func (this *harness) markDefective(deploymentId string, defect string) {
	this.t.Helper()
	err := this.s.Tx(ctx, func(tx *store.Tx) error {
		entry := store.Dependency{Dependency: model.Dependency{Id: deploymentId + "-g", Kind: model.ResourceKindDeviceGroups, ResourceId: "g", Name: "lamps",
			ElementIds: []string{"lamp"}, Source: model.DependencySelection, Defect: defect, UpdatedAt: this.now()}}
		if defect != "" {
			since := this.now()
			entry.DefectSince = &since
		}
		if err := tx.ReplaceDependencies(deploymentId, 1, []store.Dependency{entry}); err != nil {
			return err
		}
		_, _, err := tx.SyncDeploymentDefect(deploymentId)
		return err
	})
	if err != nil {
		this.t.Fatal(err)
	}
}

// A defective deployment starts nothing: no timer start, no message start, no schedule, no start
// by request and no restart; its running instances go on. Repaired, it starts as before (DEP-14).
func TestDefectiveDeploymentStartsNothing(t *testing.T) {
	run(t, func(t *testing.T, h *harness) {
		d := h.deploy(b.Process(b.Message("m", "go"), b.Message("n", "never"), b.StartTimer("hourly", "timeCycle", "0 0 * * * ?"), b.StartMessage("byMessage", "m"), b.End("end"),
			b.Start("start"), b.CatchMessage("wait", "n"), b.End("waited"),
			b.Flow("hourly", "end"), b.Flow("byMessage", "end"), b.Flow("start", "wait"), b.Flow("wait", "waited")))
		running := h.start(d, nil)
		count := func() int {
			var page model.Page[model.Instance]
			if err := h.s.Tx(ctx, func(tx *storeTx) (err error) {
				page, err = tx.ListInstances("processes", model.InstanceListOptions{DeploymentId: d}, adminAccess)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			return page.Total
		}
		due := h.now().Add(time.Minute)
		if err := h.s.Tx(ctx, func(tx *storeTx) error {
			return tx.SaveSchedule(model.Schedule{Id: "s1", Namespace: "processes", DeploymentId: d, Owner: "owner", Cron: "* * * * *", NextDue: &due, CreatedAt: h.now(), UpdatedAt: h.now()})
		}); err != nil {
			t.Fatal(err)
		}
		h.markDefective(d, model.DefectDeleted)
		h.advance(30 * time.Minute) // 11:00 for the timer, the schedule due several times
		h.advance(0)
		h.correlate(model.MessageInput{Name: "go"})
		_, _, err := h.e.StartInstance(ctx, StartRequest{DeploymentId: d, Owner: "owner"})
		if !errors.Is(err, model.ErrConflict) || !strings.Contains(err.Error(), "device-groups lamps (g) of lamp: deleted") {
			t.Errorf("a start by request is refused naming the defect: %v", err)
		}
		if _, err = h.e.RestartInstance(ctx, running.Id, 0, model.CauseRestart); !errors.Is(err, model.ErrConflict) {
			t.Errorf("a restart is refused: %v", err)
		}
		if n := count(); n != 1 {
			t.Fatalf("nothing starts while defective, got %v instances", n)
		}
		h.expectState(running.Id, model.StateRunning)
		var schedule model.Schedule
		_ = h.s.Tx(ctx, func(tx *storeTx) (err error) { schedule, err = tx.GetSchedule("s1"); return err })
		if schedule.NextDue == nil || !schedule.NextDue.After(due) {
			t.Errorf("a skipped schedule moves on to its next time: %v", schedule.NextDue)
		}

		h.markDefective(d, "")
		h.correlate(model.MessageInput{Name: "go"})
		if n := count(); n != 2 {
			t.Fatalf("repaired, a message starts again: %v", n)
		}
		h.start(d, nil)
	})
}

// An instance ended by a defective dependency gets an incident at the element that names it and
// no restart, even where the incident handling restarts; its owner is told (DEP-14).
func TestEndWithDefectEndsTheRunningInstancesOfTheVersionWithoutRestart(t *testing.T) {
	run(t, func(t *testing.T, h *harness) {
		d := h.deployWith("processes", b.Process(b.Message("n", "never"), b.Start("start"), b.CatchMessage("wait", "n"), b.End("end"),
			b.Flow("start", "wait"), b.Flow("wait", "end")), model.IncidentHandling{Restart: true, Notify: true})
		first, second := h.start(d, nil), h.start(d, nil)
		var ended int
		err := h.s.Tx(ctx, func(tx *store.Tx) (err error) {
			ended, err = h.e.EndWithDefect(tx, d, 1, "wait", "device-groups g of element wait was deleted")
			return err
		})
		if err != nil || ended != 2 {
			t.Fatalf("both running instances end: %v %v", ended, err)
		}
		for _, id := range []string{first.Id, second.Id} {
			inst := h.expectState(id, model.StateIncident)
			if inst.RestartAt != nil {
				t.Errorf("no restart is scheduled: %v", inst.RestartAt)
			}
			incidents := h.incidents(id)
			if len(incidents) != 1 || incidents[0].ElementId != "wait" || !strings.Contains(incidents[0].Message, "device-groups g") {
				t.Errorf("the incident names element and resource: %+v", incidents)
			}
		}
		h.advance(time.Hour)
		h.expectState(first.Id, model.StateIncident)
		if err = h.s.Tx(ctx, func(tx *store.Tx) (err error) {
			ended, err = h.e.EndWithDefect(tx, d, 1, "wait", "again")
			return err
		}); err != nil || ended != 0 {
			t.Fatalf("an ended instance is not ended again: %v %v", ended, err)
		}
		h.process()
		told := 0
		for _, n := range h.notifier.messages() {
			if strings.Contains(n.Message, "device-groups g") {
				told++
				if strings.Contains(n.Message, "restarted") {
					t.Errorf("the notification promises no restart: %v", n.Message)
				}
			}
		}
		if told != 2 {
			t.Errorf("the owner is told of each instance: %+v", h.notifier.messages())
		}
	})
}
