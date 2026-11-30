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

package client_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/client"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	permmodel "github.com/SENERGY-Platform/permissions-v2/pkg/model"
)

// deviceEvent waits for a value of a device, which needs a selection (DEP-05)
func deviceEvent(id string) string {
	return `<bpmn:intermediateCatchEvent id="` + id + `" senergy:function="urn:infai:ses:measuring-function:t" senergy:aspect="a" senergy:characteristic="c" senergy:script="x &gt; 20" senergy:value_variable_name="x"><bpmn:messageEventDefinition/></bpmn:intermediateCatchEvent>`
}

// configuredModel has a start form, a task with inputs and device events; with gone the element
// "gone" and the input "old" of "configure" are part of it
func configuredModel(gone bool) string {
	parts := []string{b.StartWithForm("start", "level=5")}
	if gone {
		parts = append(parts, b.Task("configure", b.InText("target", "1"), b.InText("old", "x")), deviceEvent("reading"), deviceEvent("gone"),
			b.Flow("start", "configure"), b.Flow("configure", "reading"), b.Flow("reading", "gone"), b.Flow("gone", "end"))
	} else {
		parts = append(parts, b.Task("configure", b.InText("target", "1")), deviceEvent("reading"),
			b.Flow("start", "configure"), b.Flow("configure", "reading"), b.Flow("reading", "end"))
	}
	return b.Process(append(parts, b.End("end"))...)
}

// An update to the newest model version keeps what the deployment set; the selections and
// parameters of elements and inputs the model no longer has are dropped (SNRGY-5180).
func TestModelUpdateKeepsTheSettingsOfTheDeployment(t *testing.T) {
	eachEnv(t, func(t *testing.T, e env) {
		_, err, _ := e.permissions.SetPermission(client.TestToken("x", "admin"), "devices", "d1", permmodel.ResourcePermissions{
			UserPermissions: map[string]permmodel.PermissionsMap{"alice": {Read: true, Execute: true, Administrate: true}},
		})
		if err != nil {
			t.Fatal(err)
		}
		m, err := e.CreateModel(ctx, alice, ns, model.ModelInput{Name: "configured", Xml: configuredModel(true)})
		if err != nil {
			t.Fatal(err)
		}
		handling := model.IncidentHandling{Restart: true, Notify: false}
		d, err := e.CreateDeployment(ctx, alice, ns, model.DeploymentInput{
			Name: "mine", Description: "described", ModelId: m.Id, Source: "generated", RetentionDays: 3, IncidentHandling: &handling,
			// the content of the model in another form, as the deploy dialog of the web-ui sends it
			Xml: configuredModel(true), Svg: "<svg>dialog</svg>",
			Selections: map[string]model.Selection{"reading": {DeviceId: "d1", ServiceId: "s1"}, "gone": {DeviceId: "d1"}},
			Parameters: map[string]model.ElementParameters{
				"configure": {Inputs: map[string]string{"target": "7", "old": "y"}},
				"start":     {Defaults: map[string]string{"level": "9"}},
				"gone":      {Variables: map[string]string{"limit": "3"}},
			},
		})
		if err != nil || d.ModelVersion != 1 {
			t.Fatalf("deploy: %+v %v", d, err)
		}
		if same, err := e.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{}); err != nil || same.Version != 1 {
			t.Fatalf("a deployment on the newest model version stays as it is, also with content of its own: %+v %v", same, err)
		}
		if _, err = e.UpdateModel(ctx, alice, ns, m.Id, model.ModelInput{Name: "configured", Xml: configuredModel(false)}); err != nil {
			t.Fatal(err)
		}
		if d, err = e.GetDeployment(ctx, alice, ns, d.Id); err != nil || d.ModelVersion != 1 || d.ModelLatestVersion != 2 {
			t.Fatalf("the deployment names the newest version of its model: %+v %v", d, err)
		}
		if _, err = e.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{UpdateStrategy: "later"}); !errors.Is(err, model.ErrBadRequest) {
			t.Fatalf("an unknown update strategy is refused: %v", err)
		}
		updated, err := e.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{})
		if err != nil || updated.Version != 2 || updated.ModelId != m.Id || updated.ModelVersion != 2 {
			t.Fatalf("a new version of the newest model version: %+v %v", updated, err)
		}
		if updated.Name != "mine" || updated.Description != "described" || updated.Source != "generated" || updated.RetentionDays != 3 {
			t.Fatalf("the metadata of the deployment stays: %+v", updated)
		}
		v, err := e.GetDeploymentVersion(ctx, alice, ns, d.Id, 2)
		if err != nil {
			t.Fatal(err)
		}
		if v.ModelVersion != 2 || v.UpdateStrategy != model.UpdateRestart || v.IncidentHandling != handling {
			t.Fatalf("model version, default strategy restart and the incident handling of the deployment: %+v", v)
		}
		if expected := map[string]model.Selection{"reading": {DeviceId: "d1", ServiceId: "s1"}}; !reflect.DeepEqual(v.Selections, expected) {
			t.Fatalf("the selection of the removed element is dropped: %+v", v.Selections)
		}
		expected := map[string]model.ElementParameters{"configure": {Inputs: map[string]string{"target": "7"}}, "start": {Defaults: map[string]string{"level": "9"}}}
		if !reflect.DeepEqual(v.Parameters, expected) {
			t.Fatalf("the parameters of the removed element and input are dropped: %+v", v.Parameters)
		}
		if again, err := e.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{UpdateStrategy: model.UpdateDrain}); err != nil || again.Version != 2 {
			t.Fatalf("repeating the update changes nothing: %+v %v", again, err)
		}
		if _, err = e.UpdateDeploymentModel(ctx, bob, ns, d.Id, model.ModelUpdateInput{}); !errors.Is(err, model.ErrNotFound) {
			t.Fatalf("a deployment bob may not read is not found: %v", err)
		}
	})
}

