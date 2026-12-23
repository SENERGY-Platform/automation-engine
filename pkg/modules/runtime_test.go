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
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/client"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/server"
)

var ctx = context.Background()
var alice = client.TestToken("alice")

// keycloak answers token exchanges with an unsigned token of the requested user
func keycloak(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		token := strings.TrimPrefix(auth.UnsignedToken(r.Form.Get("requested_subject")), "Bearer ")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": token, "expires_in": 300})
	}))
	t.Cleanup(server.Close)
	return server
}

// subject reads the user of an unsigned test token
func subject(token string) string {
	parts := strings.Split(strings.TrimPrefix(token, "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Sub string `json:"sub"`
	}
	_ = json.Unmarshal(raw, &claims)
	return claims.Sub
}

// tokenOf names the user of a token in recorded requests: tokens of the same user differ in
// their expiry, which counts in seconds
func tokenOf(header string) string {
	return "token of " + subject(header)
}

// recorder is a fake service that remembers its requests
type recorder struct {
	mux      sync.Mutex
	requests []string
	bodies   []map[string]any
	answer   func(r *http.Request) any
}

func (this *recorder) server(t *testing.T) *httptest.Server {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		this.mux.Lock()
		this.requests = append(this.requests, r.Method+" "+r.URL.Path+" "+tokenOf(r.Header.Get("Authorization")))
		this.bodies = append(this.bodies, body)
		this.mux.Unlock()
		if this.answer != nil {
			_ = json.NewEncoder(w).Encode(this.answer(r))
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func (this *recorder) all() []string {
	this.mux.Lock()
	defer this.mux.Unlock()
	return append([]string{}, this.requests...)
}

func newServer(t *testing.T, configure func(*configuration.Config)) *server.Server {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	keycloakUrl := keycloak(t).URL
	srv, err := client.NewTestServer(ctx, func(config *configuration.Config, _ *server.Dependencies) {
		config.AuthEndpoint = keycloakUrl
		config.AuthClientId = "engine"
		configure(config)
	})
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func waitFor(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %v", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestModuleHandlersRunWithTemplatesScriptsAndOwnerTokens(t *testing.T) {
	importDeploy := &recorder{answer: func(r *http.Request) any { return map[string]any{"id": "imp-1", "name": "kitchen import"} }}
	importUrl := importDeploy.server(t).URL
	srv := newServer(t, func(c *configuration.Config) { c.ImportDeployUrl = importUrl })
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.StartWithForm("start", "room="),
		b.Service("describe", "info",
			b.InText("prescript", `variables.write("greeting", "hello " + variables.read("room"))`),
			b.InText("info.module_type", "widget"),
			b.InText("info.module_data", `{"room":"{{.room}}"}`)),
		b.Service("load", "import",
			b.InText("import.request", `{"name":"{{.room}} import","import_type_id":"urn:type","configs":[]}`),
			b.OutScript("import_id", "import_id")),
		b.End("end"),
		b.Flow("start", "describe"), b.Flow("describe", "load"), b.Flow("load", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id, Variables: map[string]any{"room": "kitchen"}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.Status == model.StatusReady
	})
	vars, _ := c.GetVariables(ctx, alice, "smart-services", inst.Id)
	values := map[string]any{}
	for _, v := range vars {
		values[v.Name] = v.Value
	}
	if values["greeting"] != "hello kitchen" || values["import_id"] != "imp-1" {
		t.Fatalf("prescripts write instance variables, outputs map back: %v", values)
	}
	if requests := importDeploy.all(); len(requests) != 1 || requests[0] != "POST /instances "+"token of alice" || importDeploy.bodies[0]["name"] != "kitchen import" {
		t.Fatalf("the import is created from the rendered template with the owner's token (TASK-28): %v %v", requests, importDeploy.bodies)
	}
	modules, err := c.ListModules(ctx, alice, "smart-services", model.ModuleListOptions{InstanceId: inst.Id})
	if err != nil || modules.Total != 2 {
		t.Fatalf("modules: %+v %v", modules, err)
	}
	byType := map[string]model.Module{}
	for _, m := range modules.Items {
		byType[m.ModuleType] = m
	}
	if byType["widget"].Data["room"] != "kitchen" || byType["import"].DeleteInfo == nil || byType["import"].DeleteInfo.Url != importUrl+"/instances/imp-1" {
		t.Fatalf("module data and delete info as the workers wrote them (SMS-12): %+v", modules.Items)
	}
	if other, err := c.ListModules(ctx, client.TestToken("bob"), "smart-services", model.ModuleListOptions{InstanceId: inst.Id}); err != nil || other.Total != 0 {
		t.Fatalf("modules of instances others cannot read stay hidden: %+v %v", other, err)
	}

	if err = c.DeleteInstances(ctx, alice, "smart-services", []string{inst.Id}); err != nil {
		t.Fatal(err)
	}
	if err = srv.ModuleRemover.Process(ctx); err != nil {
		t.Fatal(err)
	}
	if requests := importDeploy.all(); len(requests) != 2 || requests[1] != "DELETE /instances/imp-1 "+"token of alice" {
		t.Fatalf("deleting the instance removes the import with the owner's token (SMS-06): %v", requests)
	}
}

func TestHealthChecksMarkStoppedPipelinesInTheStatus(t *testing.T) {
	// the pipeline runs until the test stops it: the background pass of the server may check the
	// new module at any time, and must find nothing to report before then
	var running atomic.Bool
	running.Store(true)
	flowEngine := &recorder{answer: func(r *http.Request) any { return map[string]any{"id": "p1", "running": running.Load()} }}
	flowUrl := flowEngine.server(t).URL
	notifier, developers := &recorder{}, &recorder{}
	notifierUrl, developersUrl := notifier.server(t).URL, developers.server(t).URL
	srv := newServer(t, func(c *configuration.Config) {
		c.FlowEngineUrl, c.FlowParserUrl, c.DeviceRepositoryUrl = flowUrl, flowUrl, flowUrl
		c.NotifierUrl, c.DeveloperNotificationsUrl = notifierUrl, developersUrl
	})
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Name: "Ventilation", Xml: b.Process(
		b.Start("start"),
		b.Service("describe", "info", b.InText("info.module_type", "analytics"), b.InText("info.module_data", `{"pipeline_id":"p1"}`)),
		b.End("end"), b.Flow("start", "describe"), b.Flow("describe", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	status := func() model.Instance {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current
	}
	waitFor(t, "the smart service", func() bool { return status().Status == model.StatusReady })
	before := len(flowEngine.all())
	running.Store(false)
	// the first finding and one of a second replica right after it are only suspected
	for range 2 {
		if err = srv.Modules.CheckModules(ctx, 0, time.Hour); err != nil {
			t.Fatal(err)
		}
		if current := status(); current.Status != model.StatusReady {
			t.Fatalf("a pipeline stopped only shortly, a pod being replaced, is no error yet: %+v", current)
		}
	}
	if err = srv.Modules.CheckModules(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	if current := status(); current.Status != model.StatusError || !strings.Contains(current.StatusMessage, "analytics: pipeline p1 is not running") {
		t.Fatalf("a pipeline still stopped at the recheck shows as module error in the status (SMS-11): %+v", current)
	}
	if requests := flowEngine.all()[before:]; len(requests) == 0 || slices.ContainsFunc(requests, func(r string) bool { return r != "GET /pipeline/p1 "+"token of alice" }) {
		t.Fatalf("the check asks with the owner's token: %v", requests)
	}
	// the confirmed error goes to the owner and, as a copy, to the developers (SNRGY-4537), once:
	// a further check that still finds it queues nothing. Notifications go out in the order they
	// were queued, so once a marker queued after that check has arrived, so has everything before.
	if err = srv.Modules.CheckModules(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err = srv.Engine.QueueNotification(ctx, "alice", "", "marker", "queued after the checks"); err != nil {
		t.Fatal(err)
	}
	moduleErrors := func(r *recorder, field string) (result []map[string]any, marker bool) {
		r.mux.Lock()
		defer r.mux.Unlock()
		for _, body := range r.bodies {
			text := fmt.Sprint(body[field])
			marker = marker || strings.Contains(text, "marker")
			if strings.Contains(text, "Smart-Service-Module Error") {
				result = append(result, body)
			}
		}
		return result, marker
	}
	waitFor(t, "the marker and its developer copy", func() bool {
		_, toOwner := moduleErrors(notifier, "title")
		_, toDevelopers := moduleErrors(developers, "body")
		return toOwner && toDevelopers
	})
	sent, _ := moduleErrors(notifier, "title")
	if len(sent) != 1 || sent[0]["userId"] != "alice" || sent[0]["title"] != "Smart-Service-Module Error in Ventilation" ||
		!strings.Contains(fmt.Sprint(sent[0]["message"]), "Module-Type: analytics\nError: analytics: pipeline p1 is not running") {
		t.Fatalf("one notification of the module error to the owner: %v", sent)
	}
	if copies, _ := moduleErrors(developers, "body"); len(copies) != 1 {
		t.Fatalf("one copy to developer-notifications: %v", copies)
	}
	running.Store(true)
	if err = srv.Modules.CheckModules(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	if current := status(); current.Status != model.StatusReady {
		t.Fatalf("a recovered module clears the error: %+v", current)
	}
}

// The finding of a stopped pipeline carries the message of analytics-flow-engine, which tells
// why it does not run, into the status and the notification (SNRGY-3936).
func TestAStoppedPipelineNamesTheMessageOfTheFlowEngine(t *testing.T) {
	var running atomic.Bool
	running.Store(true)
	flowEngine := &recorder{answer: func(r *http.Request) any {
		return map[string]any{"running": running.Load(), "transitioning": false, "message": "CrashLoopBackOff: back-off restarting failed container"}
	}}
	flowUrl := flowEngine.server(t).URL
	srv := newServer(t, func(c *configuration.Config) {
		c.FlowEngineUrl, c.FlowParserUrl, c.DeviceRepositoryUrl = flowUrl, flowUrl, flowUrl
	})
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Name: "Ventilation", Xml: b.Process(
		b.Start("start"),
		b.Service("describe", "info", b.InText("info.module_type", "analytics"), b.InText("info.module_data", `{"pipeline_id":"p1"}`)),
		b.End("end"), b.Flow("start", "describe"), b.Flow("describe", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	status := func() model.Instance {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current
	}
	waitFor(t, "the smart service", func() bool { return status().Status == model.StatusReady })
	running.Store(false)
	for _, recheck := range []time.Duration{time.Hour, 0} {
		if err = srv.Modules.CheckModules(ctx, 0, recheck); err != nil {
			t.Fatal(err)
		}
	}
	if current := status(); current.Status != model.StatusError ||
		!strings.HasSuffix(current.StatusMessage, "analytics: pipeline p1 is not running: CrashLoopBackOff: back-off restarting failed container") {
		t.Fatalf("the message of the flow engine is part of the module error: %+v", current)
	}
}

// An import whose container stopped running shows as module error once the recheck still finds
// it, with the reason import-deploy gives; before, the check only asked whether it existed
// (SNRGY-4539).
func TestHealthChecksMarkStoppedImportsInTheStatus(t *testing.T) {
	var running atomic.Bool
	running.Store(true)
	importDeploy := &recorder{answer: func(r *http.Request) any {
		if r.Method == http.MethodPost {
			return map[string]any{"id": "imp-1"}
		}
		return map[string]any{"id": "imp-1", "restart": true, "status": map[string]any{"running": running.Load(), "transitioning": !running.Load(), "message": map[bool]string{true: "", false: "Deployment does not have minimum availability."}[running.Load()]}}
	}}
	importUrl := importDeploy.server(t).URL
	srv := newServer(t, func(c *configuration.Config) { c.ImportDeployUrl = importUrl })
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.Start("start"),
		b.Service("load", "import", b.InText("import.request", `{"name":"kitchen import","import_type_id":"urn:type","configs":[]}`)),
		b.End("end"), b.Flow("start", "load"), b.Flow("load", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	status := func() model.Instance {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current
	}
	waitFor(t, "the smart service", func() bool { return status().Status == model.StatusReady })
	if err = srv.Modules.CheckModules(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	if current := status(); current.Status != model.StatusReady {
		t.Fatalf("a running import is healthy: %+v", current)
	}
	running.Store(false)
	for _, recheck := range []time.Duration{time.Hour, 0} {
		if err = srv.Modules.CheckModules(ctx, 0, recheck); err != nil {
			t.Fatal(err)
		}
	}
	if current := status(); current.Status != model.StatusError || !strings.HasSuffix(current.StatusMessage, "error = import: import imp-1 is not running: Deployment does not have minimum availability.") {
		t.Fatalf("a stopped import shows as module error with the reason of import-deploy: %+v", current)
	}
	if requests := importDeploy.all(); requests[len(requests)-1] != "GET /instances/imp-1 token of alice" {
		t.Fatalf("the check reads the instance with the owner's token: %v", requests)
	}
}

func TestSmartServicesDeployAndStartManagedProcesses(t *testing.T) {
	srv := newServer(t, func(*configuration.Config) {})
	c := srv.Controller
	m, err := c.CreateModel(ctx, alice, "processes", model.ModelInput{Xml: b.Process(
		b.Message("m", "go"),
		b.Start("start"), b.Task("configure", b.InText("target", "1"), b.OutScript("target", "target")), b.CatchMessage("wait", "m"), b.End("end"),
		b.Flow("start", "configure"), b.Flow("configure", "wait"), b.Flow("wait", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.StartWithForm("start", "target="),
		b.Service("deploy", "process_deployment",
			b.InText("process_deployment.process_model_id", m.Id),
			b.InText("process_deployment.name", "for {{.target}}"),
			b.InText("process_deployment.configure.parameter.target", "{{.target}}"),
			b.OutScript("deployment", "process_deployment_id"), b.OutScript("done", "done_event")),
		`<bpmn:intermediateCatchEvent id="deployed" senergy:messageName="done"><bpmn:messageEventDefinition/></bpmn:intermediateCatchEvent>`,
		b.Service("run", "process_deployment_start", b.InText("process_deployment_start.process_deployment_id", "{{.deployment}}"), b.OutScript("started", "process_instance_id")),
		b.End("end"),
		b.Flow("start", "deploy"), b.Flow("deploy", "deployed"), b.Flow("deployed", "run"), b.Flow("run", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id, Variables: map[string]any{"target": "42"}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.State != model.StateRunning
	})
	current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
	if current.Status != model.StatusReady {
		incidents, _ := c.ListIncidents(ctx, alice, "smart-services", model.IncidentListOptions{InstanceId: inst.Id})
		t.Fatalf("the smart service deployed, waited for the done event and started the process: %+v %+v", current, incidents.Items)
	}
	vars, _ := c.GetVariables(ctx, alice, "smart-services", inst.Id)
	values := map[string]any{}
	for _, v := range vars {
		values[v.Name] = v.Value
	}
	deploymentId, _ := values["deployment"].(string)
	managed, err := c.GetDeployment(ctx, alice, "processes", deploymentId)
	if err != nil || managed.ManagedBy != inst.Id || managed.Name != "for 42" {
		t.Fatalf("the deployment refers to the instance that manages it (NS-08): %+v %v", managed, err)
	}
	started, _ := values["started"].(string)
	processVars, _ := c.GetVariables(ctx, alice, "processes", started)
	if len(processVars) != 1 || processVars[0].Value != "42" {
		t.Fatalf("the parameter of the module overrides the input of the deployed process: %+v", processVars)
	}
	modules, _ := c.ListModules(ctx, alice, "smart-services", model.ModuleListOptions{InstanceId: inst.Id})
	if modules.Total != 2 {
		t.Fatalf("modules: %+v", modules)
	}
	for _, m := range modules.Items {
		if m.DeleteInfo == nil || m.DeleteInfo.Resource == nil || m.DeleteInfo.Resource.Namespace != "processes" {
			t.Fatalf("process modules refer to resources of the engine: %+v", m)
		}
	}
	if err = srv.Modules.CheckModules(ctx, 0, 0); err != nil {
		t.Fatal(err)
	}
	if current, _ = c.GetInstance(ctx, alice, "smart-services", inst.Id); current.Status != model.StatusReady {
		t.Fatalf("existing deployment and running instance are healthy: %+v", current)
	}

	if err = c.DeleteInstances(ctx, alice, "smart-services", []string{inst.Id}); err != nil {
		t.Fatal(err)
	}
	if err = srv.ModuleRemover.Process(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err = c.GetDeployment(ctx, alice, "processes", deploymentId); model.AsError(err).Kind != model.KindNotFound {
		t.Fatalf("the managed deployment goes with the smart service (SMS-12): %v", err)
	}
	if _, err = c.GetInstance(ctx, alice, "processes", started); model.AsError(err).Kind != model.KindNotFound {
		t.Fatalf("the started process goes with it: %v", err)
	}
}

// A process a smart service deployed and started stays healthy when its deployment follows the
// model with restart: the instance keeps its id and runs on. Stop would end it, which the
// health check of the smart service reports (SNRGY-5180).
func TestAManagedProcessStaysHealthyAfterAModelUpdate(t *testing.T) {
	srv := newServer(t, func(*configuration.Config) {})
	c := srv.Controller
	processModel := func(extra string) string {
		return b.Process(
			b.Message("m", "go"),
			b.Start("start"), b.Task("configure", b.InText("target", "1"), b.OutScript("target", "target")), b.Script("extra", "extra", extra), b.CatchMessage("wait", "m"), b.End("end"),
			b.Flow("start", "configure"), b.Flow("configure", "extra"), b.Flow("extra", "wait"), b.Flow("wait", "end"),
		)
	}
	m, err := c.CreateModel(ctx, alice, "processes", model.ModelInput{Xml: processModel("1")})
	if err != nil {
		t.Fatal(err)
	}
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.StartWithForm("start", "target="),
		b.Service("deploy", "process_deployment",
			b.InText("process_deployment.process_model_id", m.Id),
			b.InText("process_deployment.configure.parameter.target", "{{.target}}"),
			b.OutScript("deployment", "process_deployment_id"), b.OutScript("done", "done_event")),
		`<bpmn:intermediateCatchEvent id="deployed" senergy:messageName="done"><bpmn:messageEventDefinition/></bpmn:intermediateCatchEvent>`,
		b.Service("run", "process_deployment_start", b.InText("process_deployment_start.process_deployment_id", "{{.deployment}}"), b.OutScript("started", "process_instance_id")),
		b.End("end"),
		b.Flow("start", "deploy"), b.Flow("deploy", "deployed"), b.Flow("deployed", "run"), b.Flow("run", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id, Variables: map[string]any{"target": "42"}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.State != model.StateRunning
	})
	vars, _ := c.GetVariables(ctx, alice, "smart-services", inst.Id)
	values := map[string]any{}
	for _, v := range vars {
		values[v.Name] = v.Value
	}
	deploymentId, _ := values["deployment"].(string)
	started, _ := values["started"].(string)
	healthy := func() model.Instance {
		t.Helper()
		for _, recheck := range []time.Duration{time.Hour, 0} {
			if err := srv.Modules.CheckModules(ctx, 0, recheck); err != nil {
				t.Fatal(err)
			}
		}
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current
	}
	if current := healthy(); current.Status != model.StatusReady {
		t.Fatalf("the smart service is healthy before the update: %+v", current)
	}

	if _, err = c.UpdateModel(ctx, alice, "processes", m.Id, model.ModelInput{Xml: processModel("2")}); err != nil {
		t.Fatal(err)
	}
	updated, err := c.UpdateDeploymentModel(ctx, alice, "processes", deploymentId, model.ModelUpdateInput{})
	if err != nil || updated.Version != 2 || updated.ModelVersion != 2 || updated.ManagedBy != inst.Id {
		t.Fatalf("update of the managed deployment: %+v %v", updated, err)
	}
	process, err := c.GetInstance(ctx, alice, "processes", started)
	if err != nil || process.State != model.StateRunning || process.Run != 2 || process.DeploymentVersion != 2 {
		t.Fatalf("the started process runs on the new version under its id: %+v %v", process, err)
	}
	waitFor(t, "the new run at the wait", func() bool {
		vars, _ := c.GetVariables(ctx, alice, "processes", started)
		for _, v := range vars {
			if v.Name == "extra" && fmt.Sprint(v.Value) == "2" {
				return true
			}
		}
		return false
	})
	processVars, _ := c.GetVariables(ctx, alice, "processes", started)
	if !slices.ContainsFunc(processVars, func(v model.Variable) bool { return v.Name == "target" && v.Value == "42" }) {
		t.Fatalf("the parameter of the module is kept: %+v", processVars)
	}
	if current := healthy(); current.Status != model.StatusReady {
		t.Fatalf("the smart service stays healthy after the update with restart: %+v", current)
	}

	if _, err = c.UpdateModel(ctx, alice, "processes", m.Id, model.ModelInput{Xml: processModel("3")}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.UpdateDeploymentModel(ctx, alice, "processes", deploymentId, model.ModelUpdateInput{UpdateStrategy: model.UpdateStop}); err != nil {
		t.Fatal(err)
	}
	if current := healthy(); current.Status != model.StatusError {
		t.Fatalf("a stopped process is reported by the smart service: %+v", current)
	}
}

func TestProcessModulesStayInTheReferencedNamespaces(t *testing.T) {
	srv := newServer(t, func(*configuration.Config) {})
	c := srv.Controller
	// a model that exists: a smart service whose model is gone is defective and starts nothing (DEP-14)
	m := processModel(t, srv)
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.Start("start"),
		b.Service("deploy", "process_deployment", b.InText("process_deployment.process_model_id", m.Id), b.InText("process_deployment.namespace", "smart-services")),
		b.End("end"), b.Flow("start", "deploy"), b.Flow("deploy", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the incident", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.State == model.StateIncident && strings.Contains(current.EndReason, "NS-08")
	})
}

func TestWatcherStartsTheMaintenanceProcedureOnChange(t *testing.T) {
	var devices atomic.Value
	devices.Store(`[{"device":{"id":"urn:infai:ses:device:11111111-1111-1111-1111-111111111111"}}]`)
	deviceSelection := &recorder{}
	selection := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deviceSelection.mux.Lock()
		deviceSelection.requests = append(deviceSelection.requests, r.Method+" "+r.URL.String()+" "+tokenOf(r.Header.Get("Authorization")))
		deviceSelection.mux.Unlock()
		_, _ = w.Write([]byte(devices.Load().(string)))
	}))
	t.Cleanup(selection.Close)
	srv := newServer(t, func(c *configuration.Config) { c.DeviceSelectionUrl, c.WatcherMinInterval = selection.URL, "1ms" })
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.Message("m", "devices_changed"),
		b.Start("start"),
		b.Service("watch", "watcher",
			b.InText("watcher.maintenance_procedure", "devices_changed"),
			b.InText("watcher.maintenance_procedure_inputs.level", "3"),
			b.InText("watcher.watch_interval", "1ms"),
			b.InText("watcher.hash_type", "deviceids"),
			b.InText("watcher.watch_devices_by_criteria", `[{"function_id":"f","interaction":"event"}]`)),
		b.End("end"),
		`<bpmn:startEvent id="changed"><bpmn:messageEventDefinition messageRef="m"/></bpmn:startEvent>`,
		b.Service("note", "info", b.InText("info.module_type", "note"), b.InScript("info.module_data", "JSON.stringify({level: level})")),
		b.End("noted"),
		b.Flow("start", "watch"), b.Flow("watch", "end"), b.Flow("changed", "note"), b.Flow("note", "noted"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.Status == model.StatusReady
	})
	notes := func() int {
		page, _ := c.ListModules(ctx, alice, "smart-services", model.ModuleListOptions{InstanceId: inst.Id, ModuleType: "note"})
		return page.Total
	}
	check := func() {
		t.Helper()
		time.Sleep(5 * time.Millisecond)
		if err := srv.Modules.CheckWatches(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check()
	// the background pass of the server may have checked the watch as well
	if requests := deviceSelection.all(); len(requests) == 0 || slices.ContainsFunc(requests, func(r string) bool {
		return !strings.HasPrefix(r, "POST /v2/query/selectables?include_devices=true ") || !strings.HasSuffix(r, "token of alice")
	}) {
		t.Fatalf("the watch asks device-selection with the owner's token: %v", requests)
	}
	check()
	if notes() != 0 {
		t.Fatal("the first check sets the baseline, an unchanged answer starts nothing")
	}
	devices.Store(`[{"device":{"id":"urn:infai:ses:device:22222222-2222-2222-2222-222222222222"}}]`)
	check()
	waitFor(t, "the maintenance procedure", func() bool { return notes() == 1 })
	page, _ := c.ListModules(ctx, alice, "smart-services", model.ModuleListOptions{InstanceId: inst.Id, ModuleType: "note"})
	if page.Items[0].Data["level"] != 3.0 {
		t.Fatalf("the procedure gets the inputs of the watch: %+v", page.Items[0])
	}
	check()
	time.Sleep(50 * time.Millisecond)
	if notes() != 1 {
		t.Fatal("the same answer does not start the procedure again")
	}
}

// A watch of a device group reads the group from device-repository with the owner's token and
// is checked when the consumers of device-groups and devices announce a change (SNRGY-5132), also
// a change of the rights on a member (SNRGY-3936).
func TestWatcherOfADeviceGroupStartsTheMaintenanceProcedureOnAnnouncedChanges(t *testing.T) {
	var members atomic.Value
	members.Store([]string{"dev1", "dev2"})
	repository := &recorder{}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		repository.mux.Lock()
		repository.requests = append(repository.requests, r.Method+" "+r.URL.Path+" "+tokenOf(r.Header.Get("Authorization")))
		repository.mux.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "g1", "name": "batteries", "device_ids": members.Load()})
	}))
	t.Cleanup(fake.Close)
	srv := newServer(t, func(c *configuration.Config) { c.DeviceSelectionUrl, c.DeviceRepositoryUrl = fake.URL, fake.URL })
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.Message("m", "members_changed"),
		b.Start("start"),
		b.Service("watch", "watcher",
			b.InText("watcher.maintenance_procedure", "members_changed"),
			b.InText("watcher.watch_device_group", `{"device_group_selection":{"id":"g1"}}`)),
		b.End("end"),
		`<bpmn:startEvent id="changed"><bpmn:messageEventDefinition messageRef="m"/></bpmn:startEvent>`,
		b.Service("note", "info", b.InText("info.module_type", "note"), b.InText("info.module_data", "{}")),
		b.End("noted"),
		b.Flow("start", "watch"), b.Flow("watch", "end"), b.Flow("changed", "note"), b.Flow("note", "noted"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.Status == model.StatusReady
	})
	if requests := repository.all(); len(requests) == 0 || requests[0] != "GET /device-groups/g1 token of alice" {
		t.Fatalf("the task reads the group with the owner's token: %v", requests)
	}
	notes := func() int {
		page, _ := c.ListModules(ctx, alice, "smart-services", model.ModuleListOptions{InstanceId: inst.Id, ModuleType: "note"})
		return page.Total
	}
	check := func() {
		t.Helper()
		if err := srv.Modules.CheckWatches(ctx); err != nil {
			t.Fatal(err)
		}
	}
	check()
	if notes() != 0 {
		t.Fatal("the group as the task read it is the baseline")
	}
	members.Store([]string{"dev1", "dev2", "dev3"})
	check()
	if notes() != 0 {
		t.Fatal("without an announcement the watch waits for its interval")
	}
	if err = srv.HandleDeviceGroupMessage(ctx, []byte(`{"command":"PUT","id":"g1","device_group":{"id":"g1","device_ids":["dev1","dev2","dev3"]}}`)); err != nil {
		t.Fatal(err)
	}
	check()
	waitFor(t, "the maintenance procedure", func() bool { return notes() == 1 })
	members.Store([]string{"dev1", "dev3"})
	if err = srv.HandleDeviceMessage(ctx, []byte(`{"command":"PUT","id":"dev2"}`)); err != nil {
		t.Fatal(err)
	}
	check()
	time.Sleep(50 * time.Millisecond)
	if notes() != 1 {
		t.Fatal("a written device announces no change of its groups")
	}
	if err = srv.HandleDeviceMessage(ctx, []byte(`{"command":"DELETE","id":"dev2"}`)); err != nil {
		t.Fatal(err)
	}
	check()
	waitFor(t, "the procedure after the deletion of a member", func() bool { return notes() == 2 })
	// the owner loses the right on dev3, which the group keeps without an announcement of its own
	// (SNRGY-3936)
	members.Store([]string{"dev1"})
	if err = srv.HandleDeviceMessage(ctx, []byte(`{"command":"RIGHTS","id":"dev3","rights":{"user_rights":{}}}`)); err != nil {
		t.Fatal(err)
	}
	check()
	waitFor(t, "the procedure after the right on a member changed", func() bool { return notes() == 3 })
}

func TestStartParametersOfSmartServicesWithOptionsAndAutoSelection(t *testing.T) {
	selection := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"device_group":{"id":"g1","name":"lamps"}},{"device_group":{"id":"g2","name":"heaters"}}]`))
	}))
	t.Cleanup(selection.Close)
	srv := newServer(t, func(c *configuration.Config) { c.DeviceSelectionUrl = selection.URL })
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		`<bpmn:startEvent id="start"><bpmn:extensionElements><camunda:formData>`+
			`<camunda:formField id="groups" label="Groups" type="string"><camunda:properties><camunda:property id="iot" value="group"/><camunda:property id="multiple" value="true"/></camunda:properties></camunda:formField>`+
			`<camunda:formField id="everything" type="string"><camunda:properties><camunda:property id="iot" value="group"/><camunda:property id="multiple" value="true"/><camunda:property id="auto_select_all" value="true"/></camunda:properties></camunda:formField>`+
			`</camunda:formData></bpmn:extensionElements></bpmn:startEvent>`,
		b.Script("count", "selected", "JSON.parse(groups).length + '/' + JSON.parse(everything).length"),
		b.End("end"), b.Flow("start", "count"), b.Flow("count", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	described, err := c.DeploymentParameters(ctx, alice, "smart-services", d.Id)
	if err != nil || len(described) != 1 || len(described[0].Options) != 2 || described[0].Options[0].Label != "heaters" {
		t.Fatalf("the start dialog gets the options, auto selected fields stay hidden (SMS-08): %+v %v", described, err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id, Variables: map[string]any{"groups": []any{described[0].Options[0].Value}}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.State != model.StateRunning
	})
	vars, _ := c.GetVariables(ctx, alice, "smart-services", inst.Id)
	values := map[string]any{}
	for _, v := range vars {
		values[v.Name] = v.Value
	}
	if values["selected"] != "1/2" {
		t.Fatalf("the selection arrives as JSON string and auto_select_all takes every option: %v", values)
	}
	if groups, _ := values["groups"].(string); !strings.HasPrefix(groups, `["{\"device_group_selection\":{\"id\":\"g2\"}`) {
		t.Fatalf("a list in a string field is stored as JSON, as models of smart services expect: %v", values["groups"])
	}
}

// SNRGY-5179: a maintenance procedure selects the options of its auto_select_all fields anew;
// the selection the parent stored at its start would still hold a deleted device.
func TestMaintenanceProceduresSelectAutoSelectedFieldsAnew(t *testing.T) {
	deleted := atomic.Bool{}
	selection := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deleted.Load() {
			_, _ = w.Write([]byte(`[{"device_group":{"id":"g2","name":"heaters"}}]`))
			return
		}
		_, _ = w.Write([]byte(`[{"device_group":{"id":"g1","name":"lamps"}},{"device_group":{"id":"g2","name":"heaters"}}]`))
	}))
	t.Cleanup(selection.Close)
	srv := newServer(t, func(c *configuration.Config) { c.DeviceSelectionUrl = selection.URL })
	c := srv.Controller
	field := `<camunda:formField id="everything" type="string"><camunda:properties><camunda:property id="iot" value="group"/><camunda:property id="multiple" value="true"/><camunda:property id="auto_select_all" value="true"/></camunda:properties></camunda:formField>`
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.Message("m", "refresh"),
		`<bpmn:startEvent id="start"><bpmn:extensionElements><camunda:formData>`+field+`</camunda:formData></bpmn:extensionElements></bpmn:startEvent>`,
		`<bpmn:startEvent id="refreshStart"><bpmn:extensionElements><camunda:formData>`+field+`</camunda:formData></bpmn:extensionElements><bpmn:messageEventDefinition messageRef="m"/></bpmn:startEvent>`,
		b.Script("count", "selected", "'' + JSON.parse(everything).length"),
		b.End("end"), b.End("refreshed"),
		b.Flow("start", "end"), b.Flow("refreshStart", "count"), b.Flow("count", "refreshed"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.Status == model.StatusReady
	})
	deleted.Store(true)
	run, err := c.StartMaintenance(ctx, alice, "smart-services", inst.Id, "refresh", model.MaintenanceStartInput{})
	if err != nil {
		t.Fatal(err)
	}
	values := map[string]any{}
	waitFor(t, "the procedure", func() bool {
		vars, _ := c.GetVariables(ctx, alice, "smart-services", run.Id)
		for _, v := range vars {
			values[v.Name] = v.Value
		}
		return values["selected"] != nil
	})
	if values["selected"] != "1" {
		t.Fatalf("the procedure selects anew instead of taking over the stored selection: %v", values)
	}
}

// The worker library fetched tasks without naming variables, so Camunda handed every variable
// of the instance to the scripts as inputs; published designs read their start parameters with
// inputs.get, e.g. the selection a label is taken from. The inputs of the task win.
func TestModuleScriptsReadTheVariablesOfTheInstanceAsInputs(t *testing.T) {
	srv := newServer(t, func(*configuration.Config) {})
	c := srv.Controller
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		b.StartWithForm("start", "input=", "room="),
		b.Service("describe", "info",
			b.InText("room", "from the task"),
			b.InText("prescript", `var input = JSON.parse(inputs.get("input")); variables.write("label", input.device_selection.device_id + " in " + inputs.get("room"))`),
			b.InText("postscript", `variables.write("after", inputs.get("input") !== undefined)`),
			b.InText("info.module_type", "widget"),
			b.InText("info.module_data", `{"label":"{{.label}}"}`)),
		b.End("end"),
		b.Flow("start", "describe"), b.Flow("describe", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id, Variables: map[string]any{
		"input": `{"device_selection":{"device_id":"lamp"}}`, "room": "from the start",
	}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.Status == model.StatusReady || current.Status == model.StatusError
	})
	vars, _ := c.GetVariables(ctx, alice, "smart-services", inst.Id)
	values := map[string]any{}
	for _, v := range vars {
		values[v.Name] = v.Value
	}
	if values["label"] != "lamp in from the task" || values["after"] != true {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		t.Fatalf("scripts read start parameters as inputs, the task's own inputs win: %v %+v", values, current)
	}
}

