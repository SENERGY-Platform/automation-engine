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
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/client"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/server"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
	"github.com/SENERGY-Platform/automation-engine/pkg/tasks/devicecommand"
	devicerepository "github.com/SENERGY-Platform/device-repository/v3/lib/client"
	devicerepomodel "github.com/SENERGY-Platform/device-repository/v3/lib/model"
	"github.com/SENERGY-Platform/models/go/models"
	permmodel "github.com/SENERGY-Platform/permissions-v2/pkg/model"
)

var (
	alice = client.TestToken("alice")
	bob   = client.TestToken("bob")
)

// administrator is a user with the realm role admin
const administrator = "carol"

// engineToken is the token of the engine, which sees the stored members of every group
const engineToken = "engine-token"

// groups stands in for device-repository: device groups by id with their stored devices, of which
// a read with the token of a user returns those the user may use, 404 for a group that is not
// there; the token of the engine reads every stored device and reads devices. It stands in for
// permissions-v2 as well: a user has every right on every device and device group except those
// denied (SNRGY-3936). Any other method of the client is not expected.
type groups struct {
	devicerepository.Interface
	mux    sync.Mutex
	groups map[string]models.DeviceGroup
	// devices alice may not use
	denied map[string]bool
	// device groups alice may not use
	deniedGroups map[string]bool
	// devices alice may read, but not execute
	readOnly map[string]bool
	// the checks of rights: topic, ids and rights
	checks []string
	// a status answered instead of rights, 0 for none
	rightsStatus int
	// devices that do not exist
	gone map[string]bool
	// a status answered instead of a device, 0 for none
	deviceStatus int
	// a status answered instead of a device type, 0 for none
	typeStatus int
	// a status answered instead of the group to a token, 0 for none
	status func(id string, token string) int
	// called with what a read of a group answers, before it answers
	hook  func(id string)
	reads []string
}

func (this *groups) set(id string, devices ...string) {
	this.mux.Lock()
	defer this.mux.Unlock()
	if devices == nil {
		delete(this.groups, id)
		return
	}
	this.groups[id] = models.DeviceGroup{Id: id, Name: "lamps", DeviceIds: devices}
}

func (this *groups) deny(device string, denied bool) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.denied[device] = denied
}

func (this *groups) denyGroup(group string, denied bool) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.deniedGroups[group] = denied
}

func (this *groups) rightsChecks() []string {
	this.mux.Lock()
	defer this.mux.Unlock()
	return slices.Clone(this.checks)
}

func (this *groups) setTypeStatus(status int) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.typeStatus = status
}

func (this *groups) setDeviceStatus(status int) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.deviceStatus = status
}

func (this *groups) setGone(device string, gone bool) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.gone[device] = gone
}

func (this *groups) setRightsStatus(status int) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.rightsStatus = status
}

// CheckMultiplePermissionsContext answers as permissions-v2 for the devices and device groups
func (this *groups) CheckMultiplePermissionsContext(_ context.Context, _ string, topic string, ids []string, permissions ...permmodel.Permission) (map[string]bool, error, int) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.checks = append(this.checks, fmt.Sprintf("%v %v %c", topic, strings.Join(ids, ","), permissions))
	if this.rightsStatus != 0 {
		return nil, fmt.Errorf("status %v", this.rightsStatus), this.rightsStatus
	}
	result := map[string]bool{}
	for _, id := range ids {
		switch topic {
		case model.ResourceKindDevices:
			result[id] = !this.denied[id] && !(this.readOnly[id] && slices.Contains(permissions, permmodel.Execute))
		case model.ResourceKindDeviceGroups:
			result[id] = !this.deniedGroups[id]
		}
	}
	return result, nil, http.StatusOK
}

func (this *groups) setStatus(status func(id string, token string) int) {
	this.mux.Lock()
	defer this.mux.Unlock()
	this.status = status
}

func (this *groups) readCount() int {
	this.mux.Lock()
	defer this.mux.Unlock()
	return len(this.reads)
}

func (this *groups) ReadDeviceGroup(_ context.Context, id string, token string, _ bool) (models.DeviceGroup, error, int) {
	this.mux.Lock()
	this.reads = append(this.reads, id)
	status, hook := this.status, this.hook
	group, ok := this.groups[id]
	if ok {
		usable := []string{}
		for _, d := range group.DeviceIds {
			if !this.denied[d] || token == engineToken {
				usable = append(usable, d)
			}
		}
		group.DeviceIds = usable
	}
	this.mux.Unlock()
	if hook != nil {
		hook(id)
	}
	if status != nil {
		if code := status(id, token); code != 0 {
			return models.DeviceGroup{}, fmt.Errorf("status %v", code), code
		}
	}
	if !ok {
		return models.DeviceGroup{}, errors.New("not found"), http.StatusNotFound
	}
	return group, nil, http.StatusOK
}

func (this *groups) ReadDevice(_ context.Context, id string, token string, _ devicerepomodel.AuthAction) (models.Device, error, int) {
	this.mux.Lock()
	defer this.mux.Unlock()
	if this.deviceStatus != 0 {
		return models.Device{}, fmt.Errorf("status %v", this.deviceStatus), this.deviceStatus
	}
	if this.gone[id] {
		return models.Device{}, errors.New("not found"), http.StatusNotFound
	}
	if this.denied[id] && token != engineToken {
		return models.Device{}, errors.New("access denied"), http.StatusForbidden
	}
	return models.Device{Id: id, LocalId: "local-" + id, DeviceTypeId: "dt"}, nil, http.StatusOK
}

// ReadDeviceType knows one device type with an event service of the function of
// bpmntest.CatchDeviceEvent
func (this *groups) ReadDeviceType(_ context.Context, id string, _ string) (models.DeviceType, error, int) {
	this.mux.Lock()
	status := this.typeStatus
	this.mux.Unlock()
	if status != 0 {
		return models.DeviceType{}, fmt.Errorf("status %v", status), status
	}
	return models.DeviceType{Id: id, Services: []models.Service{{Id: "s-event", LocalId: "event", Interaction: models.EVENT,
		Outputs: []models.Content{{ContentVariable: models.ContentVariable{Name: "value", FunctionId: "f"}}}}}}, nil, http.StatusOK
}

