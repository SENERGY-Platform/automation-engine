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

package deprecated_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/models/go/models"
)

const processes = "processes"

// twoTimersModel waits at the timers "pause" and "later"; an empty time leaves the definition
// empty, as the old designer does
func twoTimersModel(pause string, later string) string {
	definition := func(value string) string {
		if value == "" {
			return `<bpmn:timerEventDefinition/>`
		}
		return `<bpmn:timerEventDefinition><bpmn:timeDuration>` + value + `</bpmn:timeDuration></bpmn:timerEventDefinition>`
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<bpmn:definitions xmlns:bpmn="http://www.omg.org/spec/BPMN/20100524/MODEL" id="Definitions_1" targetNamespace="http://bpmn.io/schema/bpmn">
  <bpmn:process id="wait" isExecutable="true">
    <bpmn:startEvent id="start"/>
    <bpmn:intermediateCatchEvent id="pause">` + definition(pause) + `</bpmn:intermediateCatchEvent>
    <bpmn:intermediateCatchEvent id="later">` + definition(later) + `</bpmn:intermediateCatchEvent>
    <bpmn:endEvent id="end"/>
    <bpmn:sequenceFlow id="f1" sourceRef="start" targetRef="pause"/>
    <bpmn:sequenceFlow id="f2" sourceRef="pause" targetRef="later"/>
    <bpmn:sequenceFlow id="f3" sourceRef="later" targetRef="end"/>
  </bpmn:process>
</bpmn:definitions>`
}

// deployFromModel prepares the model as the deploy dialog does, fills its empty timers with
// times and deploys it with query, e.g. model_id
func (this *env) deployFromModel(prefix string, modelId string, times map[string]string, query string) (int, models.Deployment) {
	this.t.Helper()
	var prepared models.Deployment
	if status, _ := this.call(alice, http.MethodGet, prefix+"/prepared-deployments/"+modelId+"?with_options=false", nil, &prepared); status != http.StatusOK {
		this.t.Fatalf("prepare: %v", status)
	}
	for i, element := range prepared.Elements {
		if element.TimeEvent != nil && times[element.BpmnId] != "" {
			prepared.Elements[i].TimeEvent.Time = times[element.BpmnId]
		}
	}
	var deployed models.Deployment
	status, _ := this.call(alice, http.MethodPost, prefix+"/deployments"+query, prepared, &deployed)
	return status, deployed
}

// The deploy dialog names the model it deployed; the deployment keeps the reference while the
// BPMN of the dialog stays its content. Without it nothing changes (SNRGY-5180).
func TestV3DeployRecordsTheModel(t *testing.T) {
	e := newEnv(t)
	c := e.srv.Controller
	m, err := c.CreateModel(ctx, alice, processes, model.ModelInput{Name: "wait", Xml: twoTimersModel("", "")})
	if err != nil {
		t.Fatal(err)
	}
	times := map[string]string{"pause": "PT2H", "later": "PT3H"}
	status, deployed := e.deployFromModel("/deployment/v3", m.Id, times, "?source=sepl&model_id="+m.Id)
	if status != http.StatusOK {
		t.Fatalf("deploy: %v", status)
	}
	d, err := c.GetDeployment(ctx, alice, processes, deployed.Id)
	if err != nil || d.ModelId != m.Id || d.ModelVersion != 1 || d.Source != "sepl" {
		t.Fatalf("the deployment refers to the model: %+v %v", d, err)
	}
	v, err := c.GetDeploymentVersion(ctx, alice, processes, d.Id, 1)
	if err != nil || !strings.Contains(v.Xml, "PT2H") || !strings.Contains(v.Xml, "PT3H") {
		t.Fatalf("the BPMN of the dialog is the content: %+v %v", v, err)
	}
	var raw map[string]any
	if status, _ := e.call(alice, http.MethodGet, "/deployment/v3/deployments/"+d.Id+"?with_options=false", nil, &raw); status != http.StatusOK {
		t.Fatal(status)
	}
	for _, key := range []string{"model_id", "model_version", "model_latest_version"} {
		if _, ok := raw[key]; ok {
			t.Errorf("the format version 3 stays as it was, without %v: %v", key, raw)
		}
	}

	if _, err = c.UpdateModel(ctx, alice, processes, m.Id, model.ModelInput{Name: "wait", Xml: twoTimersModel("", "")}); err != nil {
		t.Fatal(err)
	}
	var updated models.Deployment
	deployed.Elements[0].TimeEvent.Time = "PT4H"
	if status, _ := e.call(alice, http.MethodPut, "/deployment/v3/deployments/"+d.Id+"?model_id="+m.Id+"&model_version=2", deployed, &updated); status != http.StatusOK {
		t.Fatalf("update: %v", status)
	}
	if d, err = c.GetDeployment(ctx, alice, processes, d.Id); err != nil || d.Version != 2 || d.ModelId != m.Id || d.ModelVersion != 2 {
		t.Fatalf("the update refers to the model version: %+v %v", d, err)
	}
	if v, err = c.GetDeploymentVersion(ctx, alice, processes, d.Id, 2); err != nil || v.UpdateStrategy != model.UpdateStop {
		t.Fatalf("the update of the format version 3 still stops running instances: %+v %v", v, err)
	}

	status, without := e.deployFromModel("/deployment/v3", m.Id, times, "?source=sepl")
	if status != http.StatusOK {
		t.Fatalf("deploy without model: %v", status)
	}
	if d, err = c.GetDeployment(ctx, alice, processes, without.Id); err != nil || d.ModelId != "" || d.ModelVersion != 0 {
		t.Fatalf("without model_id the deployment refers to no model: %+v %v", d, err)
	}
	for query, expected := range map[string]int{
		"?model_id=missing":                      http.StatusNotFound,
		"?model_id=" + m.Id + "&model_version=9": http.StatusNotFound,
		"?model_id=" + m.Id + "&model_version=x": http.StatusBadRequest,
		"?model_version=1":                       http.StatusBadRequest,
	} {
		if status, _ := e.deployFromModel("/deployment/v3", m.Id, times, query); status != expected {
			t.Errorf("%v: status %v, want %v", query, status, expected)
		}
	}
	if page, err := c.ListDeployments(ctx, alice, processes, model.DeploymentListOptions{}); err != nil || page.Total != 2 {
		t.Fatalf("a refused deploy leaves nothing: %+v %v", page, err)
	}
}

// The update to a new model version keeps the time the deploy dialog wrote into a timer the
// model leaves empty; a time of the model wins (SNRGY-5180).
func TestModelUpdateKeepsTheTimesOfTheDialog(t *testing.T) {
	e := newEnv(t)
	c := e.srv.Controller
	m, err := c.CreateModel(ctx, alice, processes, model.ModelInput{Name: "wait", Xml: twoTimersModel("", "")})
	if err != nil {
		t.Fatal(err)
	}
	status, deployed := e.deployFromModel("/deployment/v3", m.Id, map[string]string{"pause": "PT2H", "later": "PT3H"}, "?source=sepl&model_id="+m.Id)
	if status != http.StatusOK {
		t.Fatalf("deploy: %v", status)
	}
	if _, err = c.UpdateModel(ctx, alice, processes, m.Id, model.ModelInput{Name: "wait", Xml: twoTimersModel("", "PT5M")}); err != nil {
		t.Fatal(err)
	}
	d, err := c.UpdateDeploymentModel(ctx, alice, processes, deployed.Id, model.ModelUpdateInput{})
	if err != nil || d.Version != 2 || d.ModelVersion != 2 {
		t.Fatalf("update: %+v %v", d, err)
	}
	v, err := c.GetDeploymentVersion(ctx, alice, processes, d.Id, 2)
	if err != nil {
		t.Fatal(err)
	}
	process, _, err := bpmn.Parse(v.Xml)
	if err != nil {
		t.Fatal(err)
	}
	if pause := process.Element("pause").Timer; pause == nil || pause.Value != "PT2H" {
		t.Errorf("the time of the dialog is kept: %+v", pause)
	}
	if later := process.Element("later").Timer; later == nil || later.Value != "PT5M" {
		t.Errorf("the time of the model wins: %+v", later)
	}
}

// The fog views name the model as well (SNRGY-5180).
func TestFogDeployRecordsTheModel(t *testing.T) {
	e := newFogEnv(t)
	c := e.srv.Controller
	m, err := c.CreateModel(ctx, alice, processes, model.ModelInput{Name: "wait", Xml: waitingProcess()})
	if err != nil {
		t.Fatal(err)
	}
	status, deployed := e.deployFromModel("/fog-deployment", hub+"/"+m.Id, nil, "/"+hub+"?source=sepl&model_id="+m.Id)
	if status != http.StatusOK {
		t.Fatalf("deploy: %v", status)
	}
	d, err := c.GetDeployment(ctx, alice, processes, deployed.Id)
	if err != nil || d.ModelId != m.Id || d.ModelVersion != 1 || d.NetworkId != hub {
		t.Fatalf("the deployment of the gateway refers to the model: %+v %v", d, err)
	}
}
