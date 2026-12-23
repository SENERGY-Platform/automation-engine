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
	"slices"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	permmodel "github.com/SENERGY-Platform/permissions-v2/pkg/model"
)

// A selection needs the right on a device the deploy checks (prepare.Access): execute to command
// it or to wait for its events, read for its connection state only (SNRGY-3936).
func TestASelectionNeedsTheRightTheDeployChecks(t *testing.T) {
	selections := map[string]model.Selection{
		"command":    {DeviceId: "d"},
		"connection": {ConnectionDeviceId: "d"},
	}
	cases := map[string]struct {
		elements []string
		expected permmodel.Permission
	}{
		"commanded":                  {[]string{"command"}, permmodel.Execute},
		"connection state only":      {[]string{"connection"}, permmodel.Read},
		"both by different elements": {[]string{"connection", "command"}, permmodel.Execute},
	}
	for name, c := range cases {
		if got := neededRight(selections, c.elements, "d"); got != c.expected {
			t.Errorf("%v: %c, want %c", name, got, c.expected)
		}
	}
}

// A missing right concerns what a selection names: a rebuild gives it to the entry of the
// selection only, not to an entry of a module task for the same device (SNRGY-3936).
func TestARebuildKeepsAMissingRightToTheSelection(t *testing.T) {
	state := map[string]store.Dependency{"devices|d": {Dependency: model.Dependency{Kind: model.ResourceKindDevices, ResourceId: "d", Defect: model.DefectNoAccess}}}
	selected := &store.Dependency{Dependency: model.Dependency{Kind: model.ResourceKindDevices, ResourceId: "d", Source: model.DependencySelection}}
	if old, ok := carriedState(state, selected); !ok || old.Defect != model.DefectNoAccess {
		t.Errorf("the selection keeps it: %+v", old)
	}
	task := &store.Dependency{Dependency: model.Dependency{Kind: model.ResourceKindDevices, ResourceId: "d", Source: model.DependencyTask}}
	if old, ok := carriedState(state, task); !ok || old.Defect != "" {
		t.Errorf("a task does not take it over: %+v", old)
	}
	state["devices|d"] = store.Dependency{Dependency: model.Dependency{Kind: model.ResourceKindDevices, ResourceId: "d", Defect: model.DefectDeleted}}
	if old, _ := carriedState(state, task); old.Defect != model.DefectDeleted {
		t.Errorf("a deletion concerns every entry: %+v", old)
	}
}

// The right a deploy read concerns the entry of the selection: an entry of a module task for the
// same device keeps what it had (SNRGY-3936).
func TestADeployReadOfARightConcernsOnlyTheSelection(t *testing.T) {
	process, _, err := bpmn.Parse(b.Process(b.Start("start"),
		b.Service("deploy", "process_deployment", b.InText("process_deployment.lamp.selection", `{"device_selection":{"device_id":"d"}}`)),
		b.End("end"), b.Flow("start", "deploy"), b.Flow("deploy", "end")))
	if err != nil {
		t.Fatal(err)
	}
	v := model.DeploymentVersion{Version: 1, Selections: map[string]model.Selection{"switch": {DeviceId: "d"}}}
	entries, _ := buildDependencies(nil, model.Deployment{}, v, process, learned{devices: map[string]bool{"d": false}}, nil, time.Now())
	bySource := map[string]store.Dependency{}
	for _, e := range entries {
		bySource[e.Source] = e
	}
	if selected := bySource[model.DependencySelection]; selected.Defect != model.DefectNoAccess || selected.ObservedAt == nil {
		t.Errorf("the selection is read: %+v", selected)
	}
	if task, ok := bySource[model.DependencyTask]; !ok || task.Defect != "" || task.ObservedAt != nil {
		t.Errorf("the task is not: %+v", task)
	}
}

// Several reads are queued in one order of kind and id, by bytes, so that two transactions lock
// their rows in the same order (SNRGY-3936).
func TestReadsAreQueuedInOneLockOrder(t *testing.T) {
	got := lockOrder([]model.SelectedResource{{Kind: model.ResourceKindDevices, Id: "a"}, {Kind: model.ResourceKindDeviceGroups, Id: "b"}, {Kind: model.ResourceKindDeviceGroups, Id: "B"}})
	want := []model.SelectedResource{{Kind: model.ResourceKindDeviceGroups, Id: "B"}, {Kind: model.ResourceKindDeviceGroups, Id: "b"}, {Kind: model.ResourceKindDevices, Id: "a"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