func sortedIds(m map[string]models.DeviceGroup) []string {
	var ids []string
	for id := range m {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// noCommands registers the task type device_command, whose commands these tests never send
type noCommands struct {
	devicecommand.Marshaller
}

type noProducer struct{}

func (noProducer) Produce(context.Context, string, string, []byte) error {
	return errors.New("not expected")
}

type dependencyEnv struct {
	t      *testing.T
	ctx    context.Context
	srv    *server.Server
	repo   *groups
	api    *client.ClientImpl
	deploy model.Deployment
	// tokens of the owners fail while set
	tokensFail bool
}

// recheck is the recheck interval of the tests
const recheck = 10 * time.Minute

// waitingProcess waits for a message before it commands a device group (lamp) and a device
// (switch), so that its instances keep running
func waitingProcess() string {
	return b.Process(b.Message("n", "never"), b.Start("start"), b.CatchMessage("wait", "n"),
		b.Service("lamp", "device_command"), b.Service("switch", "device_command"), b.End("end"),
		b.Flow("start", "wait"), b.Flow("wait", "lamp"), b.Flow("lamp", "switch"), b.Flow("switch", "end"))
}

func newDependencyEnv(t *testing.T, devices ...string) *dependencyEnv {
	return newDependencyEnvWith(t, nil, devices...)
}

// newDependencyEnvWith is newDependencyEnv with a configuration that configure changes
func newDependencyEnvWith(t *testing.T, configure func(config *configuration.Config), devices ...string) *dependencyEnv {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	config := configuration.Default()
	config.SqlitePath = storetest.MemoryDsn()
	config.DependencyRefreshDelay = "0s"
	config.DependencyRecheckInterval = recheck.String()
	if configure != nil {
		configure(&config)
	}
	repo := &groups{groups: map[string]models.DeviceGroup{}, denied: map[string]bool{}, deniedGroups: map[string]bool{}, readOnly: map[string]bool{}, gone: map[string]bool{}}
	if devices == nil {
		devices = []string{"dev-1", "dev-2"}
	}
	repo.set("g1", devices...)
	this := &dependencyEnv{t: t, ctx: ctx, repo: repo}
	tokens := func(user string) (string, error) {
		if this.tokensFail {
			return "", errors.New("keycloak unreachable")
		}
		if user == administrator {
			// as the token exchange gives it, with the realm roles of the user
			return auth.UnsignedToken(user, "admin"), nil
		}
		return auth.UnsignedTokens(user)
	}
	srv, err := server.New(ctx, config, slog.New(slog.NewTextHandler(io.Discard, nil)), server.Dependencies{DeviceRepository: repo, UserToken: tokens,
		AdminToken: auth.Static(engineToken), Marshaller: noCommands{}, Producer: noProducer{}, DependencyRights: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	web := httptest.NewServer(srv.Handler)
	t.Cleanup(web.Close)
	this.srv, this.api = srv, client.New(web.URL)
	this.deploy, err = srv.Controller.CreateDeployment(ctx, alice, "processes", model.DeploymentInput{Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-direct"}}})
	if err != nil {
		t.Fatal(err)
	}
	// the deploy queued a read of the right on the selected device (SNRGY-3936)
	this.settle(time.Now())
	return this
}

// settle does the queued reads that are due at now, and those they queue, until none is left
func (this *dependencyEnv) settle(now time.Time) {
	this.t.Helper()
	for i := 0; i < 10; i++ {
		if err := this.srv.Controller.ProcessDependencyRefreshes(this.ctx, now); err != nil {
			this.t.Fatal(err)
		}
		if this.queued(now) == 0 {
			return
		}
	}
	this.t.Fatal("the queue does not settle")
}

// queued counts the reads due at now
func (this *dependencyEnv) queued(now time.Time) (n int) {
	this.t.Helper()
	err := this.srv.Store.Tx(this.ctx, func(tx *store.Tx) error {
		for _, kind := range []string{model.ResourceKindDeviceGroups, model.ResourceKindDevices} {
			for _, id := range []string{"g1", "g2", "dev-1", "dev-2", "dev-3", "dev-direct", "dev-other"} {
				r, found, err := tx.GetDependencyRefresh(kind, id)
				if err != nil {
					return err
				}
				if found && r.DueAt != nil && !r.DueAt.After(now) {
					n++
				}
			}
		}
		return nil
	})
	if err != nil {
		this.t.Fatal(err)
	}
	return n
}

func (this *dependencyEnv) refresh(kind string, id string) (store.DependencyRefresh, bool) {
	this.t.Helper()
	var r store.DependencyRefresh
	var found bool
	err := this.srv.Store.Tx(this.ctx, func(tx *store.Tx) (err error) { r, found, err = tx.GetDependencyRefresh(kind, id); return err })
	if err != nil {
		this.t.Fatal(err)
	}
	return r, found
}

func (this *dependencyEnv) tree() model.DependencyTree {
	this.t.Helper()
	tree, err := this.api.GetDeploymentDependencies(this.ctx, alice, "processes", this.deploy.Id, 0)
	if err != nil {
		this.t.Fatal(err)
	}
	return tree
}

func (this *dependencyEnv) entryOf(tree model.DependencyTree, kind string, id string) model.Dependency {
	this.t.Helper()
	for _, d := range tree.Dependencies {
		if d.Kind == kind && d.ResourceId == id {
			return d
		}
	}
	this.t.Fatalf("no entry %v %v in %+v", kind, id, tree)
	return model.Dependency{}
}

func (this *dependencyEnv) entry(kind string, id string) model.Dependency {
	this.t.Helper()
	return this.entryOf(this.tree(), kind, id)
}

func members(d model.Dependency) (result []string) {
	for _, m := range d.Members {
		result = append(result, m.ResourceId)
	}
	return result
}

func (this *dependencyEnv) groupMessage(command string, id string) {
	this.t.Helper()
	if err := this.srv.HandleDeviceGroupMessage(this.ctx, []byte(`{"command":"`+command+`","id":"`+id+`"}`)); err != nil {
		this.t.Fatal(err)
	}
}

func (this *dependencyEnv) deviceMessage(command string, id string) {
	this.t.Helper()
	if err := this.srv.HandleDeviceMessage(this.ctx, []byte(`{"command":"`+command+`","id":"`+id+`"}`)); err != nil {
		this.t.Fatal(err)
	}
}

func (this *dependencyEnv) start() (model.Instance, error) {
	return this.api.StartInstance(this.ctx, alice, "processes", model.StartInstanceInput{DeploymentId: this.deploy.Id})
}

func (this *dependencyEnv) started() model.Instance {
	this.t.Helper()
	inst, err := this.start()
	if err != nil {
		this.t.Fatal(err)
	}
	return inst
}

func (this *dependencyEnv) state(instanceId string) model.InstanceState {
	this.t.Helper()
	inst, err := this.api.GetInstance(this.ctx, alice, "processes", instanceId)
	if err != nil {
		this.t.Fatal(err)
	}
	return inst.State
}

func (this *dependencyEnv) deployment() model.Deployment {
	this.t.Helper()
	d, err := this.api.GetDeployment(this.ctx, alice, "processes", this.deploy.Id)
	if err != nil {
		this.t.Fatal(err)
	}
	return d
}

// The list of a version names the selected device group with the devices the owner may use, the
// selected device, and is read with the right to read the deployment (DEP-13, DEP-15).
func TestTheDependencyListNamesSelectionsWithTheMembersOfGroups(t *testing.T) {
	e := newDependencyEnv(t)
	tree := e.tree()
	if tree.DeploymentId != e.deploy.Id || tree.Version != 1 || len(tree.Dependencies) != 2 {
		t.Fatalf("one entry per selected resource: %+v", tree)
	}
	group := e.entryOf(tree, model.ResourceKindDeviceGroups, "g1")
	if group.Name != "lamps" || group.Source != model.DependencySelection || !slices.Equal(group.ElementIds, []string{"lamp"}) ||
		!slices.Equal(members(group), []string{"dev-1", "dev-2"}) || group.Defect != "" {
		t.Fatalf("the group with its members, read at the deploy: %+v", group)
	}
	device := e.entryOf(tree, model.ResourceKindDevices, "dev-direct")
	if !slices.Equal(device.ElementIds, []string{"switch"}) || len(device.Members) != 0 {
		t.Fatalf("the device: %+v", device)
	}
	if _, err := e.api.GetDeploymentDependencies(e.ctx, bob, "processes", e.deploy.Id, 0); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("whoever may not read the deployment does not see the list: %v", err)
	}
	if _, err := e.api.GetDeploymentDependencies(e.ctx, alice, "processes", e.deploy.Id, 2); !errors.Is(err, model.ErrNotFound) {
		t.Fatalf("a version that does not exist: %v", err)
	}
}

// A group whose stored devices change changes the members, never the state of the deployment;
// members that stay keep their entries (DEP-13).
func TestAChangedGroupChangesTheMembersOnly(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	before := e.entry(model.ResourceKindDeviceGroups, "g1").Members
	e.repo.set("g1", "dev-2", "dev-3")
	e.groupMessage("PUT", "g1")
	if e.repo.readCount() != 2 {
		t.Fatalf("the handler reads nothing, the deploy read the stored and the usable devices: %v", e.repo.reads)
	}
	e.settle(time.Now())
	group := e.entry(model.ResourceKindDeviceGroups, "g1")
	if !slices.Equal(members(group), []string{"dev-2", "dev-3"}) || group.Defect != "" {
		t.Fatalf("a replaced meter is a new member: %+v", group)
	}
	if group.Members[0].Id != before[1].Id {
		t.Fatalf("a member that stays keeps its entry: %+v %+v", before, group.Members)
	}
	e.repo.set("g1", "dev-3")
	e.groupMessage("PUT", "g1")
	e.settle(time.Now())
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); !slices.Equal(members(group), []string{"dev-3"}) || group.Defect != "" {
		t.Fatalf("a device removed from the group is no member, which is no defect: %+v", group)
	}
	if d := e.deployment(); d.DefectiveSince != nil || len(d.Defects) != 0 {
		t.Fatalf("the deployment is not defective: %+v", d)
	}
	if e.state(inst.Id) != model.StateRunning {
		t.Fatal("the instance runs on")
	}
}

// A group whose last device is removed is empty, a defect as one without usable member (decided
// 2026-12-22): starts are refused, the running instance ends on the message; filled again, it is
// usable (DEP-14).
func TestAnEmptyGroupIsADefectUntilItIsFilledAgain(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	e.repo.set("g1", []string{}...)
	e.groupMessage("PUT", "g1")
	e.settle(time.Now())
	group := e.entry(model.ResourceKindDeviceGroups, "g1")
	if group.Defect != model.DefectEmpty || group.DefectSince == nil || len(group.Members) != 0 {
		t.Fatalf("the empty group is defective: %+v", group)
	}
	if d := e.deployment(); d.DefectiveSince == nil || len(d.Defects) != 1 || d.Defects[0].Reason != model.DefectEmpty {
		t.Fatalf("and the deployment: %+v", d)
	}
	var status *model.Error
	if _, err := e.start(); !errors.As(err, &status) || status.Kind != model.KindConflict || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("a start is refused with 409: %v", err)
	}
	ended, err := e.api.GetInstance(e.ctx, alice, "processes", inst.Id)
	if err != nil || ended.State != model.StateIncident || !strings.Contains(ended.EndReason, "has no device") {
		t.Fatalf("the instance ends on the message: %+v %v", ended, err)
	}
	e.repo.set("g1", "dev-3")
	e.groupMessage("PUT", "g1")
	e.settle(time.Now())
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != "" || !slices.Equal(members(group), []string{"dev-3"}) {
		t.Fatalf("filled again, the group is usable: %+v", group)
	}
	if _, err := e.start(); err != nil {
		t.Fatalf("starts work again: %v", err)
	}
}

// A group without a device the owner may use, or deleted, makes its entry and the deployment
// defective: starts are refused with 409, the running instances of the version end with an
// incident. The repair lifts the mark, starts work again and the ended instances stay ended
// (DEP-14).
func TestAGroupWithoutUsableMemberMakesTheDeploymentDefectiveUntilItIsRepaired(t *testing.T) {
	for _, change := range []struct {
		name    string
		command string
		defect  string
	}{
		{"without usable member", "RIGHTS", model.DefectNoUsableMember},
		{"deleted", "DELETE", model.DefectDeleted},
	} {
		t.Run(change.name, func(t *testing.T) {
			e := newDependencyEnv(t)
			inst := e.started()
			if change.command == "DELETE" {
				e.repo.set("g1")
			} else {
				e.repo.deny("dev-1", true)
				e.repo.deny("dev-2", true)
			}
			e.groupMessage(change.command, "g1")
			e.settle(time.Now())
			group := e.entry(model.ResourceKindDeviceGroups, "g1")
			if group.Defect != change.defect || group.DefectSince == nil {
				t.Fatalf("the group entry is defective: %+v", group)
			}
			if change.defect == model.DefectDeleted && len(group.Members) != 0 {
				t.Fatalf("a deleted group has no members: %+v", group)
			}
			if change.defect == model.DefectNoUsableMember && (len(group.Members) != 2 || group.Members[0].Defect != model.DefectNoAccess || group.Members[1].Defect != model.DefectNoAccess) {
				t.Fatalf("the members stay, without access: %+v", group.Members)
			}
			d := e.deployment()
			if d.DefectiveSince == nil || len(d.Defects) != 1 || d.Defects[0].Id != "g1" || d.Defects[0].Reason != change.defect || !slices.Equal(d.Defects[0].ElementIds, []string{"lamp"}) {
				t.Fatalf("the deployment carries the defect: %+v", d)
			}
			page, err := e.api.ListDeployments(e.ctx, alice, "processes", model.DeploymentListOptions{})
			if err != nil || len(page.Items) != 1 || len(page.Items[0].Defects) != 1 || page.Items[0].DefectiveSince == nil {
				t.Fatalf("the list carries the defects: %+v %v", page, err)
			}
			ended, err := e.api.GetInstance(e.ctx, alice, "processes", inst.Id)
			if err != nil || ended.State != model.StateIncident || !strings.Contains(ended.EndReason, "device-groups") || !strings.Contains(ended.EndReason, "g1") {
				t.Fatalf("the running instance ends with an incident naming the group: %+v %v", ended, err)
			}
			incidents, err := e.api.ListIncidents(e.ctx, alice, "processes", model.IncidentListOptions{InstanceId: inst.Id})
			if err != nil || len(incidents.Items) != 1 || incidents.Items[0].ElementId != "lamp" {
				t.Fatalf("the incident is at the element of the group: %+v %v", incidents, err)
			}
			var status *model.Error
			if _, err = e.start(); !errors.As(err, &status) || status.Kind != model.KindConflict || !strings.Contains(err.Error(), "g1") {
				t.Fatalf("a start is refused with 409 naming the defect: %v", err)
			}

			e.repo.set("g1", "dev-4")
			e.groupMessage("PUT", "g1")
			e.settle(time.Now())
			if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != "" || group.DefectSince != nil || !slices.Equal(members(group), []string{"dev-4"}) || group.Members[0].Defect != "" {
				t.Fatalf("the repaired group is usable again: %+v", group)
			}
			if d := e.deployment(); d.DefectiveSince != nil || len(d.Defects) != 0 {
				t.Fatalf("the repair lifts the mark: %+v", d)
			}
			if _, err = e.start(); err != nil {
				t.Fatalf("a start works again: %v", err)
			}
			if e.state(inst.Id) != model.StateIncident {
				t.Fatal("the ended instance stays ended")
			}
		})
	}
}

// A deleted device that is selected directly makes its entry defective at once; one that is a
// member of a selected group, which device-repository keeps, is a defective member. An
// update that keeps the device keeps the defect; one that selects another device repairs it, and
// a read that shows the device again lifts the defect (DEP-13, DEP-14).
func TestADeletedDeviceIsADefectOnlyWhereItIsSelectedDirectly(t *testing.T) {
	e := newDependencyEnv(t)
	// device-repository keeps a deleted device in its groups, and its rights may still be there
	e.deviceMessage("DELETE", "dev-1")
	e.settle(time.Now())
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); !slices.Equal(members(group), []string{"dev-1", "dev-2"}) || group.Members[0].Defect != model.DefectDeleted || group.Defect != "" {
		t.Fatalf("the deleted member is defective, the group usable: %+v", group)
	}
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("a defective member alone is no defect of the deployment: %+v", d)
	}
	e.repo.gone["dev-direct"] = true
	e.deviceMessage("DELETE", "dev-direct")
	if device := e.entry(model.ResourceKindDevices, "dev-direct"); device.Defect != model.DefectDeleted || device.DefectSince == nil {
		t.Fatalf("the selected device is defective at once: %+v", device)
	}
	e.settle(time.Now())
	if _, err := e.start(); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("the deployment starts nothing: %v", err)
	}
	update := func(device string) {
		t.Helper()
		d := e.deployment()
		if _, err := e.srv.Controller.PutDeployment(e.ctx, alice, "processes", e.deploy.Id, model.DeploymentInput{Xml: waitingProcess(), UpdateStrategy: model.UpdateDrain, Name: fmt.Sprint("v", d.Version+1),
			Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: device}}}); err != nil {
			t.Fatal(err)
		}
	}
	update("dev-direct")
	if d := e.deployment(); d.DefectiveSince == nil || d.Version != 2 {
		t.Fatalf("an update that keeps the deleted device keeps the defect: %+v", d)
	}
	update("dev-new")
	if d := e.deployment(); d.DefectiveSince != nil || d.Version != 3 {
		t.Fatalf("the new version has no defect: %+v", d)
	}
	if _, err := e.start(); err != nil {
		t.Fatalf("it starts again: %v", err)
	}
	update("dev-direct")
	if d := e.deployment(); d.DefectiveSince == nil {
		t.Fatalf("selecting the deleted device again is a defect: %+v", d)
	}
	e.repo.gone["dev-direct"] = false
	if err := e.srv.Controller.RecheckDependencies(e.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	e.settle(time.Now())
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("a read that shows the device again lifts the defect: %+v", d)
	}
}

