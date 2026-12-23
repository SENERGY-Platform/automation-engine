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

package server_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/client"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/mqtt"
	"github.com/SENERGY-Platform/automation-engine/pkg/server"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
	"github.com/SENERGY-Platform/models/go/models"
)

// rightsMessage sends the message permissions-v2 publishes on devices or device-groups after a
// change of the rights of a resource. The rights it carries say execute for alice as given, the
// previous ones the opposite; the engine reads the right again instead of trusting either.
func (this *dependencyEnv) rightsMessage(topic string, id string, execute bool) {
	this.t.Helper()
	right := func(execute bool) string {
		return fmt.Sprintf(`{"user_rights":{"alice":{"read":true,"write":true,"execute":%v,"administrate":true}},"group_rights":{},"keycloak_groups_rights":{}}`, execute)
	}
	message := []byte(fmt.Sprintf(`{"command":"RIGHTS","id":%q,"rights":%v,"previous":%v}`, id, right(execute), right(!execute)))
	handle := this.srv.HandleDeviceMessage
	if topic == model.ResourceKindDeviceGroups {
		handle = this.srv.HandleDeviceGroupMessage
	}
	if err := handle(this.ctx, message); err != nil {
		this.t.Fatal(err)
	}
}

// process does the reads due at now once
func (this *dependencyEnv) process(now time.Time) {
	this.t.Helper()
	if err := this.srv.Controller.ProcessDependencyRefreshes(this.ctx, now); err != nil {
		this.t.Fatal(err)
	}
}

// notifications lists the queued notifications, by user
func (this *dependencyEnv) notifications() map[string][]store.Notification {
	this.t.Helper()
	result := map[string][]store.Notification{}
	err := this.srv.Store.Tx(this.ctx, func(tx *store.Tx) error {
		due, err := tx.DueNotifications(time.Now().Add(24*time.Hour), 100)
		for _, n := range due {
			result[n.UserId] = append(result[n.UserId], n)
		}
		return err
	})
	if err != nil {
		this.t.Fatal(err)
	}
	return result
}

// A device a selection names that the owner may no longer use is a defect of the deployment
// (SNRGY-3936): the RIGHTS message on devices makes the engine read the right of the owner again,
// whatever the message says; the first read marks and refuses starts, a second one after the
// delay confirms it and ends the running instance. A duplicate message changes nothing; the
// regrant lifts the defect, whatever that message says, and the ended instance stays ended.
func TestARevokedRightOnASelectedDeviceIsADefectUntilItIsGrantedAgain(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	checks := len(e.repo.rightsChecks())
	e.repo.deny("dev-direct", true)
	// the message claims the right is there
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", true)
	now := time.Now()
	e.process(now)
	if read := e.repo.rightsChecks()[checks:]; !slices.Equal(read, []string{"devices dev-direct [x]"}) {
		t.Fatalf("the execute right on the device is read again: %v", read)
	}
	device := e.entry(model.ResourceKindDevices, "dev-direct")
	if device.Defect != model.DefectNoAccess || device.DefectSince == nil {
		t.Fatalf("the selected device is defective: %+v", device)
	}
	d := e.deployment()
	if d.DefectiveSince == nil || len(d.Defects) != 1 || d.Defects[0].Reason != model.DefectNoAccess || d.Defects[0].Id != "dev-direct" || !slices.Equal(d.Defects[0].ElementIds, []string{"switch"}) {
		t.Fatalf("the deployment carries the defect: %+v", d)
	}
	var status *model.Error
	if _, err := e.start(); !errors.As(err, &status) || status.Kind != model.KindConflict || !strings.Contains(err.Error(), "dev-direct") {
		t.Fatalf("a start is refused with 409: %v", err)
	}
	if e.state(inst.Id) != model.StateRunning {
		t.Fatal("the first read only marks")
	}
	e.process(now)
	ended, err := e.api.GetInstance(e.ctx, alice, "processes", inst.Id)
	if err != nil || ended.State != model.StateIncident || !strings.Contains(ended.EndReason, "dev-direct") || !strings.Contains(ended.EndReason, "may no longer be used") {
		t.Fatalf("the second read confirms it and ends the instance: %+v %v", ended, err)
	}
	incidents, err := e.api.ListIncidents(e.ctx, alice, "processes", model.IncidentListOptions{InstanceId: inst.Id})
	if err != nil || len(incidents.Items) != 1 || incidents.Items[0].ElementId != "switch" {
		t.Fatalf("the incident is at the element of the device: %+v %v", incidents, err)
	}

	since := e.entry(model.ResourceKindDevices, "dev-direct").DefectSince
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	e.settle(time.Now())
	if device := e.entry(model.ResourceKindDevices, "dev-direct"); device.Defect != model.DefectNoAccess || !device.DefectSince.Equal(*since) {
		t.Fatalf("a duplicate message keeps the defect and its time: %+v", device)
	}

	e.repo.deny("dev-direct", false)
	// the message claims the right is gone
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	e.settle(time.Now())
	if device := e.entry(model.ResourceKindDevices, "dev-direct"); device.Defect != "" || device.DefectSince != nil {
		t.Fatalf("the regrant lifts the defect: %+v", device)
	}
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("and the mark: %+v", d)
	}
	if _, err := e.start(); err != nil {
		t.Fatalf("starts work again: %v", err)
	}
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("the ended instance stays ended")
	}
}

// A RIGHTS message that says a right was taken changes nothing while permissions-v2 still grants
// it: the message is a reason to read, not the answer (SNRGY-3936).
func TestARightsMessageIsNotTrusted(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", false)
	e.settle(time.Now())
	e.settle(time.Now())
	if d := e.deployment(); d.DefectiveSince != nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("nothing changes: %+v", d)
	}
}