// The update strategy is chosen per update, restart by default (SNRGY-5180, DEP-04).
func TestModelUpdateAppliesTheStrategy(t *testing.T) {
	each(t, func(t *testing.T, c client.Client) {
		m, err := c.CreateModel(ctx, alice, ns, model.ModelInput{Xml: waitingModel()})
		if err != nil {
			t.Fatal(err)
		}
		d, err := c.CreateDeployment(ctx, alice, ns, model.DeploymentInput{ModelId: m.Id})
		if err != nil {
			t.Fatal(err)
		}
		inst, err := c.StartInstance(ctx, alice, ns, model.StartInstanceInput{DeploymentId: d.Id})
		if err != nil {
			t.Fatal(err)
		}
		save := func(increment string) {
			t.Helper()
			changed := b.Process(b.Message("m", "go"), b.StartWithForm("start", "level=5"), b.Script("init", "seen", "Number(level) + "+increment),
				b.CatchMessage("wait", "m"), b.End("end"), b.Flow("start", "init"), b.Flow("init", "wait"), b.Flow("wait", "end"))
			if _, err := c.UpdateModel(ctx, alice, ns, m.Id, model.ModelInput{Xml: changed}); err != nil {
				t.Fatal(err)
			}
		}
		save("2")
		if d, err = c.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{}); err != nil || d.Version != 2 {
			t.Fatalf("update: %+v %v", d, err)
		}
		if inst, err = c.GetInstance(ctx, alice, ns, inst.Id); err != nil || inst.State != model.StateRunning || inst.Run != 2 || inst.DeploymentVersion != 2 {
			t.Fatalf("restart starts a new run of the same instance on the new version: %+v %v", inst, err)
		}
		save("3")
		if d, err = c.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{UpdateStrategy: model.UpdateDrain}); err != nil || d.Version != 3 {
			t.Fatalf("update: %+v %v", d, err)
		}
		if inst, err = c.GetInstance(ctx, alice, ns, inst.Id); err != nil || inst.State != model.StateRunning || inst.Run != 2 || inst.DeploymentVersion != 2 {
			t.Fatalf("drain keeps the instance on its version: %+v %v", inst, err)
		}
		save("4")
		if d, err = c.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{UpdateStrategy: model.UpdateStop}); err != nil || d.Version != 4 || d.ModelVersion != 4 {
			t.Fatalf("update: %+v %v", d, err)
		}
		if inst, err = c.GetInstance(ctx, alice, ns, inst.Id); err != nil || inst.State != model.StateTerminated {
			t.Fatalf("stop ends the instance: %+v %v", inst, err)
		}
	})
}