// Versions in use without a list, e.g. deployed before the lists, are filled once; their groups
// are read by the queue; a version with a list is left as it is and queues nothing (DEP-13).
func TestVersionsWithoutListAreFilledOnce(t *testing.T) {
	e := newDependencyEnv(t)
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error { return tx.ReplaceDependencies(e.deploy.Id, 1, nil) }); err != nil {
		t.Fatal(err)
	}
	e.srv.Controller.FillDependencies(e.ctx)
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); len(group.Members) != 0 {
		t.Fatalf("the fill reads nothing itself: %+v", group)
	}
	e.settle(time.Now())
	first := e.tree()
	if len(first.Dependencies) != 2 || !slices.Equal(members(e.entryOf(first, model.ResourceKindDeviceGroups, "g1")), []string{"dev-1", "dev-2"}) {
		t.Fatalf("the version is filled: %+v", first)
	}
	e.srv.Controller.FillDependencies(e.ctx)
	if r, found := e.refresh(model.ResourceKindDeviceGroups, "g1"); found {
		t.Fatalf("a filled version queues no read: %+v", r)
	}
	if again := e.tree(); again.Dependencies[0].Id != first.Dependencies[0].Id {
		t.Fatalf("a filled version is left as it is: %+v", again)
	}
}

// The ids module tasks of a smart service name literally are entries with source task and the
// element of the task, a device group with its members; the model of the deployment is one with
// source model (DEP-13).
func TestModuleTasksAndTheModelAreListed(t *testing.T) {
	e := newDependencyEnv(t)
	m, err := e.srv.Controller.CreateModel(e.ctx, alice, "smart-services", model.ModelInput{Name: "release", Xml: b.Process(b.Start("start"),
		b.Service("deploy", "process_deployment", b.InText("process_deployment.process_model_id", "pm-1"), b.InText("process_deployment.lamp.selection", `{"device_group_selection":{"id":"g1"}}`)),
		b.Service("run", "process_deployment_start", b.InText("process_deployment_start.process_deployment_id", "${deployed}")),
		b.End("end"), b.Flow("start", "deploy"), b.Flow("deploy", "run"), b.Flow("run", "end"))})
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "smart-services", model.DeploymentInput{ModelId: m.Id})
	if err != nil {
		t.Fatal(err)
	}
	e.settle(time.Now())
	tree, err := e.api.GetDeploymentDependencies(e.ctx, alice, "smart-services", d.Id, 0)
	if err != nil {
		t.Fatal(err)
	}
	type entry struct{ source, kind, id, elements, members string }
	var found []entry
	for _, dep := range tree.Dependencies {
		found = append(found, entry{dep.Source, dep.Kind, dep.ResourceId, strings.Join(dep.ElementIds, ","), strings.Join(members(dep), ",")})
	}
	// by kind and id; a hexadecimal model id comes before pm-1
	expected := []entry{
		{model.DependencyTask, model.ResourceKindDeviceGroups, "g1", "deploy", "dev-1,dev-2"},
		{model.DependencyModel, model.ResourceKindProcessModels, m.Id, "", ""},
		{model.DependencyTask, model.ResourceKindProcessModels, "pm-1", "deploy", ""},
	}
	if !slices.Equal(found, expected) {
		t.Fatalf("got %+v, want %+v", found, expected)
	}
	if tree.Dependencies[1].Name != "release" {
		t.Errorf("the model has its name: %+v", tree.Dependencies[1])
	}
}