// A device group a selection names that the owner may no longer execute is a defect of its entry
// (SNRGY-3936), confirmed like one of its members; what of the group the owner may use is not
// read then, the members stay as they were. The regrant lifts it and reads the members again.
func TestARevokedRightOnASelectedGroupIsADefectUntilItIsGrantedAgain(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	before := e.entry(model.ResourceKindDeviceGroups, "g1")
	e.repo.denyGroup("g1", true)
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", true)
	now := time.Now()
	e.process(now)
	group := e.entry(model.ResourceKindDeviceGroups, "g1")
	if group.Defect != model.DefectNoAccess || len(group.Members) != 2 || group.Members[0].Id != before.Members[0].Id || group.Members[0].Defect != "" {
		t.Fatalf("the group entry is defective, its members stay as they were: %+v", group)
	}
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("marked at the first read, the instance runs on: %+v", d)
	}
	e.process(now)
	ended, err := e.api.GetInstance(e.ctx, alice, "processes", inst.Id)
	if err != nil || ended.State != model.StateIncident || !strings.Contains(ended.EndReason, "g1") || !strings.Contains(ended.EndReason, "may no longer be used") {
		t.Fatalf("the second read ends the instance: %+v %v", ended, err)
	}
	e.repo.denyGroup("g1", false)
	e.repo.set("g1", "dev-2", "dev-3")
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", false)
	e.settle(time.Now())
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != "" || !slices.Equal(members(group), []string{"dev-2", "dev-3"}) {
		t.Fatalf("the regrant lifts the defect, the members are read again: %+v", group)
	}
	if _, err := e.start(); err != nil {
		t.Fatalf("starts work again: %v", err)
	}
}

// A right that cannot be read changes nothing; the read is repeated with backoff (SNRGY-3936).
func TestAFailedReadOfARightChangesNothing(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.deny("dev-direct", true)
	e.repo.setRightsStatus(http.StatusServiceUnavailable)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	now := time.Now()
	e.process(now)
	if device := e.entry(model.ResourceKindDevices, "dev-direct"); device.Defect != "" {
		t.Fatalf("nothing learned: %+v", device)
	}
	r, found := e.refresh(model.ResourceKindDevices, "dev-direct")
	if !found || r.Attempts != 1 || r.DueAt == nil || !r.DueAt.After(now) {
		t.Fatalf("read again later: %+v", r)
	}
	e.repo.setRightsStatus(0)
	e.process(*r.DueAt)
	if device := e.entry(model.ResourceKindDevices, "dev-direct"); device.Defect != model.DefectNoAccess {
		t.Fatalf("the repeated read finds it: %+v", device)
	}
}

// Decision B of 2026-12-22: a missing right found without a fresh message only marks. The first
// read of a right, e.g. of a version filled at the start, ends no instance, also when a message
// asked for it, since the right may have been missing long before (SNRGY-3936).
func TestTheFirstReadOfARightEndsNoInstance(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		if err := tx.ReplaceDependencies(e.deploy.Id, 1, nil); err != nil {
			return err
		}
		_, _, err := tx.SyncDeploymentDefect(e.deploy.Id)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	e.repo.deny("dev-direct", true)
	e.srv.Controller.FillDependencies(e.ctx)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	now := time.Now()
	e.settle(now)
	e.settle(now.Add(recheck))
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("marked, the instance runs on: %+v", d)
	}
}

// accessCheck runs the access check as a replica that last looked a day before now
func (this *dependencyEnv) accessCheck(now time.Time) {
	this.t.Helper()
	if err := this.srv.Controller.CheckDependencyAccess(this.ctx, now.Add(-25*time.Hour), now); err != nil {
		this.t.Fatal(err)
	}
}

