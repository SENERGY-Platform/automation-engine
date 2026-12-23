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

package modules_test

import (
	"reflect"
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/modules"
)

func usesOf(t *testing.T, task string) []modules.ResourceUse {
	t.Helper()
	process, _, err := bpmn.Parse(b.Process(b.Start("start"), task, b.End("end"), b.Flow("start", "task"), b.Flow("task", "end")))
	if err != nil {
		t.Fatal(err)
	}
	return modules.ResourceUses(process)
}

// An id that stands literally in a module task is a dependency of the version with the element
// of the task; it is known before the task runs (DEP-13).
func TestResourceUsesNameTheLiteralIdsOfModuleTasks(t *testing.T) {
	for name, test := range map[string]struct {
		task     string
		expected []modules.ResourceUse
	}{
		"process model of process_deployment": {
			b.Service("task", "process_deployment", b.InText("process_deployment.process_model_id", "m1")),
			[]modules.ResourceUse{{Kind: model.ResourceKindProcessModels, Id: "m1", ElementId: "task"}},
		},
		"device of a selection of process_deployment": {
			b.Service("task", "process_deployment", b.InText("process_deployment.lamp.selection", `{"device_selection":{"device_id":"d1","service_id":"s1"}}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindDevices, Id: "d1", ElementId: "task"}},
		},
		"device group of a selection of process_deployment": {
			b.Service("task", "process_deployment", b.InText("process_deployment.lamp.selection", `{"device_group_selection":{"id":"g1"}}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindDeviceGroups, Id: "g1", ElementId: "task"}},
		},
		"import of a selection of process_deployment": {
			b.Service("task", "process_deployment", b.InText("process_deployment.reading.selection", `{"import_selection":{"id":"i1"}}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindImports, Id: "i1", ElementId: "task"}},
		},
		"pipeline of an operator of process_deployment": {
			b.Service("task", "process_deployment", b.InText("process_deployment.reading.selection", `{"pipeline_id":"p1","operator_id":"o1"}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindPipelines, Id: "p1", ElementId: "task"}},
		},
		"pipeline of filter_ids of process_deployment": {
			b.Service("task", "process_deployment", b.InText("process_deployment.reading.selection", `{"generic_event_source":{"filter_type":"operatorId","filter_ids":"p1:o1"}}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindPipelines, Id: "p1", ElementId: "task"}},
		},
		"connection device of process_deployment": {
			b.Service("task", "process_deployment", b.InText("process_deployment.online.selection", `{"connection_device_id":"d1"}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindDevices, Id: "d1", ElementId: "task"}},
		},
		"deployment of process_deployment_start": {
			b.Service("task", "process_deployment_start", b.InText("process_deployment_start.process_deployment_id", "dep-1")),
			[]modules.ResourceUse{{Kind: model.ResourceKindDeployments, Id: "dep-1", ElementId: "task"}},
		},
		"flow of analytics": {
			b.Service("task", "analytics", b.InText("analytics.flow_id", "flow-1")),
			[]modules.ResourceUse{{Kind: model.ResourceKindFlows, Id: "flow-1", ElementId: "task"}},
		},
		"device of a selection of analytics": {
			b.Service("task", "analytics", b.InText("analytics.selection.node1.value", `{"device_selection":{"device_id":"d1","service_id":"s1","path":"value"}}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindDevices, Id: "d1", ElementId: "task"}},
		},
		"operator of a selection of analytics": {
			b.Service("task", "analytics", b.InText("analytics.selection.node1.value", `{"generic_event_source":{"filter_type":"operatorId","filter_ids":"p1:o1"}}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindPipelines, Id: "p1", ElementId: "task"}},
		},
		"import type of import, also in a template": {
			b.Service("task", "import", b.InText("import.request", `{"name":"{{.room}}","import_type_id":"urn:type"}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindImportTypes, Id: "urn:type", ElementId: "task"}},
		},
		"device group of a watcher": {
			b.Service("task", "watcher", b.InText("watcher.watch_device_group", `{"device_group_selection":{"id":"g1"}}`)),
			[]modules.ResourceUse{{Kind: model.ResourceKindDeviceGroups, Id: "g1", ElementId: "task"}},
		},
		"devices of a device group to create are no dependency": {
			b.Service("task", "device_repository", b.InText("device_repository.create_device_group", `["urn:infai:ses:device:1",{"device_selection":{"device_id":"urn:infai:ses:device:2"}}]`)),
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			if uses := usesOf(t, test.task); !reflect.DeepEqual(uses, test.expected) {
				t.Fatalf("%+v", uses)
			}
		})
	}
}

// A value from an expression, a variable or a start parameter is known only when the task runs
// and is not listed (DEP-13).
func TestResourceUsesLeaveOutValuesKnownOnlyAtRunTime(t *testing.T) {
	for name, task := range map[string]string{
		"expression":              b.Service("task", "process_deployment", b.InText("process_deployment.process_model_id", "${model}")),
		"template":                b.Service("task", "analytics", b.InText("analytics.flow_id", "{{.flow}}")),
		"script":                  b.Service("task", "process_deployment_start", b.InScript("process_deployment_start.process_deployment_id", `"dep-1"`)),
		"start parameter":         b.Service("task", "process_deployment", b.InText("process_deployment.lamp.selection", "${lamp}")),
		"templated option":        b.Service("task", "analytics", b.InText("analytics.selection.node1.value", `{"device_selection":{"device_id":"{{.device}}"}}`)),
		"import type in template": b.Service("task", "import", b.InText("import.request", `{"import_type_id":"{{.type}}"}`)),
		"watcher with criteria first": b.Service("task", "watcher", b.InText("watcher.watch_devices_by_criteria", "${criteria}"),
			b.InText("watcher.watch_device_group", "g1")),
		"input of another task type": b.Service("task", "info", b.InText("process_deployment.process_model_id", "m1")),
	} {
		t.Run(name, func(t *testing.T) {
			if uses := usesOf(t, task); len(uses) != 0 {
				t.Fatalf("%+v", uses)
			}
		})
	}
}