// An instance that drains on an older version ends as well when the group of that version is
// deleted (DEP-14).
func TestADefectEndsTheInstancesOfOlderVersionsInUse(t *testing.T) {
	e := newDependencyEnv(t)
	old := e.started()
	e.repo.set("g2", "dev-5")
	if _, err := e.srv.Controller.PutDeployment(e.ctx, alice, "processes", e.deploy.Id, model.DeploymentInput{Xml: waitingProcess(), UpdateStrategy: model.UpdateDrain,
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g2"}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
		t.Fatal(err)
	}
	current := e.started()
	e.repo.set("g1")
	e.groupMessage("DELETE", "g1")
	e.settle(time.Now())
	if e.state(old.Id) != model.StateIncident {
		t.Fatal("the instance on version 1 ends")
	}
	if e.state(current.Id) != model.StateRunning {
		t.Fatal("the instance on the current version runs on")
	}
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("a defect of an older version does not mark the deployment: %+v", d)
	}
}

// F1 of the review, as decided 2026-12-22: the members are the devices stored in the group. One
// the owner loses the right on stays a member and is defective (no_access), which leaves the group
// usable while another member is; without any usable member the group is defective. Granted
// again, the device is found as a member and both defects are lifted (DEP-13, DEP-14).
func TestAMemberWithoutRightStaysAndIsRepairedByTheRegrant(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	memberDefects := func() map[string]string {
		result := map[string]string{}
		for _, m := range e.entry(model.ResourceKindDeviceGroups, "g1").Members {
			result[m.ResourceId] = m.Defect
		}
		return result
	}
	e.repo.deny("dev-1", true)
	e.deviceMessage("RIGHTS", "dev-1")
	e.settle(time.Now())
	group := e.entry(model.ResourceKindDeviceGroups, "g1")
	if group.Defect != "" || fmt.Sprint(memberDefects()) != fmt.Sprint(map[string]string{"dev-1": model.DefectNoAccess, "dev-2": ""}) {
		t.Fatalf("the member without right stays, defective; the group is usable: %+v", group)
	}
	if d := e.deployment(); d.DefectiveSince != nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("a defective member alone makes no defective deployment: %+v", d)
	}
	e.repo.deny("dev-2", true)
	e.deviceMessage("RIGHTS", "dev-2")
	e.settle(time.Now())
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != model.DefectNoUsableMember || len(group.Members) != 2 {
		t.Fatalf("without usable member the group is defective: %+v", group)
	}
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateIncident {
		t.Fatalf("and the deployment, the instance ends: %+v", d)
	}
	e.repo.deny("dev-1", false)
	e.repo.deny("dev-2", false)
	e.deviceMessage("RIGHTS", "dev-1")
	e.settle(time.Now())
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != "" || fmt.Sprint(memberDefects()) != fmt.Sprint(map[string]string{"dev-1": "", "dev-2": ""}) {
		t.Fatalf("the regrant lifts the defects of the members and the group: %+v", group)
	}
	if _, err := e.start(); err != nil {
		t.Fatalf("starts work again: %v", err)
	}
}

