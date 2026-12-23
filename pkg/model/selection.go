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

package model

import "slices"

// Selection assigns devices to a task or device event of a deployment (DEP-05). It is stored
// typed per element in the deployment version instead of as JSON in a process variable.
type Selection struct {
	DeviceId      string `json:"device_id,omitempty"`
	ServiceId     string `json:"service_id,omitempty"`
	DeviceGroupId string `json:"device_group_id,omitempty"`
	ImportId      string `json:"import_id,omitempty"`
	// the output of an operator of an analytics pipeline of the deployment owner, only for
	// events; both are set or neither (SNRGY-5113)
	PipelineId string `json:"pipeline_id,omitempty"`
	OperatorId string `json:"operator_id,omitempty"`
	// the connection state of a device (platform id) as event source, or the device whose state a
	// task device_connection reads; the only member besides none (SNRGY-5151)
	ConnectionDeviceId string `json:"connection_device_id,omitempty"`
	// the value of the function in the service and the values of its configurables
	Path *SelectedPath `json:"path,omitempty"`
	// read the last event value instead of sending a command, for services with event and request (TASK-08)
	PreferEvent *bool `json:"prefer_event,omitempty"`
}

type SelectedPath struct {
	Path             string         `json:"path"`
	CharacteristicId string         `json:"characteristic_id,omitempty"`
	Configurables    []Configurable `json:"configurables,omitempty"`
}

// Configurable is a further value a command sets, e.g. a duration besides a brightness.
type Configurable struct {
	Path             string   `json:"path"`
	CharacteristicId string   `json:"characteristic_id"`
	FunctionId       string   `json:"function_id,omitempty"`
	AspectNodeIds    []string `json:"aspect_node_ids,omitempty"`
	Value            any      `json:"value,omitempty"`
	Type             string   `json:"type,omitempty"`
}

func (this Selection) Empty() bool {
	return this.DeviceId == "" && this.DeviceGroupId == "" && this.ImportId == "" && this.PipelineId == "" && this.OperatorId == "" && this.ConnectionDeviceId == ""
}

// SelectedResource names a resource a selection depends on by its kind, one of the ResourceKind
// constants of resources.go, and its id.
type SelectedResource struct {
	Kind string
	Id   string
}

// Resources are the resources the selection names: devices, a device group, an import or the
// pipeline of an analytics operator (SNRGY-5235). The connection device is a device as well.
func (this Selection) Resources() []SelectedResource {
	var result []SelectedResource
	add := func(kind string, id string) {
		if id != "" && !slices.Contains(result, SelectedResource{Kind: kind, Id: id}) {
			result = append(result, SelectedResource{Kind: kind, Id: id})
		}
	}
	add(ResourceKindDevices, this.DeviceId)
	add(ResourceKindDeviceGroups, this.DeviceGroupId)
	add(ResourceKindImports, this.ImportId)
	add(ResourceKindPipelines, this.PipelineId)
	add(ResourceKindDevices, this.ConnectionDeviceId)
	return result
}