// The access check reads the rights of every selected device and group without a message, e.g.
// for a right lost through a Keycloak group, which publishes nothing; what it finds only marks.
// It runs at the occurrences of its schedule in the timezone, each once for all replicas, none a
// replica started after it, and not at all when switched off (SNRGY-3936).
func TestTheAccessCheckRunsOnItsScheduleAndOnlyMarks(t *testing.T) {
	e := newDependencyEnvWith(t, func(c *configuration.Config) {
		c.Timezone, c.DependencyAccessCheckSchedule = "Europe/Berlin", "0 3 * * *"
	})
	inst := e.started()
	e.repo.deny("dev-direct", true)
	e.repo.denyGroup("g1", true)
	// 03:00 in Berlin is 02:00 UTC in January
	day := time.Date(2027, time.January, 14, 0, 0, 0, 0, time.UTC)
	check := func(since, now time.Duration, queued int, what string) {
		t.Helper()
		if err := e.srv.Controller.CheckDependencyAccess(e.ctx, day.Add(since), day.Add(now)); err != nil {
			t.Fatal(err)
		}
		if n := e.queued(day.Add(now)); n != queued {
			t.Fatalf("%v: %v queued, want %v", what, n, queued)
		}
	}
	check(time.Hour, 110*time.Minute, 0, "before the occurrence")
	check(110*time.Minute, 121*time.Minute, 2, "the occurrence queues the selected group and device")
	e.settle(day.Add(121 * time.Minute))
	e.settle(day.Add(121*time.Minute + recheck))
	d := e.deployment()
	if d.DefectiveSince == nil || len(d.Defects) != 2 || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("both are marked, the instance runs on: %+v", d)
	}
	check(115*time.Minute, 122*time.Minute+recheck, 0, "another replica that looked before the occurrence")
	check(150*time.Minute, 160*time.Minute, 0, "a replica started after the occurrence")
	check(122*time.Minute+recheck, 210*time.Minute, 0, "03:00 UTC, no occurrence in Berlin")
	check(25*time.Hour, 26*time.Hour+5*time.Minute, 2, "the next night")
	e.settle(day.Add(26*time.Hour + 5*time.Minute))
	// all replicas were down for two nights: the one that looks first runs the last occurrence
	check(26*time.Hour+5*time.Minute, 74*time.Hour+30*time.Minute, 2, "the last of the missed occurrences")
	e.settle(day.Add(74*time.Hour + 30*time.Minute))
	check(73*time.Hour+55*time.Minute, 74*time.Hour+35*time.Minute, 0, "no replica runs it again")

	off := newDependencyEnvWith(t, func(c *configuration.Config) { c.DependencyAccessCheckSchedule = "off" })
	if err := off.srv.Controller.CheckDependencyAccess(off.ctx, day, day.Add(72*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := off.queued(day.Add(72 * time.Hour)); n != 0 {
		t.Fatalf("switched off, nothing is queued: %v", n)
	}
}

// The cloud cannot end the instances of a gateway: a missing right only marks its deployment
// (SNRGY-3936, DEP-14).
func TestARevokedRightEndsNoInstanceOfAGateway(t *testing.T) {
	e := newDependencyEnv(t)
	const id = "on-gateway"
	now := time.Now()
	err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		if err := tx.InsertDeployment(model.Deployment{Id: id, Namespace: "processes", Name: "gw", Owner: "alice", Version: 1, NetworkId: "hub-1", CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		if err := tx.InsertDeploymentVersion(model.DeploymentVersion{DeploymentId: id, Version: 1, Xml: waitingProcess(), CreatedAt: now,
			Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
			return err
		}
		inst := store.Instance{Instance: model.Instance{Id: "i-gw", Namespace: "processes", Owner: "alice", DeploymentId: id, DeploymentVersion: 1, Run: 1, State: model.StateRunning,
			NetworkId: "hub-1", CreatedAt: now, StartedAt: now, LastActivityAt: now}, ActivityMinSeq: 1}
		if err := tx.InsertInstance(inst); err != nil {
			return err
		}
		return tx.InsertRun(model.Run{InstanceId: "i-gw", Run: 1, DeploymentVersion: 1, Cause: model.CauseStart, State: model.StateRunning, StartedAt: now})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.srv.Controller.RefreshDependencies(e.ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	e.settle(time.Now())
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	e.settle(time.Now())
	var inst store.Instance
	var d model.Deployment
	err = e.srv.Store.Tx(e.ctx, func(tx *store.Tx) (err error) {
		if inst, err = tx.GetInstance("i-gw", false); err != nil {
			return err
		}
		d, err = tx.GetDeployment(id, false)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if d.DefectiveSince == nil || inst.State != model.StateRunning {
		t.Fatalf("marked, the instance of the gateway runs on: %+v %v", d.DefectiveSince, inst.State)
	}
}

// eventDevices lists the devices of the event descriptions of the current version of a deployment
func (this *dependencyEnv) eventDevices(deploymentId string) []string {
	this.t.Helper()
	descriptions, err := this.srv.Controller.ListEventDescriptions(this.ctx, alice, "processes", deploymentId)
	if err != nil {
		this.t.Fatal(err)
	}
	result := []string{}
	for _, d := range descriptions {
		result = append(result, d.DeviceId)
	}
	slices.Sort(result)
	return result
}

// deployEvent deploys a process that waits for a device event of the selection
func (this *dependencyEnv) deployEvent(selection model.Selection) model.Deployment {
	this.t.Helper()
	d, err := this.srv.Controller.CreateDeployment(this.ctx, alice, "processes", model.DeploymentInput{Name: "event",
		Xml:        b.Process(b.Start("start"), b.CatchDeviceEvent("reading"), b.End("end"), b.Flow("start", "reading"), b.Flow("reading", "end")),
		Selections: map[string]model.Selection{"reading": selection}})
	if err != nil {
		this.t.Fatal(err)
	}
	this.settle(time.Now())
	return d
}

// While a group keeps a device the owner may use, its events follow the rights on the members:
// the descriptions are derived again once a read finds a member without right or with it again,
// and the process waits on (SNRGY-3936).
func TestTheEventsOfAGroupFollowTheRightsOnItsMembers(t *testing.T) {
	e := newDependencyEnv(t)
	d := e.deployEvent(model.Selection{DeviceGroupId: "g1"})
	if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-1", "dev-2"}) {
		t.Fatalf("precondition: an event per member: %v", devices)
	}
	e.repo.deny("dev-1", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-1", true)
	e.settle(time.Now())
	if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-2"}) {
		t.Fatalf("the member without right has no event: %v", devices)
	}
	current, err := e.srv.Controller.GetDeployment(e.ctx, alice, "processes", d.Id)
	if err != nil || current.DefectiveSince != nil {
		t.Fatalf("the group keeps a usable member, the deployment is not defective: %+v %v", current, err)
	}
	e.repo.deny("dev-1", false)
	e.rightsMessage(model.ResourceKindDevices, "dev-1", false)
	e.settle(time.Now())
	if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-1", "dev-2"}) {
		t.Fatalf("the regranted member has its event again: %v", devices)
	}
}

// A device an event selects directly that the owner may no longer read is left out of the
// descriptions derived again instead of failing them, and is back after the regrant; a deploy
// stays strict (SNRGY-3936).
func TestTheEventOfADeviceWithoutRightIsLeftOut(t *testing.T) {
	e := newDependencyEnv(t)
	d := e.deployEvent(model.Selection{DeviceId: "dev-direct"})
	if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-direct"}) {
		t.Fatalf("precondition: %v", devices)
	}
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", true)
	e.settle(time.Now())
	if devices := e.eventDevices(d.Id); len(devices) != 0 {
		t.Fatalf("no event of the device without right: %v", devices)
	}
	if r, _ := e.refresh(model.ResourceKindDevices, "dev-direct"); r.Attempts != 0 {
		t.Fatalf("describing again did not fail: %+v", r)
	}
	if _, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{
		Xml:        b.Process(b.Start("start"), b.CatchDeviceEvent("reading"), b.End("end"), b.Flow("start", "reading"), b.Flow("reading", "end")),
		Selections: map[string]model.Selection{"reading": {DeviceId: "dev-direct"}}}); err == nil {
		t.Fatal("a deploy with the device is refused")
	}
	e.repo.deny("dev-direct", false)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	e.settle(time.Now())
	if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-direct"}) {
		t.Fatalf("the regrant brings the event back: %v", devices)
	}
}

// The owner gets one notification for all deployments that became defective, built a short time
// after the first change so that the changes until then are one; a later change replaces one that
// is not sent yet. Another owner gets an own one (SNRGY-3936, NOTIFY_OWNER_ON_LOST_ACCESS).
func TestTheOwnerGetsOneNotificationForAllDefectiveDeployments(t *testing.T) {
	e := newDependencyEnv(t)
	second, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{Name: "second", Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-other"}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.srv.Controller.CreateDeployment(e.ctx, bob, "processes", model.DeploymentInput{Name: "of bob", Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
		t.Fatal(err)
	}
	e.settle(time.Now())
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	e.settle(time.Now())
	e.repo.deny("dev-other", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-other", false)
	e.settle(time.Now())
	if queued := e.notifications(); len(queued) != 0 {
		t.Fatalf("nothing before the delay: %+v", queued)
	}
	later := time.Now().Add(2 * time.Minute)
	e.process(later)
	queued := e.notifications()
	if len(queued["alice"]) != 1 || len(queued["bob"]) != 1 {
		t.Fatalf("one notification per owner: %+v", queued)
	}
	n := queued["alice"][0]
	if n.Tag == "" || !strings.Contains(n.Message, e.deploy.Id) || !strings.Contains(n.Message, second.Id) ||
		!strings.Contains(n.Message, "device dev-direct may no longer be used by you") || !strings.Contains(n.Message, "device dev-other may no longer be used by you") {
		t.Fatalf("listing both deployments of alice with their defects: %+v", n)
	}
	if strings.Contains(n.Message, "of bob") || !strings.Contains(queued["bob"][0].Message, "of bob") {
		t.Fatalf("each owner learns of the own deployments: %+v", queued)
	}

	e.repo.denyGroup("g1", true)
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", false)
	e.settle(time.Now())
	e.process(later.Add(2 * time.Minute))
	queued = e.notifications()
	if len(queued["alice"]) != 1 || queued["alice"][0].Id == n.Id || !strings.Contains(queued["alice"][0].Message, "device group lamps (g1) may no longer be used by you") {
		t.Fatalf("the later change replaces the notification not sent yet: %+v", queued["alice"])
	}
}

// A notification that would list nothing, because the deployment was repaired before it was due,
// is not sent; switched off, nothing is queued at all (SNRGY-3936).
func TestNoNotificationWithoutDefectiveDeployment(t *testing.T) {
	for _, notify := range []bool{true, false} {
		t.Run(fmt.Sprint("notify ", notify), func(t *testing.T) {
			e := newDependencyEnvWith(t, func(c *configuration.Config) { c.NotifyOwnerOnLostAccess = notify })
			e.repo.deny("dev-direct", true)
			e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
			now := time.Now()
			e.settle(now)
			if r, found := e.refresh("owners", "alice"); found != notify {
				t.Fatalf("queued only when switched on: %+v", r)
			}
			e.repo.deny("dev-direct", false)
			e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
			e.settle(time.Now())
			e.process(now.Add(2 * time.Minute))
			if queued := e.notifications(); len(queued) != 0 {
				t.Fatalf("nothing to tell: %+v", queued)
			}
		})
	}
}

// stored reads the direct entry of a version as stored, with what the API leaves out
func (this *dependencyEnv) stored(deploymentId string, version int, kind string, id string) store.Dependency {
	this.t.Helper()
	var result store.Dependency
	err := this.srv.Store.Tx(this.ctx, func(tx *store.Tx) error {
		entries, err := tx.Dependencies(deploymentId, version)
		for _, e := range entries {
			if e.ParentId == "" && e.Kind == kind && e.ResourceId == id {
				result = e
				return err
			}
		}
		if err == nil {
			err = fmt.Errorf("no entry %v %v in version %v", kind, id, version)
		}
		return err
	})
	if err != nil {
		this.t.Fatal(err)
	}
	return result
}

// update makes a new version of the deployment of the environment with the device of switch,
// draining the running instances
func (this *dependencyEnv) update(device string) {
	this.t.Helper()
	d := this.deployment()
	if _, err := this.srv.Controller.PutDeployment(this.ctx, alice, "processes", this.deploy.Id, model.DeploymentInput{Xml: waitingProcess(), UpdateStrategy: model.UpdateDrain,
		Name: fmt.Sprint("v", d.Version+1), Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: device}}}); err != nil {
		this.t.Fatal(err)
	}
}

// A version listed by an engine before SNRGY-3936 has never read the right on its selected
// devices. The start reads it once, so that the first revocation is a change that ends the
// running instance after the confirming read, not a first read that only marks.
func TestAVersionListedBeforeTheRightsEndsOnARevocation(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	// as the engine of step 1 wrote it
	entry := e.stored(e.deploy.Id, 1, model.ResourceKindDevices, "dev-direct")
	entry.ObservedAt = nil
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error { return tx.UpdateDependency(entry) }); err != nil {
		t.Fatal(err)
	}
	checks := len(e.repo.rightsChecks())
	e.srv.Controller.FillDependencies(e.ctx)
	e.settle(time.Now())
	if read := e.repo.rightsChecks()[checks:]; !slices.Equal(read, []string{"devices dev-direct [x]"}) {
		t.Fatalf("the start reads the right once: %v", read)
	}
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	now := time.Now()
	e.process(now)
	e.process(now)
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("the revocation and its confirming read end the instance")
	}
}

