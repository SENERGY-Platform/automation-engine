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

package fogsync_test

import (
	"strings"
	"testing"
	"time"

	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/fogsync"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
)

// startDeployAndStart starts a smart service that deploys the process of newDeviceEnv to the
// gateway, waits for the done event as designs of the former workers do, and starts it; wait is
// the value of wait_for_gateway on both tasks, empty for none
func startDeployAndStart(t *testing.T, e *env, modelId string, wait string) string {
	t.Helper()
	deployInputs := []string{
		b.InText("process_deployment.process_model_id", modelId),
		b.InText("process_deployment.prefer_fog_deployment", "true"),
		b.InText("process_deployment.work.selection", `{"device_selection":{"device_id":"d1"}}`),
		b.OutScript("deployment", "process_deployment_id"), b.OutScript("done", "done_event"),
	}
	startInputs := []string{
		b.InText("process_deployment_start.process_deployment_id", "{{.deployment}}"),
		b.OutScript("started", "process_instance_id"),
	}
	if wait != "" {
		deployInputs = append(deployInputs, b.InText("process_deployment.wait_for_gateway", wait))
		startInputs = append(startInputs, b.InText("process_deployment_start.wait_for_gateway", wait))
	}
	c := e.cloud.Controller
	service, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.Start("start"),
		b.Service("deploy", "process_deployment", deployInputs...),
		`<bpmn:intermediateCatchEvent id="deployed" senergy:messageName="done"><bpmn:messageEventDefinition/></bpmn:intermediateCatchEvent>`,
		b.Service("run", "process_deployment_start", startInputs...),
		b.End("end"),
		b.Flow("start", "deploy"), b.Flow("deploy", "deployed"), b.Flow("deployed", "run"), b.Flow("run", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: service.Id})
	if err != nil {
		t.Fatal(err)
	}
	return inst.Id
}

// waitForTheSmartService waits until the smart service no longer runs and returns its variables
func (this *env) waitForTheSmartService(id string) (model.Instance, map[string]any) {
	this.t.Helper()
	var current model.Instance
	var values map[string]any
	this.waitFor("the end of the smart service", func() bool {
		current, values = this.smartService(id)
		return current.State != model.StateRunning
	})
	return current, values
}

func (this *env) incidentsOf(id string) []model.Incident {
	this.t.Helper()
	incidents, err := this.cloud.Controller.ListIncidents(ctx, alice, "smart-services", model.IncidentListOptions{InstanceId: id})
	if err != nil {
		this.t.Fatal(err)
	}
	return incidents.Items
}

// waitForTheDeployModule waits until the deploy task created its deployment and returns its id;
// the module exists from then on, also while the task waits for the gateway
func (this *env) waitForTheDeployModule(id string) string {
	this.t.Helper()
	var deploymentId string
	this.waitFor("the module of the deployment", func() bool {
		modules, _ := this.cloud.Controller.ListModules(ctx, alice, "smart-services", model.ModuleListOptions{InstanceId: id})
		for _, m := range modules.Items {
			if m.ModuleType == "process_deployment" {
				deploymentId, _ = m.Data["process_deployment_id"].(string)
			}
		}
		return deploymentId != ""
	})
	return deploymentId
}

// SNRGY-5158: a smart service goes on only once the user can work with what it created on the
// gateway: the deploy task completes when the gateway has the deployment, the start task when it
// has started the instance.
func TestASmartServiceWaitsUntilTheGatewayHasItsDeploymentAndStart(t *testing.T) {
	e, modelId := newDeviceEnv(t)
	e.online.Store(false)
	id := startDeployAndStart(t, e, modelId, "")
	deploymentId := e.waitForTheDeployModule(id)
	// several passes of the wait while the gateway does not answer
	time.Sleep(1500 * time.Millisecond)
	if current, values := e.smartService(id); current.State != model.StateRunning || values["deployment"] != nil {
		t.Fatalf("the deploy task waits for the gateway: %v %v", current.State, values)
	}
	e.online.Store(true)
	current, values := e.waitForTheSmartService(id)
	if current.State != model.StateCompleted || len(e.incidentsOf(id)) > 0 {
		t.Fatalf("the smart service completes: %v %+v", current.State, e.incidentsOf(id))
	}
	if values["deployment"] != deploymentId {
		t.Errorf("the deploy task completes with the output of its execution: %v", values)
	}
	started, _ := values["started"].(string)
	if _, err := instanceOn(e.gateway, started); err != nil {
		t.Errorf("the gateway has the instance when the smart service goes on: %v", err)
	}
}

