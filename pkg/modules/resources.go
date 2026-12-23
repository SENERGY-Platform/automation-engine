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

package modules

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

var importTypeIdPattern = regexp.MustCompile(`"import_type_id"\s*:\s*("(?:[^"\\]|\\.)*")`)

// UsedResources reads the process models, flows and import types the module tasks of a process
// name as literal text, as smart-service-repository indexes its releases: an id in an
// expression or a script is not known before the task runs (SMS-15).
func UsedResources(process *bpmn.Process) model.UsedResources {
	result := model.UsedResources{ProcessModels: []string{}, Flows: []string{}, ImportTypes: []string{}}
	for _, use := range ResourceUses(process) {
		switch use.Kind {
		case model.ResourceKindProcessModels:
			result.ProcessModels = append(result.ProcessModels, use.Id)
		case model.ResourceKindFlows:
			result.Flows = append(result.Flows, use.Id)
		case model.ResourceKindImportTypes:
			result.ImportTypes = append(result.ImportTypes, use.Id)
		}
	}
	for _, list := range []*[]string{&result.ProcessModels, &result.Flows, &result.ImportTypes} {
		slices.Sort(*list)
		*list = slices.Compact(*list)
	}
	return result
}

// ResourceUse is a resource a module task names literally, with the element of the task.
type ResourceUse struct {
	Kind      string
	Id        string
	ElementId string
}

// ResourceUses reads every resource the module tasks of a process name as literal text, in the
// order of the elements (SNRGY-5235): those of UsedResources, the deployment a
// process_deployment_start task starts, and the devices, device groups, imports and pipelines of
// iot options in the selections of process_deployment and analytics, and the device group of a
// watcher. A value from an expression, a variable or a start parameter is not known before the
// task runs and is left out. The devices of create_device_group are left out as well: the task
// creates its group at run time from what the instance decides, a literal list there is no
// dependency of the deployment (decided 2026-12-22).
func ResourceUses(process *bpmn.Process) (result []ResourceUse) {
	for _, e := range process.Ordered() {
		add := func(kind string, id string) {
			use := ResourceUse{Kind: kind, Id: id, ElementId: e.Id}
			if id != "" && !slices.Contains(result, use) {
				result = append(result, use)
			}
		}
		option := func(raw string) {
			if selection, _, err := selectionOf(raw); err == nil {
				for _, r := range selection.Resources() {
					add(r.Kind, r.Id)
				}
			}
		}
		// the inputs of the task as the module reads them; one that is not literal is present
		// without a value, so that it still takes precedence where an input does
		literals := map[string]any{}
		for _, input := range e.Inputs {
			value := strings.TrimSpace(input.Value.Text)
			if input.Value.Kind == bpmn.ValueText && literal(value) {
				literals[input.Name] = value
			} else {
				literals[input.Name] = ""
			}
		}
		for _, input := range e.Inputs {
			if input.Value.Kind != bpmn.ValueText {
				continue
			}
			text := strings.TrimSpace(input.Value.Text)
			// an import request may be a template; its import type counts if that is literal
			if e.TaskType == TypeImport && input.Name == TypeImport+".request" {
				for _, id := range importTypeIds(text) {
					add(model.ResourceKindImportTypes, id)
				}
				continue
			}
			value, _ := literals[input.Name].(string)
			if value == "" {
				continue
			}
			switch {
			case e.TaskType == TypeProcessDeployment && input.Name == TypeProcessDeployment+".process_model_id":
				add(model.ResourceKindProcessModels, value)
			case e.TaskType == TypeProcessDeployment && strings.HasPrefix(input.Name, deployPrefix) && strings.HasSuffix(input.Name, ".selection"):
				option(value)
			case e.TaskType == TypeProcessDeploymentStart && input.Name == startPrefix+"process_deployment_id":
				add(model.ResourceKindDeployments, value)
			case e.TaskType == TypeAnalytics && input.Name == TypeAnalytics+".flow_id":
				add(model.ResourceKindFlows, value)
			case e.TaskType == TypeAnalytics && strings.HasPrefix(input.Name, analyticsPrefix+"selection."):
				option(value)
			case e.TaskType == TypeWatcher && input.Name == watchPrefix+"watch_device_group":
				if id, err := (&watcher{}).deviceGroup(Task{Inputs: literals}); err == nil {
					add(model.ResourceKindDeviceGroups, id)
				}
			}
		}
	}
	return result
}

func literal(value string) bool {
	return value != "" && !strings.Contains(value, "${") && !strings.Contains(value, "{{")
}

// importTypeIds reads import_type_id of an import request, which may be JSON or a template
// that only parses after rendering
func importTypeIds(request string) (result []string) {
	var parsed map[string]any
	if json.Unmarshal([]byte(request), &parsed) == nil {
		if id, ok := parsed["import_type_id"].(string); ok && literal(strings.TrimSpace(id)) {
			result = append(result, strings.TrimSpace(id))
		}
		return result
	}
	for _, match := range importTypeIdPattern.FindAllStringSubmatch(request, -1) {
		var id string
		if json.Unmarshal([]byte(match[1]), &id) == nil && literal(strings.TrimSpace(id)) {
			result = append(result, strings.TrimSpace(id))
		}
	}
	return result
}