// A deploy reads the right on its selected devices itself: an update after a right was granted
// again without a message is usable at once, not defective until the next read (SNRGY-3936). A
// device group is read at the deploy anyway.
func TestAnUpdateAfterASilentRegrantIsUsable(t *testing.T) {
	for _, kind := range []string{model.ResourceKindDevices, model.ResourceKindDeviceGroups} {
		t.Run(kind, func(t *testing.T) {
			e := newDependencyEnv(t)
			id := "dev-direct"
			if kind == model.ResourceKindDevices {
				e.repo.deny(id, true)
			} else {
				id = "g1"
				e.repo.denyGroup(id, true)
			}
			e.rightsMessage(kind, id, false)
			e.settle(time.Now())
			if entry := e.entry(kind, id); entry.Defect != model.DefectNoAccess {
				t.Fatalf("precondition: %+v", entry)
			}
			// granted again through a Keycloak group, which publishes nothing
			e.repo.deny("dev-direct", false)
			e.repo.denyGroup("g1", false)
			e.update("dev-direct")
			if d := e.deployment(); d.Version != 2 || d.DefectiveSince != nil {
				t.Fatalf("the new version is usable: %+v", d)
			}
			if _, err := e.start(); err != nil {
				t.Fatalf("it starts: %v", err)
			}
		})
	}
}