// smart-service-repository kept a multiple selection as the list it was given, while Camunda got
// it as JSON text; designs read the list with variables.read, e.g. variables.read("geraet")[0],
// and the text with inputs.get.
func TestModuleScriptsReadAMultipleSelectionAsListThroughVariables(t *testing.T) {
	srv := newServer(t, func(*configuration.Config) {})
	c := srv.Controller
	start := `<bpmn:startEvent id="start"><bpmn:extensionElements><camunda:formData>` +
		`<camunda:formField id="geraet" label="devices" type="string"><camunda:properties><camunda:property id="multiple" value="true"/></camunda:properties></camunda:formField>` +
		`<camunda:formField id="single" label="device" type="string"/>` +
		`</camunda:formData></bpmn:extensionElements></bpmn:startEvent>`
	d, err := c.CreateDeployment(ctx, alice, "smart-services", model.DeploymentInput{Xml: b.Process(
		start,
		b.Service("describe", "info",
			b.InText("prescript", `var device = JSON.parse(variables.read("geraet")[0]);
				variables.write("first", device.device_selection.device_id);
				variables.write("text", typeof inputs.get("geraet"));
				variables.write("single_text", typeof variables.read("single"))`),
			b.InText("info.module_type", "widget"),
			b.InText("info.module_data", `{"first":"{{.first}}"}`)),
		b.End("end"),
		b.Flow("start", "describe"), b.Flow("describe", "end"),
	)})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := c.StartInstance(ctx, alice, "smart-services", model.StartInstanceInput{DeploymentId: d.Id, Variables: map[string]any{
		"geraet": []any{`{"device_selection":{"device_id":"meter"}}`},
		"single": `{"device_selection":{"device_id":"lamp"}}`,
	}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the smart service", func() bool {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		return current.Status == model.StatusReady || current.Status == model.StatusError
	})
	vars, _ := c.GetVariables(ctx, alice, "smart-services", inst.Id)
	values := map[string]any{}
	for _, v := range vars {
		values[v.Name] = v.Value
	}
	if values["first"] != "meter" || values["text"] != "string" || values["single_text"] != "string" {
		current, _ := c.GetInstance(ctx, alice, "smart-services", inst.Id)
		t.Fatalf("variables.read gives the list, inputs.get the text, a single selection stays text: %v %+v", values, current)
	}
	if _, isText := values["geraet"].(string); !isText {
		t.Errorf("the instance keeps the JSON text: %#v", values["geraet"])
	}
}
