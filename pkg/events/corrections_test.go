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

package events_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/events"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// correctionOutputs keep what the correction gave the process: the source, and the previous
// value, -1 where the message was no correction and -2 where it named no previous value
func correctionOutputs() string {
	return b.IO(
		b.OutScript("last", "event"),
		b.OutScript("count", "typeof count == 'undefined' ? 1 : count + 1"),
		b.OutScript("source", "typeof correction == 'undefined' ? 'none' : correction.source"),
		b.OutScript("prev", "typeof correction == 'undefined' ? -1 : (correction.previous == null ? -2 : correction.previous.value)"),
	)
}

func correctionDeviceProcess(attribute string) string {
	return b.Process(
		b.Start("start"), b.Gateway("exclusive", "loop", ""),
		`<bpmn:intermediateCatchEvent id="reading" senergy:function="`+measuring+`" senergy:aspect="air" senergy:characteristic="c" senergy:script="x &gt; 20" senergy:value_variable_name="x" senergy:qos="1"`+attribute+`>`+
			correctionOutputs()+`<bpmn:messageEventDefinition/></bpmn:intermediateCatchEvent>`,
		b.Flow("start", "loop"), b.Flow("loop", "reading"), b.Flow("reading", "loop"),
	)
}

func correctionAnalyticsProcess(attribute string) string {
	return b.Process(
		b.Start("start"), b.Gateway("exclusive", "loop", ""),
		`<bpmn:intermediateCatchEvent id="prediction" senergy:script="x.overall_confidence &gt;= 0.5" senergy:value_variable_name="x" senergy:qos="1"`+attribute+`>`+
			correctionOutputs()+`<bpmn:messageEventDefinition/></bpmn:intermediateCatchEvent>`,
		b.Flow("start", "loop"), b.Flow("loop", "prediction"), b.Flow("prediction", "loop"),
	)
}

func TestDescribeCorrectionsAttribute(t *testing.T) {
	describer := events.NewDescriber(&fakeRepo{}, time.Minute, tokens, fakeImports{})
	deployment := model.Deployment{Id: "dep", Namespace: "processes", Owner: "alice"}
	selection := map[string]model.Selection{"reading": {DeviceId: "d1", ServiceId: "urn:infai:ses:service:event"}}
	describe := func(attribute string) ([]model.EventDescription, error) {
		process, _, err := bpmn.Parse(correctionDeviceProcess(attribute))
		if err != nil {
			t.Fatal(err)
		}
		result, _, err := describer.Describe(ctx, deployment, 1, process, selection)
		return result, err
	}
	for attribute, expected := range map[string]string{"": "", ` senergy:corrections=""`: "", ` senergy:corrections="trigger"`: model.CorrectionsTrigger} {
		result, err := describe(attribute)
		if err != nil || len(result) != 1 || result[0].Corrections != expected {
			t.Errorf("%q: expected %q, got %+v %v", attribute, expected, result, err)
		}
	}
	for _, attribute := range []string{` senergy:corrections="ignore"`, ` senergy:corrections="Trigger"`, ` senergy:corrections="true"`} {
		if _, err := describe(attribute); model.AsError(err).Kind != model.KindValidation {
			t.Errorf("%q: expected a validation error, got %v", attribute, err)
		}
	}
}

// correctionCase is one process per way of handling corrections, started on its own
type correctionCase struct {
	name     string
	instance string
	triggers bool
}