// A deploy that cannot read the right queues the read, so that a later loss is still a change
// (SNRGY-3936).
func TestADeployThatCannotReadTheRightQueuesTheRead(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.setRightsStatus(http.StatusServiceUnavailable)
	d, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-other"}}})
	if err != nil {
		t.Fatal(err)
	}
	if entry := e.stored(d.Id, 1, model.ResourceKindDevices, "dev-other"); entry.ObservedAt != nil {
		t.Fatalf("precondition: not read: %+v", entry)
	}
	e.repo.setRightsStatus(0)
	e.settle(time.Now())
	inst, err := e.api.StartInstance(e.ctx, alice, "processes", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	e.repo.deny("dev-other", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-other", false)
	now := time.Now()
	e.process(now)
	e.process(now)
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("the loss after the queued read ends the instance")
	}
}

// An update that cannot read the right keeps what the previous version read: the right as last
// read, so that a later loss ends the instances of the new version as well (SNRGY-3936).
func TestAnUpdateThatCannotReadTheRightKeepsTheLastRead(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.setRightsStatus(http.StatusServiceUnavailable)
	e.update("dev-direct")
	e.repo.setRightsStatus(0)
	if entry := e.stored(e.deploy.Id, 2, model.ResourceKindDevices, "dev-direct"); entry.ObservedAt == nil {
		t.Fatalf("the read of version 1 is taken over: %+v", entry)
	}
	inst := e.started()
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	now := time.Now()
	e.process(now)
	e.process(now)
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("the instance of the new version ends")
	}
}

// A read that lifts a deletion without reading the right does not count as a read of the right:
// the first loss after it only marks (SNRGY-3936).
func TestALiftedDeletionIsNoReadOfTheRight(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.setRightsStatus(http.StatusServiceUnavailable)
	d, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-other"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.repo.setGone("dev-other", true)
	e.deviceMessage("DELETE", "dev-other")
	e.settle(time.Now())
	e.repo.setGone("dev-other", false)
	r, _ := e.refresh(model.ResourceKindDevices, "dev-other")
	if r.DueAt == nil {
		t.Fatalf("precondition: read again after the failed right: %+v", r)
	}
	e.process(*r.DueAt)
	entry := e.stored(d.Id, 1, model.ResourceKindDevices, "dev-other")
	if entry.Defect != "" || entry.ObservedAt != nil {
		t.Fatalf("the deletion is lifted, the right still unread: %+v", entry)
	}
}