// With wait_for_gateway=false, both tasks complete at once, as before.
func TestASmartServiceWithoutWaitForGatewayGoesOnAtOnce(t *testing.T) {
	e, modelId := newDeviceEnv(t)
	e.online.Store(false)
	id := startDeployAndStart(t, e, modelId, "false")
	current, values := e.waitForTheSmartService(id)
	if current.State != model.StateCompleted || len(e.incidentsOf(id)) > 0 {
		t.Fatalf("the smart service completes while the gateway is offline: %v %+v", current.State, e.incidentsOf(id))
	}
	started, _ := values["started"].(string)
	if inst := e.cloudInstance(started); inst.State != model.StatePending {
		t.Errorf("the instance waits for the gateway in the cloud: %v", inst.State)
	}
}

// WAIT_FOR_GATEWAY=false makes not waiting the default; the task input still decides.
func TestWaitForGatewayIsTheDefaultOfTheConfiguration(t *testing.T) {
	e, modelId := newDeviceEnv(t, func(c *configuration.Config) { c.WaitForGateway = false })
	e.online.Store(false)
	byDefault := startDeployAndStart(t, e, modelId, "")
	waiting := startDeployAndStart(t, e, modelId, "true")
	if current, _ := e.waitForTheSmartService(byDefault); current.State != model.StateCompleted {
		t.Fatalf("without the input, the configuration decides: %v %+v", current.State, e.incidentsOf(byDefault))
	}
	if current, _ := e.smartService(waiting); current.State != model.StateRunning {
		t.Fatalf("wait_for_gateway=true waits anyway: %v", current.State)
	}
}

// After WAIT_FOR_GATEWAY_TIMEOUT, the tasks complete as without waiting by default.
func TestASmartServiceGoesOnAfterTheWaitForTheGateway(t *testing.T) {
	e, modelId := newDeviceEnv(t, func(c *configuration.Config) { c.WaitForGatewayTimeout = "300ms" })
	e.online.Store(false)
	id := startDeployAndStart(t, e, modelId, "")
	if current, _ := e.waitForTheSmartService(id); current.State != model.StateCompleted || len(e.incidentsOf(id)) > 0 {
		t.Fatalf("the smart service completes after the timeouts: %v %+v", current.State, e.incidentsOf(id))
	}
}

// WAIT_FOR_GATEWAY_ON_TIMEOUT=fail ends the wait with an incident instead.
func TestAWaitForTheGatewayCanFailOnTimeout(t *testing.T) {
	e, modelId := newDeviceEnv(t, func(c *configuration.Config) {
		c.WaitForGatewayTimeout, c.WaitForGatewayOnTimeout = "300ms", configuration.WaitForGatewayFail
	})
	e.online.Store(false)
	id := startDeployAndStart(t, e, modelId, "")
	e.waitForTheSmartService(id)
	incidents := e.incidentsOf(id)
	if len(incidents) != 1 || !strings.Contains(incidents[0].Message, "did not acknowledge") {
		t.Fatalf("the deploy task fails with an incident: %+v", incidents)
	}
}

// A deployment the gateway could not apply fails the deploy task, instead of a start that fails
// later.
func TestADeploymentTheGatewayRefusedFailsTheDeployTask(t *testing.T) {
	e, modelId := newDeviceEnv(t)
	e.online.Store(false)
	id := startDeployAndStart(t, e, modelId, "")
	deploymentId := e.waitForTheDeployModule(id)
	err := e.cloud.Store.Tx(ctx, func(tx *store.Tx) error {
		d, _, err := tx.GetDesired(network, fogsync.ResourceDeployment, deploymentId)
		if err != nil {
			return err
		}
		return tx.SetDesiredApplied(network, fogsync.ResourceDeployment, deploymentId, d.Version, "namespace processes is not known on the gateway", time.Now())
	})
	if err != nil {
		t.Fatal(err)
	}
	e.waitForTheSmartService(id)
	incidents := e.incidentsOf(id)
	if len(incidents) != 1 || !strings.Contains(incidents[0].Message, "failed on gateway") || !strings.Contains(incidents[0].Message, "namespace processes") {
		t.Fatalf("the deploy task fails with the error of the gateway: %+v", incidents)
	}
}