// F3 of the review: a read that a newer message overtakes is not written; the next read decides,
// so that a stale group without usable member ends no instance (DEP-13).
func TestAnOvertakenReadIsNotWritten(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	inst := e.started()
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	firstRead, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.repo.mux.Lock()
	e.repo.hook = func(string) {
		blocked := false
		once.Do(func() { blocked = true })
		if blocked {
			close(firstRead)
			<-release
		}
	}
	e.repo.mux.Unlock()
	done := make(chan error)
	go func() { done <- e.srv.Controller.ProcessDependencyRefreshes(e.ctx, time.Now()) }()
	<-firstRead
	// the read answered no usable member; meanwhile the user adds dev-2
	e.repo.set("g1", "dev-1", "dev-2")
	e.groupMessage("PUT", "g1")
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if e.state(inst.Id) != model.StateRunning {
		t.Fatal("the stale read ends no instance")
	}
	e.settle(time.Now())
	group := e.entry(model.ResourceKindDeviceGroups, "g1")
	if group.Defect != "" || !slices.Equal(members(group), []string{"dev-1", "dev-2"}) || group.Members[1].Defect != "" {
		t.Fatalf("the newest read wins: %+v", group)
	}
}

// F4 of the review: a 404 is a deletion only when a read at least the recheck interval later
// still has it; one that device-repository answers once, e.g. during its rollout, changes
// nothing (DEP-14).
func TestASingle404IsNoDeletion(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	e.repo.setStatus(func(string, string) int { return http.StatusNotFound })
	e.groupMessage("PUT", "g1")
	start := time.Now()
	e.settle(start)
	if d := e.deployment(); d.DefectiveSince != nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("one 404 changes nothing: %+v", d)
	}
	if r, _ := e.refresh(model.ResourceKindDeviceGroups, "g1"); r.MissingSince == nil || r.DueAt == nil || r.DueAt.Before(start.Add(recheck).Add(-time.Second)) {
		t.Fatalf("the group is read again after the recheck interval: %+v", r)
	}
	e.repo.setStatus(nil)
	e.settle(start.Add(recheck))
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("found again, nothing happened: %+v", d)
	}
	if r, found := e.refresh(model.ResourceKindDeviceGroups, "g1"); found {
		t.Fatalf("the suspicion is gone: %+v", r)
	}

	e.repo.set("g1")
	e.groupMessage("PUT", "g1")
	e.settle(start.Add(2 * recheck))
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("the first 404 of a group that is gone is a suspicion: %+v", d)
	}
	// a message lets the group be read again before the recheck interval is over
	e.groupMessage("PUT", "g1")
	e.settle(start.Add(3*recheck - time.Second))
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("a 404 before the recheck interval confirms nothing: %+v", d)
	}
	e.settle(start.Add(3 * recheck))
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != model.DefectDeleted {
		t.Fatalf("a second 404 after the recheck interval is a deletion: %+v", group)
	}
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("which ends the instance")
	}
}

// A read that fails changes nothing and is repeated with backoff: 403, 401, 5xx and a token of
// the owner that cannot be had (DEP-14).
func TestAFailedReadChangesNothing(t *testing.T) {
	for _, failure := range []struct {
		name   string
		status int
		token  bool
		// only the read with the token of the owner fails
		owner bool
	}{
		{"403", http.StatusForbidden, false, false},
		{"403 to the owner", http.StatusForbidden, false, true},
		{"401", http.StatusUnauthorized, false, false},
		{"503", http.StatusServiceUnavailable, false, false},
		{"503 to the owner", http.StatusServiceUnavailable, false, true},
		{"no token of the owner", 0, true, false},
	} {
		t.Run(failure.name, func(t *testing.T) {
			e := newDependencyEnv(t)
			inst := e.started()
			before := e.entry(model.ResourceKindDeviceGroups, "g1")
			e.repo.deny("dev-1", true)
			e.repo.deny("dev-2", true)
			if failure.status != 0 {
				e.repo.setStatus(func(_ string, token string) int {
					if failure.owner && token == engineToken {
						return 0
					}
					return failure.status
				})
			}
			e.tokensFail = failure.token
			e.groupMessage("RIGHTS", "g1")
			now := time.Now()
			e.settle(now)
			group := e.entry(model.ResourceKindDeviceGroups, "g1")
			if group.Defect != "" || fmt.Sprint(group.Members) != fmt.Sprint(before.Members) || e.state(inst.Id) != model.StateRunning {
				t.Fatalf("nothing changes: %+v", group)
			}
			r, _ := e.refresh(model.ResourceKindDeviceGroups, "g1")
			if r.Attempts != 1 || r.DueAt == nil || !r.DueAt.After(now) || r.MissingSince != nil {
				t.Fatalf("the read is repeated later: %+v", r)
			}
			e.repo.setStatus(nil)
			e.tokensFail = false
			e.settle(now.Add(recheck))
			if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != model.DefectNoUsableMember {
				t.Fatalf("the repeated read decides: %+v", group)
			}
		})
	}
}

// F2 of the review, decided 2026-12-22: a defect found without a fresh event, e.g. in the first
// list of a version in use, marks the deployment and refuses starts, but ends no running instance
// (endsOnFirstSight). A model the resource check saw gone before the update and sees gone again is
// such a case; the check ends no instance at all (G3).
func TestTheFirstListOfAVersionInUseEndsNoInstance(t *testing.T) {
	e := newDependencyEnv(t)
	d, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(b.Message("n", "never"), b.Start("start"), b.CatchMessage("wait", "n"),
		b.Service("deploy", "process_deployment", b.InText("process_deployment.process_model_id", "pm-gone")), b.End("end"),
		b.Flow("start", "wait"), b.Flow("wait", "deploy"), b.Flow("deploy", "end"))})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := e.srv.Controller.StartInstance(e.ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		if err := tx.ReplaceDependencies(d.Id, 1, nil); err != nil {
			return err
		}
		return tx.SetResourceCheck(store.ResourceCheck{DeploymentId: d.Id, Version: 1, CheckedAt: time.Now(),
			Changed: []model.ChangedResource{{Kind: model.ChangedProcessModel, Id: "pm-gone", Reason: "gone", At: time.Now().Add(-90 * 24 * time.Hour).Unix()}}})
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.Controller.FillDependencies(e.ctx)
	// the check that sees it gone again confirms the stored hint
	if err := e.srv.Modules.CheckResources(e.ctx); err != nil {
		t.Fatal(err)
	}
	current, err := e.srv.Controller.GetDeployment(e.ctx, alice, "smart-services", d.Id)
	if err != nil || current.DefectiveSince == nil {
		t.Fatalf("the deployment is marked: %+v %v", current, err)
	}
	if ended, _ := e.srv.Controller.GetInstance(e.ctx, alice, "smart-services", inst.Id); ended.State != model.StateRunning {
		t.Fatalf("the running instance is not ended: %+v", ended)
	}
	if _, err = e.srv.Controller.StartInstance(e.ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id}); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("a start is refused: %v", err)
	}
}