// An administrator may use every device, as the deploy checks none of an administrator: a missing
// right in permissions-v2 makes no deployment of an administrator defective (SNRGY-3936).
func TestAnAdministratorKeepsTheDevices(t *testing.T) {
	e := newDependencyEnv(t)
	admin := client.TestToken(administrator, "admin")
	d, err := e.srv.Controller.CreateDeployment(e.ctx, admin, "processes", model.DeploymentInput{Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-other"}}})
	if err != nil {
		t.Fatal(err)
	}
	e.settle(time.Now())
	e.repo.deny("dev-other", true)
	e.repo.denyGroup("g1", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-other", false)
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", false)
	e.settle(time.Now())
	current, err := e.srv.Controller.GetDeployment(e.ctx, admin, "processes", d.Id)
	if err != nil || current.DefectiveSince != nil {
		t.Fatalf("the deployment of the administrator is usable: %+v %v", current, err)
	}
	if mine := e.deployment(); mine.DefectiveSince == nil {
		t.Fatalf("that of alice is not: %+v", mine)
	}
}

// The right on a group concerns the selections of its owner. An id a module task names is not
// checked: a deployment of the same owner that names the group in a task stays usable, whatever
// order the deployments come in (SNRGY-3936).
func TestTheRightOnAGroupConcernsOnlyItsSelections(t *testing.T) {
	e := newDependencyEnv(t)
	// after the uuids of the other deployments, so that its entry comes last
	const id = "zz-smart-service"
	now := time.Now()
	err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		if err := tx.InsertDeployment(model.Deployment{Id: id, Namespace: "smart-services", Name: "release", Owner: "alice", Version: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		return tx.InsertDeploymentVersion(model.DeploymentVersion{DeploymentId: id, Version: 1, CreatedAt: now, Xml: b.Process(b.Start("start"),
			b.Service("deploy", "process_deployment", b.InText("process_deployment.process_model_id", "pm-1"), b.InText("process_deployment.lamp.selection", `{"device_group_selection":{"id":"g1"}}`)),
			b.End("end"), b.Flow("start", "deploy"), b.Flow("deploy", "end"))})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.srv.Controller.RefreshDependencies(e.ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	e.settle(time.Now())
	e.repo.denyGroup("g1", true)
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", false)
	e.settle(time.Now())
	if d := e.deployment(); d.DefectiveSince == nil {
		t.Fatalf("the selection of the group is defective: %+v", d)
	}
	if task := e.stored(id, 1, model.ResourceKindDeviceGroups, "g1"); task.Defect != "" {
		t.Fatalf("the task naming the group is not: %+v", task)
	}
}

// An update while the owner may not use a selected group keeps the members as the last read
// found them (SNRGY-3936).
func TestAnUpdateOfAGroupWithoutRightKeepsItsMembers(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.denyGroup("g1", true)
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", false)
	e.settle(time.Now())
	e.update("dev-direct")
	group := e.entry(model.ResourceKindDeviceGroups, "g1")
	if e.deployment().Version != 2 || group.Defect != model.DefectNoAccess || !slices.Equal(members(group), []string{"dev-1", "dev-2"}) {
		t.Fatalf("version 2 keeps the members: %+v", group)
	}
}

// A right on a group that cannot be read changes nothing; the read is repeated with backoff
// (SNRGY-3936).
func TestAFailedReadOfTheRightOnAGroupChangesNothing(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.denyGroup("g1", true)
	e.repo.setRightsStatus(http.StatusServiceUnavailable)
	e.rightsMessage(model.ResourceKindDeviceGroups, "g1", false)
	now := time.Now()
	e.process(now)
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != "" {
		t.Fatalf("nothing learned: %+v", group)
	}
	r, found := e.refresh(model.ResourceKindDeviceGroups, "g1")
	if !found || r.Attempts != 1 || r.DueAt == nil || !r.DueAt.After(now) {
		t.Fatalf("read again later: %+v", r)
	}
	e.repo.setRightsStatus(0)
	e.process(*r.DueAt)
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != model.DefectNoAccess {
		t.Fatalf("the repeated read finds it: %+v", group)
	}
}

// Event descriptions that could not be derived again after a change are derived by the next read
// of the group or device, also when that read finds no change any more (SNRGY-3936).
func TestFailedEventDescriptionsAreDerivedByTheNextRead(t *testing.T) {
	t.Run("group, found by the access check", func(t *testing.T) {
		e := newDependencyEnv(t)
		d := e.deployEvent(model.Selection{DeviceGroupId: "g1"})
		e.repo.deny("dev-1", true)
		e.repo.setTypeStatus(http.StatusInternalServerError)
		now := time.Now()
		e.accessCheck(now)
		e.settle(now)
		r, _ := e.refresh(model.ResourceKindDeviceGroups, "g1")
		if r.Attempts == 0 || r.DueAt == nil || !slices.Equal(e.eventDevices(d.Id), []string{"dev-1", "dev-2"}) {
			t.Fatalf("precondition: the derivation failed and is repeated: %+v %v", r, e.eventDevices(d.Id))
		}
		e.repo.setTypeStatus(0)
		e.process(*r.DueAt)
		if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-2"}) {
			t.Fatalf("the next read derives them: %v", devices)
		}
	})
	t.Run("device", func(t *testing.T) {
		e := newDependencyEnv(t)
		d := e.deployEvent(model.Selection{DeviceId: "dev-direct"})
		e.repo.deny("dev-direct", true)
		e.repo.setDeviceStatus(http.StatusInternalServerError)
		e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
		now := time.Now()
		e.process(now)
		r, _ := e.refresh(model.ResourceKindDevices, "dev-direct")
		if r.Attempts == 0 || r.DueAt == nil || !slices.Equal(e.eventDevices(d.Id), []string{"dev-direct"}) {
			t.Fatalf("precondition: the derivation failed and is repeated: %+v %v", r, e.eventDevices(d.Id))
		}
		e.repo.setDeviceStatus(0)
		e.process(*r.DueAt)
		if devices := e.eventDevices(d.Id); len(devices) != 0 {
			t.Fatalf("the next read derives them: %v", devices)
		}
	})
}

// A message on device-groups only queues: the handler reads nothing, and the queued read derives
// the event descriptions of the deployments with events on the group again (DEP-08).
func TestAGroupMessageDerivesTheEventsThroughTheQueue(t *testing.T) {
	e := newDependencyEnv(t)
	d := e.deployEvent(model.Selection{DeviceGroupId: "g1"})
	reads := e.repo.readCount()
	e.repo.set("g1", "dev-1", "dev-2", "dev-3")
	e.groupMessage("PUT", "g1")
	if e.repo.readCount() != reads {
		t.Fatalf("the handler reads nothing: %v", e.repo.reads[reads:])
	}
	e.settle(time.Now())
	if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-1", "dev-2", "dev-3"}) {
		t.Fatalf("the queued read derives the events: %v", devices)
	}
}

// endingNotifications lists the queued notifications of alice about instances a defect ended
func (this *dependencyEnv) endingNotifications() (result []store.Notification) {
	for _, n := range this.notifications()["alice"] {
		if n.Title == "Instances ended by missing dependencies" {
			result = append(result, n)
		}
	}
	return result
}

// Instances a defect ended are named in a notification of the owner also when the current
// version is usable, e.g. those that drained on an older version (DEP-17). They are events, so
// that notification has no tag: a later notification about the defective deployments, which
// replaces the previous one of its tag, queued or shown, does not hide them. A later change
// names them no second time.
func TestTheNotificationNamesInstancesEndedOnAnOlderVersion(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	e.update("dev-other")
	e.settle(time.Now())
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	now := time.Now()
	e.process(now)
	e.process(now)
	if e.state(inst.Id) != model.StateIncident || e.deployment().DefectiveSince != nil {
		t.Fatal("precondition: the instance of version 1 ended, version 2 is usable")
	}
	e.process(time.Now().Add(2 * time.Minute))
	endings := e.endingNotifications()
	if len(endings) != 1 || endings[0].Tag != "" || !strings.Contains(endings[0].Message, e.deploy.Id+"), version 1: 1 instances, device dev-direct may no longer be used by you") {
		t.Fatalf("one notification without tag names the ended instance: %+v", endings)
	}
	// a later change before the first notification was sent
	e.repo.deny("dev-other", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-other", false)
	e.settle(time.Now())
	e.process(time.Now().Add(4 * time.Minute))
	if again := e.endingNotifications(); len(again) != 1 || again[0].Id != endings[0].Id {
		t.Fatalf("the ending stays named, once: %+v", again)
	}
	var defects []store.Notification
	for _, n := range e.notifications()["alice"] {
		if n.Tag != "" {
			defects = append(defects, n)
		}
	}
	if len(defects) != 1 || !strings.Contains(defects[0].Message, "device dev-other may no longer be used by you") {
		t.Fatalf("the defective deployment is named in the notification of its tag: %+v", defects)
	}
}

// An older version that a quiet read finds defective, without ending its instances, changes
// nothing the owner is told: the list names the current versions (SNRGY-3936).
func TestAQuietDefectOfAnOlderVersionQueuesNoNotification(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	e.update("dev-other")
	e.settle(time.Now())
	e.repo.deny("dev-direct", true)
	now := time.Now()
	e.accessCheck(now)
	e.settle(now)
	if entry := e.stored(e.deploy.Id, 1, model.ResourceKindDevices, "dev-direct"); entry.Defect != model.DefectNoAccess || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("precondition: version 1 marked, its instance runs: %+v", entry)
	}
	if r, found := e.refresh("owners", "alice"); found {
		t.Fatalf("nothing to tell: %+v", r)
	}
}

// A deletion message is a defect of any reason: the owner is told (DEP-17).
func TestADeletedDeviceIsToldToTheOwner(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.setGone("dev-direct", true)
	e.deviceMessage("DELETE", "dev-direct")
	e.settle(time.Now())
	e.process(time.Now().Add(2 * time.Minute))
	queued := e.notifications()["alice"]
	if len(queued) != 1 || !strings.Contains(queued[0].Message, "device dev-direct was deleted") {
		t.Fatalf("one notification naming the deletion: %+v", queued)
	}
}

// An owner whose deployments name a group only in module tasks has no right on it read: a
// change of its devices reaches those entries also while nobody may execute the group
// (SNRGY-3936).
func TestTheRightOnAGroupIsNotReadForTasks(t *testing.T) {
	e := newDependencyEnv(t)
	const id = "task-of-bob"
	now := time.Now()
	err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		if err := tx.InsertDeployment(model.Deployment{Id: id, Namespace: "smart-services", Name: "release", Owner: "bob", Version: 1, CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		return tx.InsertDeploymentVersion(model.DeploymentVersion{DeploymentId: id, Version: 1, CreatedAt: now, Xml: b.Process(b.Start("start"),
			b.Service("deploy", "process_deployment", b.InText("process_deployment.process_model_id", "pm-1"), b.InText("process_deployment.lamp.selection", `{"device_group_selection":{"id":"g1"}}`)),
			b.End("end"), b.Flow("start", "deploy"), b.Flow("deploy", "end"))})
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = e.srv.Controller.RefreshDependencies(e.ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	e.settle(time.Now())
	e.repo.denyGroup("g1", true)
	e.repo.set("g1", "dev-1", "dev-3")
	checks := len(e.repo.rightsChecks())
	e.groupMessage("PUT", "g1")
	e.settle(time.Now())
	if read := e.repo.rightsChecks()[checks:]; len(read) != 2 {
		t.Fatalf("only the right of alice, who selects the group, is read, again by the confirming read: %v", read)
	}
	var memberIds []string
	err = e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		entries, err := tx.Dependencies(id, 1)
		for _, d := range entries {
			if d.ParentId != "" {
				memberIds = append(memberIds, d.ResourceId)
			}
		}
		return err
	})
	if err != nil || !slices.Equal(memberIds, []string{"dev-1", "dev-3"}) {
		t.Fatalf("the members of the task entry follow the group: %v %v", memberIds, err)
	}
}

// A version whose list an engine before the lists did not write still has its events derived
// through the queue after a message on its group; the handler reads nothing (DEP-08).
func TestAGroupMessageDerivesTheEventsOfAVersionWithoutList(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.set("g2", "dev-1")
	d := e.deployEvent(model.Selection{DeviceGroupId: "g2"})
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error { return tx.ReplaceDependencies(d.Id, 1, nil) }); err != nil {
		t.Fatal(err)
	}
	reads := e.repo.readCount()
	e.repo.set("g2", "dev-1", "dev-2")
	e.groupMessage("PUT", "g2")
	if e.repo.readCount() != reads {
		t.Fatalf("the handler reads nothing: %v", e.repo.reads[reads:])
	}
	e.settle(time.Now())
	if devices := e.eventDevices(d.Id); !slices.Equal(devices, []string{"dev-1", "dev-2"}) {
		t.Fatalf("the queued read derives the events: %v", devices)
	}
}

// An update whose owner still may not use the selected device reads that at the deploy: the new
// version is defective (SNRGY-3936).
func TestAnUpdateWithoutTheRightIsDefective(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	e.settle(time.Now())
	e.update("dev-direct")
	d := e.deployment()
	if d.Version != 2 || len(d.Defects) != 1 || d.Defects[0].Id != "dev-direct" || d.Defects[0].Reason != model.DefectNoAccess {
		t.Fatalf("version 2 is defective: %+v", d)
	}
	if entry := e.stored(e.deploy.Id, 2, model.ResourceKindDevices, "dev-direct"); entry.ObservedAt == nil {
		t.Fatalf("read at the deploy: %+v", entry)
	}
}

// Deleting a user removes the notification queued for the user and the endings it would name,
// as the other data of the user (SEC-14, SNRGY-3936).
func TestDeletingAUserRemovesTheQueuedNotification(t *testing.T) {
	e := newDependencyEnv(t)
	e.started()
	e.update("dev-other")
	e.settle(time.Now())
	e.repo.deny("dev-direct", true)
	e.rightsMessage(model.ResourceKindDevices, "dev-direct", false)
	now := time.Now()
	e.process(now)
	e.process(now)
	if _, found := e.refresh(store.OwnerNotifications, "alice"); !found {
		t.Fatal("precondition: the notification of alice is queued")
	}
	if err := e.srv.Controller.DeleteUserData(e.ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if r, found := e.refresh(store.OwnerNotifications, "alice"); found {
		t.Fatalf("the queued notification goes: %+v", r)
	}
	var endings []store.DefectEnding
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) (err error) { endings, err = tx.TakeDefectEndings("alice"); return err }); err != nil || len(endings) != 0 {
		t.Fatalf("the endings go: %+v %v", endings, err)
	}
}

// A message about the rights on a member that changes nothing the owner may use, e.g. a right
// another user got, derives no event descriptions again (SNRGY-3936).
func TestAnUnrelatedRightsMessageDerivesNoEvents(t *testing.T) {
	e := newDependencyEnv(t)
	for i := 0; i < 3; i++ {
		e.deployEvent(model.Selection{DeviceGroupId: "g1"})
	}
	ticket := func() (ticket int64) {
		if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) (err error) { ticket, err = tx.DescribeTicket(); return err }); err != nil {
			t.Fatal(err)
		}
		return ticket
	}
	before := ticket()
	e.rightsMessage(model.ResourceKindDevices, "dev-1", true)
	e.settle(time.Now())
	if derived := ticket() - before - 1; derived != 0 {
		t.Fatalf("%v versions derived again although nothing changed", derived)
	}
}

// A deploy reads the right the selection needs: execute on a device it commands, read on a
// device whose connection state it waits for (SNRGY-3936).
func TestADeployReadsTheRightTheSelectionNeeds(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.mux.Lock()
	e.repo.readOnly["dev-read"] = true
	e.repo.mux.Unlock()
	commanded, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-read"}}})
	if err != nil {
		t.Fatal(err)
	}
	if commanded, err = e.srv.Controller.GetDeployment(e.ctx, alice, "processes", commanded.Id); err != nil {
		t.Fatal(err)
	}
	if commanded.DefectiveSince == nil || len(commanded.Defects) != 1 || commanded.Defects[0].Reason != model.DefectNoAccess {
		t.Fatalf("a device commanded without execute right is defective: %+v", commanded)
	}
	watched, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{
		Xml:        b.Process(b.Start("start"), b.CatchDeviceEvent("reading"), b.End("end"), b.Flow("start", "reading"), b.Flow("reading", "end")),
		Selections: map[string]model.Selection{"reading": {ConnectionDeviceId: "dev-read"}}})
	if err != nil {
		t.Fatal(err)
	}
	if watched.DefectiveSince != nil {
		t.Fatalf("its connection state needs the read right only: %+v", watched)
	}
}