// Corrections of device values trigger only descriptions with senergy:corrections=trigger; the
// process gets the local variable correction, a deletion triggers nothing, a value without
// correction is handled as before.
func TestWorkerCorrectionsOfDeviceValues(t *testing.T) {
	e := newEnv(t)
	c := e.srv.Controller
	selection := map[string]model.Selection{"reading": {DeviceId: "d1", ServiceId: "urn:infai:ses:service:event"}}
	cases := []*correctionCase{{name: "without"}, {name: "trigger", triggers: true}}
	for _, k := range cases {
		attribute := ""
		if k.triggers {
			attribute = ` senergy:corrections="trigger"`
		}
		d, err := c.CreateDeployment(ctx, alice, "processes", model.DeploymentInput{Xml: correctionDeviceProcess(attribute), Selections: selection})
		if err != nil {
			t.Fatal(err)
		}
		inst, err := c.StartInstance(ctx, alice, "processes", model.StartInstanceInput{DeploymentId: d.Id})
		if err != nil {
			t.Fatal(err)
		}
		k.instance = inst.Id
	}
	e.sync()
	send := func(offset int64, envelope map[string]any, at time.Time) {
		t.Helper()
		envelope["device_id"], envelope["service_id"] = "d1", "urn:infai:ses:service:event"
		raw, _ := json.Marshal(envelope)
		if err := e.worker.Handle(ctx, events.Message{Topic: "urn_infai_ses_service_event", Offset: offset, Value: raw, Time: at}); err != nil {
			t.Fatal(err)
		}
	}
	value := func(v float64) map[string]any { return map[string]any{"value": v} }
	variable := func(instance string, name string) any {
		vars, _ := c.GetVariables(ctx, alice, "processes", instance)
		for _, v := range vars {
			if v.Name == name {
				return v.Value
			}
		}
		return nil
	}
	expectCounts := func(step string, without any, trigger any) {
		t.Helper()
		if got := e.count(cases[0].instance); got != without {
			t.Errorf("%v: without the attribute expected %v, got %v", step, without, got)
		}
		if got := e.count(cases[1].instance); got != trigger {
			t.Errorf("%v: with the attribute expected %v, got %v", step, trigger, got)
		}
	}
	now := time.Now()
	send(1, map[string]any{"value": value(25)}, now)
	expectCounts("a value", 1.0, 1.0)
	for _, k := range cases {
		if variable(k.instance, "source") != "none" || variable(k.instance, "prev") != -1.0 {
			t.Errorf("%v: a value has no correction variable: %v %v", k.name, variable(k.instance, "source"), variable(k.instance, "prev"))
		}
	}

	send(2, map[string]any{"value": value(30), "correction": map[string]any{"previous": value(25), "source": "meter-extractor/jobs/j1"}}, now)
	expectCounts("a correction", 1.0, 2.0)
	if got := variable(cases[1].instance, "last"); got != 30.0 {
		t.Errorf("the corrected value is the event: %v", got)
	}
	if variable(cases[1].instance, "source") != "meter-extractor/jobs/j1" || variable(cases[1].instance, "prev") != 25.0 {
		t.Errorf("the correction is a local variable: %v %v", variable(cases[1].instance, "source"), variable(cases[1].instance, "prev"))
	}

	send(3, map[string]any{"value": value(31), "correction": map[string]any{}}, now)
	expectCounts("a correction without previous and source", 1.0, 3.0)
	if variable(cases[1].instance, "prev") != -2.0 || variable(cases[1].instance, "source") != "" {
		t.Errorf("previous is null, source empty: %v %v", variable(cases[1].instance, "prev"), variable(cases[1].instance, "source"))
	}

	send(4, map[string]any{"value": nil, "correction": map[string]any{"previous": value(30), "source": "s"}}, now)
	send(5, map[string]any{"correction": map[string]any{"source": "s"}}, now)
	expectCounts("a deletion", 1.0, 3.0)

	send(6, map[string]any{"value": value(10), "correction": map[string]any{"previous": value(30)}}, now)
	expectCounts("a correction that does not satisfy the condition", 1.0, 3.0)

	send(7, map[string]any{"value": value(30), "correction": map[string]any{"source": "s"}}, now.Add(-2*time.Hour))
	expectCounts("a correction older than an hour", 1.0, 3.0)

	send(8, map[string]any{"value": value(26)}, now)
	expectCounts("a value after the corrections", 2.0, 4.0)
	if variable(cases[1].instance, "source") != "none" {
		t.Errorf("a value after a correction has no correction variable: %v", variable(cases[1].instance, "source"))
	}
}

// Corrections of analytics outputs are handled alike; the correction object of the operator
// message is the local variable correction.
func TestWorkerCorrectionsOfAnalyticsOutputs(t *testing.T) {
	pipelines := pipelineServer(t)
	e := newEnvWith(t, func(config *configuration.Config) { config.AnalyticsPipelineUrl = pipelines.URL })
	c := e.srv.Controller
	selection := map[string]model.Selection{"prediction": {PipelineId: "p1", OperatorId: "o1"}}
	var instances []string
	for _, attribute := range []string{"", ` senergy:corrections="trigger"`} {
		d, err := c.CreateDeployment(ctx, alice, "processes", model.DeploymentInput{Xml: correctionAnalyticsProcess(attribute), Selections: selection})
		if err != nil {
			t.Fatal(err)
		}
		inst, err := c.StartInstance(ctx, alice, "processes", model.StartInstanceInput{DeploymentId: d.Id})
		if err != nil {
			t.Fatal(err)
		}
		instances = append(instances, inst.Id)
	}
	e.sync()
	now := time.Now()
	send := func(offset int64, analytics any, correction map[string]any) {
		t.Helper()
		envelope := map[string]any{"pipeline_id": "p1", "operator_id": "o1", "analytics": analytics, "time": now.UTC().Format(time.RFC3339)}
		if correction != nil {
			envelope["correction"] = correction
		}
		raw, _ := json.Marshal(envelope)
		if err := e.worker.Handle(ctx, events.Message{Topic: analyticsTopic, Offset: offset, Value: raw, Time: now}); err != nil {
			t.Fatal(err)
		}
	}
	expectCounts := func(step string, without any, trigger any) {
		t.Helper()
		if got := e.count(instances[0]); got != without {
			t.Errorf("%v: without the attribute expected %v, got %v", step, without, got)
		}
		if got := e.count(instances[1]); got != trigger {
			t.Errorf("%v: with the attribute expected %v, got %v", step, trigger, got)
		}
	}
	confident := func(v float64) map[string]any { return map[string]any{"overall_confidence": v} }
	send(1, confident(0.8), nil)
	expectCounts("an output", 1.0, 1.0)
	send(2, confident(0.9), map[string]any{"previous": confident(0.8), "source": "op"})
	expectCounts("a correction", 1.0, 2.0)
	vars, _ := c.GetVariables(ctx, alice, "processes", instances[1])
	for _, v := range vars {
		if v.Name == "source" && v.Value != "op" {
			t.Errorf("the correction is a local variable: %v", v.Value)
		}
	}
	send(3, nil, map[string]any{"previous": confident(0.9), "source": "op"})
	expectCounts("a deletion", 1.0, 2.0)
	send(4, confident(0.7), nil)
	expectCounts("an output after the corrections", 2.0, 3.0)
}