// F6 of the review: a fill while device-repository is down writes the list and queues its groups,
// which are read once device-repository answers.
func TestAFillDuringAnOutageIsCompletedByTheQueue(t *testing.T) {
	e := newDependencyEnv(t)
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error { return tx.ReplaceDependencies(e.deploy.Id, 1, nil) }); err != nil {
		t.Fatal(err)
	}
	e.repo.setStatus(func(string, string) int { return http.StatusServiceUnavailable })
	e.srv.Controller.FillDependencies(e.ctx)
	now := time.Now()
	e.settle(now)
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); len(group.Members) != 0 || group.Defect != "" {
		t.Fatalf("nothing read yet: %+v", group)
	}
	e.repo.setStatus(nil)
	e.settle(now.Add(recheck))
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); !slices.Equal(members(group), []string{"dev-1", "dev-2"}) {
		t.Fatalf("the queue reads the group: %+v", group)
	}
	inst := e.started()
	e.repo.gone["dev-1"], e.repo.gone["dev-2"] = true, true
	e.deviceMessage("DELETE", "dev-1")
	e.deviceMessage("DELETE", "dev-2")
	e.settle(now.Add(recheck))
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateIncident {
		t.Fatalf("losing its members is noticed through them: %+v", d)
	}
}

// F5 and F6 of the review: the handlers of the messages read nothing and fail not while
// device-repository is down; many messages for the same group are one read.
func TestTheHandlersOnlyQueue(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.setStatus(func(string, string) int { return http.StatusServiceUnavailable })
	reads := e.repo.readCount()
	for i := 0; i < 50; i++ {
		e.deviceMessage("RIGHTS", "dev-1")
		e.groupMessage("PUT", "g1")
	}
	e.deviceMessage("DELETE", "dev-2")
	if e.repo.readCount() != reads {
		t.Fatalf("the handlers read nothing: %v", e.repo.reads[reads:])
	}
	if n := e.queued(time.Now()); n != 3 {
		t.Fatalf("one read per resource: %v", n)
	}
	e.repo.setStatus(nil)
	e.settle(time.Now().Add(recheck))
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); !slices.Equal(members(group), []string{"dev-1", "dev-2"}) || group.Members[1].Defect != model.DefectDeleted || group.Defect != "" {
		t.Fatalf("the deleted dev-2 is a defective member: %+v", group)
	}
	// the stored and the usable devices, for the group message and once more for the devices
	if n := e.repo.readCount() - reads; n > 4 {
		t.Fatalf("a burst is a few reads, got %v", n)
	}
}

// F7 of the review: an update while device-repository is down keeps the defect of a deleted
// group, which it cannot read (DEP-14).
func TestAnUpdateDuringAnOutageKeepsTheDefect(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.set("g1")
	e.groupMessage("DELETE", "g1")
	since := e.entry(model.ResourceKindDeviceGroups, "g1").DefectSince
	e.repo.setStatus(func(string, string) int { return http.StatusServiceUnavailable })
	if _, err := e.srv.Controller.PutDeployment(e.ctx, alice, "processes", e.deploy.Id, model.DeploymentInput{Xml: waitingProcess(), Name: "renamed", UpdateStrategy: model.UpdateDrain,
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
		t.Fatal(err)
	}
	d := e.deployment()
	if d.Version != 2 || d.DefectiveSince == nil {
		t.Fatalf("the new version keeps the defect: %+v", d)
	}
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != model.DefectDeleted || !group.DefectSince.Equal(*since) {
		t.Fatalf("with its time: %+v", group)
	}
}

// A defective group, and one with a defective member, is read again every recheck interval, so
// that a repair is noticed without a message, e.g. a right granted through a Keycloak group,
// which publishes nothing (DEP-14).
func TestADefectiveGroupIsReadAgainWithoutMessage(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.deny("dev-1", true)
	e.repo.deny("dev-2", true)
	e.groupMessage("RIGHTS", "g1")
	e.settle(time.Now())
	if d := e.deployment(); d.DefectiveSince == nil {
		t.Fatal("precondition: defective")
	}
	e.repo.deny("dev-1", false)
	e.settle(time.Now())
	if d := e.deployment(); d.DefectiveSince == nil {
		t.Fatal("nothing is read without message or recheck")
	}
	now := time.Now()
	if err := e.srv.Controller.RecheckDependencies(e.ctx, now); err != nil {
		t.Fatal(err)
	}
	e.settle(now)
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("the recheck notices the repair: %+v", d)
	}
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Members[1].Defect != model.DefectNoAccess {
		t.Fatalf("dev-2 is still without access: %+v", group)
	}
	e.repo.deny("dev-2", false)
	if err := e.srv.Controller.RecheckDependencies(e.ctx, now.Add(recheck)); err != nil {
		t.Fatal(err)
	}
	e.settle(now.Add(recheck))
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Members[1].Defect != "" {
		t.Fatalf("a group with a defective member is read again as well: %+v", group)
	}
}

// The reason of a defect may change, its time stays (DEP-14).
func TestADefectKeepsItsTimeWhenItsReasonChanges(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.deny("dev-1", true)
	e.repo.deny("dev-2", true)
	e.groupMessage("RIGHTS", "g1")
	e.settle(time.Now())
	first := e.entry(model.ResourceKindDeviceGroups, "g1")
	time.Sleep(5 * time.Millisecond)
	e.repo.set("g1")
	e.groupMessage("DELETE", "g1")
	e.settle(time.Now())
	second := e.entry(model.ResourceKindDeviceGroups, "g1")
	if second.Defect != model.DefectDeleted || first.DefectSince == nil || !second.DefectSince.Equal(*first.DefectSince) {
		t.Fatalf("defective since the first defect: %+v %+v", first, second)
	}
	if d := e.deployment(); !d.DefectiveSince.Equal(*first.DefectSince) {
		t.Fatalf("so is the deployment: %+v", d)
	}
}

// The model a deployment was made of is never defective: the deployment keeps its copy (MOD-08),
// also when the resource check or a rebuild sees it gone (DEP-14).
func TestTheModelOfADeploymentIsNoDefect(t *testing.T) {
	e := newDependencyEnv(t)
	m, err := e.srv.Controller.CreateModel(e.ctx, alice, "processes", model.ModelInput{Name: "heating", Xml: b.Process(b.Start("start"), b.End("end"), b.Flow("start", "end"))})
	if err != nil {
		t.Fatal(err)
	}
	d, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{ModelId: m.Id})
	if err != nil {
		t.Fatal(err)
	}
	gone := []model.ChangedResource{{Kind: model.ChangedProcessModel, Id: m.Id, Reason: "gone", At: time.Now().Unix()}}
	if err = e.srv.Controller.ResourcesChecked(e.ctx, d.Id, 1, gone, gone); err != nil {
		t.Fatal(err)
	}
	check := func(what string) {
		t.Helper()
		current, err := e.srv.Controller.GetDeployment(e.ctx, alice, "processes", d.Id)
		if err != nil || current.DefectiveSince != nil {
			t.Fatalf("%v: %+v %v", what, current, err)
		}
	}
	check("the resource check")
	if err = e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		if err := tx.ReplaceDependencies(d.Id, 1, nil); err != nil {
			return err
		}
		return tx.SetResourceCheck(store.ResourceCheck{DeploymentId: d.Id, Version: 1, CheckedAt: time.Now(), Changed: gone})
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.Controller.FillDependencies(e.ctx)
	check("a rebuild")
}

