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
	"reflect"
	"strings"
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// An event on filter_ids is marked for the deploy, which checks the pair for the order of the flow
// engine when it cannot read the pipeline; the module itself reads no pipeline (SNRGY-2174).
func TestProcessDeploymentMarksAnEventOnFilterIds(t *testing.T) {
	deployed := deployProcess(t, map[string]any{
		"process_deployment.StartEvent_1.selection": `{"generic_event_source":{"filter_type":"operatorId","filter_ids":"o1:p1"}}`,
	}, nil, nil).deployed(t)
	if !reflect.DeepEqual(deployed.FilterIdElements, []string{"StartEvent_1"}) {
		t.Errorf("%#v", deployed.FilterIdElements)
	}
	if deployed.Selections["StartEvent_1"] != (model.Selection{PipelineId: "o1", OperatorId: "p1"}) {
		t.Errorf("the pair goes to the deploy as it came: %#v", deployed.Selections)
	}
}

// pipeline_id and operator_id name their parts; only the order of filter_ids is checked.
func TestProcessDeploymentDoesNotMarkNamedPipelineAndOperator(t *testing.T) {
	deployed := deployProcess(t, map[string]any{
		"process_deployment.StartEvent_1.selection": `{"pipeline_id":"o1","operator_id":"p1"}`,
	}, nil, nil).deployed(t)
	if len(deployed.FilterIdElements) != 0 {
		t.Errorf("%#v", deployed.FilterIdElements)
	}
}

func TestSelectionOfTellsWhetherThePairCameFromFilterIds(t *testing.T) {
	for raw, expected := range map[string]bool{
		`{"generic_event_source":{"filter_type":"operatorId","filter_ids":"p1:o1"}}`: true,
		`{"pipeline_id":"p1","operator_id":"o1"}`:                                    false,
		`{"device_selection":{"device_id":"d1"}}`:                                    false,
	} {
		if _, filterIds, err := selectionOf(raw); err != nil || filterIds != expected {
			t.Errorf("%v: %v %v", raw, filterIds, err)
		}
	}
	if _, _, err := selectionOf(`{"generic_event_source":{"filter_type":"operatorId","filter_ids":"p1"}}`); err == nil || !strings.Contains(err.Error(), "<pipeline id>:<operator id>") {
		t.Errorf("%v", err)
	}
}