// Without dependency lists, as on a gateway, a message on device-groups has no queue to derive
// the event descriptions; the handler derives them itself (DEP-08).
func TestAGroupMessageWithoutListsDerivesTheEventsAtOnce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	config := configuration.Default()
	config.SqlitePath = storetest.MemoryDsn()
	config.Mode = "fog"
	repo := &groups{groups: map[string]models.DeviceGroup{}, denied: map[string]bool{}, deniedGroups: map[string]bool{}, readOnly: map[string]bool{}, gone: map[string]bool{}}
	repo.set("g1", "dev-1")
	srv, err := server.New(ctx, config, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Dependencies{Broker: mqtt.NewMemory(), DeviceRepository: repo,
		UserToken: auth.UnsignedTokens, Marshaller: noCommands{}, Producer: noProducer{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	d, err := srv.Controller.CreateDeployment(ctx, alice, "processes", model.DeploymentInput{
		Xml:        b.Process(b.Start("start"), b.CatchDeviceEvent("reading"), b.End("end"), b.Flow("start", "reading"), b.Flow("reading", "end")),
		Selections: map[string]model.Selection{"reading": {DeviceGroupId: "g1"}}})
	if err != nil {
		t.Fatal(err)
	}
	repo.set("g1", "dev-1", "dev-2")
	if err = srv.HandleDeviceGroupMessage(ctx, []byte(`{"command":"PUT","id":"g1"}`)); err != nil {
		t.Fatal(err)
	}
	descriptions, err := srv.Controller.ListEventDescriptions(ctx, alice, "processes", d.Id)
	if err != nil || len(descriptions) != 2 {
		t.Fatalf("the handler derived both devices: %+v %v", descriptions, err)
	}
}