// The cloud ends no instance of a gateway: it cannot reach it that way, the deployment shows the
// defect only (DEP-14).
func TestADefectEndsNoInstanceOfAGateway(t *testing.T) {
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
	e.repo.set("g1")
	e.groupMessage("DELETE", "g1")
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

// An update that cannot read a group keeps its members, and a defect that a check of SNRGY-3936
// set on a selected device stays with an update that keeps the device (DEP-13, DEP-14).
func TestAnUpdateKeepsWhatItCannotLearn(t *testing.T) {
	e := newDependencyEnv(t)
	if err := e.srv.Controller.SetDependencyDefect(e.ctx, model.ResourceKindDevices, "dev-direct", model.DefectDeleted); err != nil {
		t.Fatal(err)
	}
	since := e.entry(model.ResourceKindDevices, "dev-direct").DefectSince
	e.repo.setStatus(func(string, string) int { return http.StatusServiceUnavailable })
	if _, err := e.srv.Controller.PutDeployment(e.ctx, alice, "processes", e.deploy.Id, model.DeploymentInput{Xml: waitingProcess(), Name: "renamed", UpdateStrategy: model.UpdateDrain,
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
		t.Fatal(err)
	}
	tree := e.tree()
	if tree.Version != 2 {
		t.Fatalf("the new version: %+v", tree)
	}
	if group := e.entryOf(tree, model.ResourceKindDeviceGroups, "g1"); !slices.Equal(members(group), []string{"dev-1", "dev-2"}) || group.Defect != "" {
		t.Fatalf("the unread group keeps its members: %+v", group)
	}
	if device := e.entryOf(tree, model.ResourceKindDevices, "dev-direct"); device.Defect != model.DefectDeleted || since == nil || !device.DefectSince.Equal(*since) {
		t.Fatalf("the device keeps its defect: %+v", device)
	}
}

// G1 of the second review: the stored and the usable devices are read with two requests; a group
// that changes between them, e.g. its only meter replaced, is no group without usable member: the
// read learns nothing and is repeated (DEP-14).
func TestAGroupThatChangesBetweenItsReadsChangesNothing(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	inst := e.started()
	replaced := false
	e.repo.mux.Lock()
	e.repo.hook = func(string) {
		if !replaced {
			replaced = true
			// after the stored read, before the usable one
			e.repo.set("g1", "dev-2")
		}
	}
	e.repo.mux.Unlock()
	e.groupMessage("RIGHTS", "g1")
	now := time.Now()
	if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now); err != nil {
		t.Fatal(err)
	}
	group := e.entry(model.ResourceKindDeviceGroups, "g1")
	if group.Defect != "" || !slices.Equal(members(group), []string{"dev-1"}) {
		t.Fatalf("the reads disagree, nothing changes: %+v", group)
	}
	if r, _ := e.refresh(model.ResourceKindDeviceGroups, "g1"); r.Attempts != 1 || r.DueAt == nil {
		t.Fatalf("the group is read again: %+v", r)
	}
	e.settle(now.Add(recheck))
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != "" || !slices.Equal(members(group), []string{"dev-2"}) || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("the next read sees the replaced meter, the instance runs on: %+v", group)
	}
}

// G1 of the second review: a group that has become defective is marked at once, which refuses
// starts, but ends running instances only once a second read confirms it; one that is usable
// again by then ends none (DEP-14).
func TestANewGroupDefectEndsInstancesOnlyAfterASecondRead(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	inst := e.started()
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	now := time.Now()
	if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now); err != nil {
		t.Fatal(err)
	}
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("marked at the first read, the instance runs on: %+v", d)
	}
	if _, err := e.start(); !errors.Is(err, model.ErrConflict) {
		t.Fatalf("starts are refused at once: %v", err)
	}
	if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now); err != nil {
		t.Fatal(err)
	}
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("the second read confirms it and ends the instance")
	}

	e.repo.deny("dev-1", false)
	e.groupMessage("RIGHTS", "g1")
	e.settle(time.Now())
	other := e.started()
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	later := time.Now()
	if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, later); err != nil {
		t.Fatal(err)
	}
	e.repo.deny("dev-1", false)
	e.settle(later)
	if d := e.deployment(); d.DefectiveSince != nil || e.state(other.Id) != model.StateRunning {
		t.Fatalf("usable again at the second read, nothing ends: %+v", d)
	}
}

// G2 of the second review: whether a defect ends instances is decided per entry. The first
// successful read of an entry, e.g. after the fill at the update, ends none, also when a message
// about the group asked for it (decision of 2026-12-22).
func TestTheFirstReadOfAnEntryEndsNoInstance(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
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
	// since long before the update
	e.repo.deny("dev-1", true)
	e.repo.setStatus(func(string, string) int { return http.StatusServiceUnavailable })
	e.srv.Controller.FillDependencies(e.ctx)
	now := time.Now()
	e.settle(now)
	e.repo.setStatus(nil)
	// an unrelated change of the group, e.g. its new name
	e.groupMessage("PUT", "g1")
	e.settle(now.Add(recheck))
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("marked, the instance runs on: %+v", d)
	}
}

// G4 of the second review: a claim raises the generation, so that a replica whose claim ran out
// while it read writes nothing over what another replica read after it (DEP-13).
func TestAReadWhoseClaimRanOutWritesNothing(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	if _, err := e.srv.Controller.CreateDeployment(e.ctx, bob, "processes", model.DeploymentInput{Xml: waitingProcess(),
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
		t.Fatal(err)
	}
	inst := e.started()
	// the state at the slow read: no usable member
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	slow, release := make(chan struct{}), make(chan struct{})
	reads := 0
	e.repo.mux.Lock()
	e.repo.hook = func(string) {
		reads++
		// the stored read, the read of the first owner, then the second owner blocks
		if reads == 3 {
			close(slow)
			<-release
		}
	}
	e.repo.mux.Unlock()
	now := time.Now()
	done := make(chan error)
	go func() { done <- e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now) }()
	<-slow
	// the right is back meanwhile, the claim runs out, another replica reads
	e.repo.deny("dev-1", false)
	if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != "" || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("the newer read stays: %+v", group)
	}
	if d := e.deployment(); d.DefectiveSince != nil {
		t.Fatalf("not marked: %+v", d)
	}
}

// G5 of the second review: the periodic read of defective entries is queued once per interval
// for all replicas together, and a read a message asked for comes before the queued quiet ones
// (DEP-13).
func TestThePeriodicReadIsOncePerIntervalAndYieldsToMessages(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	now := time.Now()
	e.settle(now)
	reads := e.repo.readCount()
	// replica A at the interval, replica B five minutes later, A again an interval later
	for _, at := range []time.Duration{recheck, recheck + 5*time.Minute, 2 * recheck} {
		if err := e.srv.Controller.RecheckDependencies(e.ctx, now.Add(at)); err != nil {
			t.Fatal(err)
		}
		e.settle(now.Add(at))
	}
	if n := e.repo.readCount() - reads; n != 4 {
		t.Fatalf("two periodic reads of two requests each: %v", n)
	}

}