// A new model version that does not validate with the settings of the deployment is refused
// naming the element, and the deployment stays as it is; a deployment without model or whose
// model was deleted has nothing to update to (SNRGY-5180).
func TestModelUpdateIsRefusedWhenTheModelCannotBeFollowed(t *testing.T) {
	each(t, func(t *testing.T, c client.Client) {
		m, err := c.CreateModel(ctx, alice, ns, model.ModelInput{Xml: waitingModel()})
		if err != nil {
			t.Fatal(err)
		}
		d, err := c.CreateDeployment(ctx, alice, ns, model.DeploymentInput{ModelId: m.Id})
		if err != nil {
			t.Fatal(err)
		}
		withDevice := b.Process(b.Start("start"), deviceEvent("reading"), b.End("end"), b.Flow("start", "reading"), b.Flow("reading", "end"))
		if _, err = c.UpdateModel(ctx, alice, ns, m.Id, model.ModelInput{Xml: withDevice}); err != nil {
			t.Fatal(err)
		}
		_, err = c.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{})
		if !errors.Is(err, model.ErrValidation) || !slices.ContainsFunc(model.AsError(err).Issues, func(i model.Issue) bool { return i.ElementId == "reading" }) {
			t.Fatalf("a new device event without selection is a validation error naming it: %v", err)
		}
		if d, err = c.GetDeployment(ctx, alice, ns, d.Id); err != nil || d.Version != 1 || d.ModelVersion != 1 {
			t.Fatalf("no new version: %+v %v", d, err)
		}

		own, err := c.CreateDeployment(ctx, alice, ns, model.DeploymentInput{Xml: waitingModel()})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = c.UpdateDeploymentModel(ctx, alice, ns, own.Id, model.ModelUpdateInput{}); !errors.Is(err, model.ErrBadRequest) {
			t.Fatalf("a deployment of own BPMN has no model to follow: %v", err)
		}
		if err = c.DeleteModel(ctx, alice, ns, m.Id, false); err != nil {
			t.Fatal(err)
		}
		if _, err = c.UpdateDeploymentModel(ctx, alice, ns, d.Id, model.ModelUpdateInput{}); !errors.Is(err, model.ErrBadRequest) {
			t.Fatalf("a deleted model cannot be followed: %v", err)
		}
	})
}

// Reads of deployments name the newest version of their model, so that a client can offer the
// update; a deployment without model or with a deleted one has none (SNRGY-5180).
func TestDeploymentsNameTheNewestVersionOfTheirModel(t *testing.T) {
	each(t, func(t *testing.T, c client.Client) {
		m, err := c.CreateModel(ctx, alice, ns, model.ModelInput{Xml: waitingModel()})
		if err != nil {
			t.Fatal(err)
		}
		fromModel, err := c.CreateDeployment(ctx, alice, ns, model.DeploymentInput{ModelId: m.Id})
		if err != nil {
			t.Fatal(err)
		}
		own, err := c.CreateDeployment(ctx, alice, ns, model.DeploymentInput{Xml: waitingModel()})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			if _, err = c.UpdateModel(ctx, alice, ns, m.Id, model.ModelInput{Xml: waitingModel()}); err != nil {
				t.Fatal(err)
			}
		}
		latest := func() map[string]int {
			t.Helper()
			page, err := c.ListDeployments(ctx, alice, ns, model.DeploymentListOptions{})
			if err != nil {
				t.Fatal(err)
			}
			result := map[string]int{}
			for _, d := range page.Items {
				result[d.Id] = d.ModelLatestVersion
			}
			return result
		}
		if got, err := c.GetDeployment(ctx, alice, ns, fromModel.Id); err != nil || got.ModelVersion != 1 || got.ModelLatestVersion != 3 {
			t.Fatalf("get: %+v %v", got, err)
		}
		if got := latest(); !reflect.DeepEqual(got, map[string]int{fromModel.Id: 3, own.Id: 0}) {
			t.Fatalf("list: %v", got)
		}
		if err = c.DeleteModel(ctx, alice, ns, m.Id, false); err != nil {
			t.Fatal(err)
		}
		if got, err := c.GetDeployment(ctx, alice, ns, fromModel.Id); err != nil || !got.ModelDeleted || got.ModelLatestVersion != 0 {
			t.Fatalf("a deleted model has no newest version: %+v %v", got, err)
		}
		if got := latest(); !reflect.DeepEqual(got, map[string]int{fromModel.Id: 0, own.Id: 0}) {
			t.Fatalf("list after the deletion: %v", got)
		}
	})
}