// G5 of the second review: a read a message asked for comes before the quiet ones the periodic
// read queued earlier, so that a backlog of them does not hold it up (DEP-13).
func TestAReadForAMessageComesBeforeQueuedPeriodicReads(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("x%02d", i)
		e.repo.set(id, "dev-x")
		if _, err := e.srv.Controller.CreateDeployment(e.ctx, alice, "processes", model.DeploymentInput{Xml: waitingProcess(),
			Selections: map[string]model.Selection{"lamp": {DeviceGroupId: id}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
			t.Fatal(err)
		}
	}
	e.repo.deny("dev-x", true)
	for i := 0; i < 30; i++ {
		e.groupMessage("RIGHTS", fmt.Sprintf("x%02d", i))
	}
	for i := 0; i < 10; i++ {
		if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if d, err := e.srv.Controller.ListDeployments(e.ctx, alice, "processes", model.DeploymentListOptions{}); err != nil || len(d.Items) != 31 {
		t.Fatalf("%+v %v", d, err)
	}
	// the periodic read queued a minute ago, due before the message
	if err := e.srv.Controller.RecheckDependencies(e.ctx, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	queued := 0
	if err := e.srv.Store.Tx(e.ctx, func(tx *store.Tx) error {
		for i := 0; i < 30; i++ {
			if r, found, err := tx.GetDependencyRefresh(model.ResourceKindDeviceGroups, fmt.Sprintf("x%02d", i)); err != nil {
				return err
			} else if found && r.DueAt != nil && r.Quiet {
				queued++
			}
		}
		return nil
	}); err != nil || queued != 30 {
		t.Fatalf("precondition: 30 quiet reads due: %v %v", queued, err)
	}
	if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if d := e.deployment(); d.DefectiveSince == nil {
		t.Fatal("the read the message asked for comes in the first batch, before 30 quiet ones")
	}
}

// A periodic read is quiet: a change it finds marks, but ends no instance (DEP-14).
func TestAPeriodicReadEndsNoInstance(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	now := time.Now()
	e.settle(now)
	// dev-2 too, through a Keycloak group, which publishes nothing
	e.repo.deny("dev-2", true)
	if err := e.srv.Controller.RecheckDependencies(e.ctx, now.Add(recheck)); err != nil {
		t.Fatal(err)
	}
	e.settle(now.Add(recheck))
	e.settle(now.Add(recheck))
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("marked, the instance runs on: %+v", d)
	}
}

// A read that fails again and again waits longer each time, up to the recheck interval (DEP-13).
func TestAFailingReadBacksOff(t *testing.T) {
	e := newDependencyEnv(t)
	e.tokensFail = true
	e.groupMessage("PUT", "g1")
	now := time.Now()
	var waits []time.Duration
	for i := 0; i < 8; i++ {
		if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now); err != nil {
			t.Fatal(err)
		}
		r, _ := e.refresh(model.ResourceKindDeviceGroups, "g1")
		if r.Attempts != i+1 || r.DueAt == nil {
			t.Fatalf("attempt %v: %+v", i+1, r)
		}
		waits = append(waits, r.DueAt.Sub(now).Round(time.Second))
		now = *r.DueAt
	}
	expected := []time.Duration{10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 320 * time.Second, recheck, recheck}
	if !slices.Equal(waits, expected) {
		t.Fatalf("%v", waits)
	}
}

// The state of a device that no list names any more goes with the periodic read (DEP-13).
func TestTheStateOfUnlistedResourcesGoes(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.gone["dev-direct"] = true
	e.deviceMessage("DELETE", "dev-direct")
	now := time.Now()
	e.settle(now)
	if r, found := e.refresh(model.ResourceKindDevices, "dev-direct"); !found || r.DeletedAt == nil {
		t.Fatalf("the deletion is kept: %+v", r)
	}
	if err := e.srv.Controller.DeleteDeployment(e.ctx, alice, "processes", e.deploy.Id); err != nil {
		t.Fatal(err)
	}
	if err := e.srv.Controller.RecheckDependencies(e.ctx, now); err != nil {
		t.Fatal(err)
	}
	if r, found := e.refresh(model.ResourceKindDevices, "dev-direct"); found {
		t.Fatalf("no list names the device, its state goes: %+v", r)
	}
}

// A failed read of a deleted device changes nothing and is repeated; only an answer with the
// device lifts its defect (DEP-14).
func TestAFailedReadOfADeletedDeviceIsRepeated(t *testing.T) {
	e := newDependencyEnv(t)
	e.repo.gone["dev-direct"] = true
	e.deviceMessage("DELETE", "dev-direct")
	e.repo.deviceStatus = http.StatusServiceUnavailable
	now := time.Now()
	e.settle(now)
	if r, _ := e.refresh(model.ResourceKindDevices, "dev-direct"); r.Attempts != 1 || r.DueAt == nil {
		t.Fatalf("the read is repeated: %+v", r)
	}
	if d := e.deployment(); d.DefectiveSince == nil {
		t.Fatalf("still defective: %+v", d)
	}
}

// P06 of the third review: a defect whose reason changes while it waits for confirmation still
// needs a second read with the same reason before it ends instances (DEP-14).
func TestAReasonChangeWhileUnconfirmedNeedsAnotherRead(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	inst := e.started()
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	now := time.Now()
	process := func() {
		t.Helper()
		if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now); err != nil {
			t.Fatal(err)
		}
	}
	process()
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != model.DefectNoUsableMember || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("marked, waiting: %+v", group)
	}
	e.repo.set("g1", []string{}...)
	process()
	if group := e.entry(model.ResourceKindDeviceGroups, "g1"); group.Defect != model.DefectEmpty || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("another reason waits for one more read: %+v", group)
	}
	process()
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("the read that confirms the new reason ends the instance")
	}
}

// P07 of the third review: a repair clears a pending confirmation, so that a later quiet read,
// e.g. the periodic one, that finds the group without usable member again only marks
// (decision of 2026-12-22).
func TestARepairClearsAPendingConfirmation(t *testing.T) {
	e := newDependencyEnv(t)
	inst := e.started()
	e.repo.deny("dev-1", true)
	e.repo.deny("dev-2", true)
	e.groupMessage("RIGHTS", "g1")
	now := time.Now()
	if err := e.srv.Controller.ProcessDependencyRefreshes(e.ctx, now); err != nil {
		t.Fatal(err)
	}
	// repaired before the second read; dev-2 stays without access, so the group is read again
	// periodically
	e.repo.deny("dev-1", false)
	e.settle(now)
	if d := e.deployment(); d.DefectiveSince != nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("repaired: %+v", d)
	}
	// lost again without message, e.g. through a Keycloak group
	e.repo.deny("dev-1", true)
	for _, at := range []time.Duration{recheck, 2 * recheck} {
		if err := e.srv.Controller.RecheckDependencies(e.ctx, now.Add(at)); err != nil {
			t.Fatal(err)
		}
		e.settle(now.Add(at))
	}
	if d := e.deployment(); d.DefectiveSince == nil || e.state(inst.Id) != model.StateRunning {
		t.Fatalf("the periodic reads mark, the instance runs on: %+v", d)
	}
}

// P15 of the third review: a rebuild that cannot read the group keeps when it was read and
// whether a defect waits for confirmation, so that a later change ends instances as it would
// have before the rebuild (DEP-14).
func TestARebuildKeepsWhatTheReadsLearned(t *testing.T) {
	e := newDependencyEnv(t, "dev-1")
	e.repo.setStatus(func(string, string) int { return http.StatusServiceUnavailable })
	if _, err := e.srv.Controller.PutDeployment(e.ctx, alice, "processes", e.deploy.Id, model.DeploymentInput{Xml: waitingProcess(), Name: "v2", UpdateStrategy: model.UpdateDrain,
		Selections: map[string]model.Selection{"lamp": {DeviceGroupId: "g1"}, "switch": {DeviceId: "dev-direct"}}}); err != nil {
		t.Fatal(err)
	}
	e.repo.setStatus(nil)
	inst := e.started()
	// the first read after the update sees the change
	e.repo.deny("dev-1", true)
	e.groupMessage("RIGHTS", "g1")
	e.settle(time.Now())
	if e.state(inst.Id) != model.StateIncident {
		t.Fatal("the group of version 2 was read before, through version 1: the change ends the instance")
	}
}
