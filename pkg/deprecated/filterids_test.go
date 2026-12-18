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
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	b "github.com/SENERGY-Platform/automation-engine/pkg/bpmn/bpmntest"
	"github.com/SENERGY-Platform/automation-engine/pkg/client"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/server"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/models/go/models"
)

// swappedFilterIdsEnv serves the deprecated API with p1 of alice and its operator o1 in
// analytics-pipeline, whose url is set only with withPipelines; lookups counts its requests
func swappedFilterIdsEnv(t *testing.T, withPipelines bool, handling string) (e *env, lookups *atomic.Int32) {
	lookups = &atomic.Int32{}
	pipelines := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lookups.Add(1)
		if r.URL.Path != "/pipeline/p1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "p1", "userId": "alice", "operators": []map[string]any{
			{"id": "o1", "name": "stopping", "deploymentType": "cloud", "outputTopic": "analytics-stopping"},
		}})
	}))
	t.Cleanup(pipelines.Close)
	ctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	srv, err := client.NewTestServer(ctx, func(config *configuration.Config, deps *server.Dependencies) {
		if withPipelines {
			config.AnalyticsPipelineUrl = pipelines.URL
		}
		config.SwappedFilterIdHandling = handling
		deps.DeviceRepository = noDevices{}
	})
	if err != nil {
		t.Fatal(err)
	}
	httpServer := httptest.NewServer(srv.Handler)
	t.Cleanup(httpServer.Close)
	return &env{t: t, srv: srv, url: httpServer.URL}, lookups
}

// deploySwapped deploys a catch event on the generic event source with filter_ids, as the deploy
// dialog of the web-ui sends it, and returns status and body of the answer
func deploySwapped(e *env, filterIds string) (int, string) {
	e.t.Helper()
	return send(e, http.MethodPost, "/deprecated/deployment/v3/deployments?source=sepl", withFilterIds(e, filterIds))
}

// withFilterIds is a prepared deployment whose catch event waits for the generic event source
func withFilterIds(e *env, filterIds string) models.Deployment {
	e.t.Helper()
	xml := b.Process(b.Start("start"),
		`<bpmn:intermediateCatchEvent id="prediction"><bpmn:messageEventDefinition/></bpmn:intermediateCatchEvent>`,
		b.End("end"), b.Flow("start", "prediction"), b.Flow("prediction", "end"))
	var prepared models.Deployment
	if status, _ := e.call(alice, http.MethodPost, "/deployment/v3/prepared-deployments?with_options=false", map[string]string{"xml": xml, "svg": "<svg/>"}, &prepared); status != http.StatusOK {
		e.t.Fatalf("prepare: %v", status)
	}
	prepared.Name = "Thermostat"
	for i, element := range prepared.Elements {
		if element.BpmnId == "prediction" {
			prepared.Elements[i].ConditionalEvent.Selection.SelectedGenericEventSource = &models.GenericEventSource{FilterType: "operatorId", FilterIds: filterIds, Topic: "analytics-stopping"}
		}
	}
	return prepared
}

// send sends the deployment and returns status and body of the answer
func send(e *env, method string, path string, deployment models.Deployment) (int, string) {
	e.t.Helper()
	raw, _ := json.Marshal(deployment)
	req, _ := http.NewRequest(method, e.url+path, bytes.NewReader(raw))
	req.Header.Set("Authorization", alice)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(body))
}

// The flow engine names an operator input "<operator id>:<pipeline id>"; a deployment with filter_ids
// in that order is rejected with the order it expects (SNRGY-2174).
func TestDeployDialogRejectsSwappedFilterIds(t *testing.T) {
	e, _ := swappedFilterIdsEnv(t, true, configuration.SwappedFilterIdReject)
	status, body := deploySwapped(e, "o1:p1")
	expected := `filter_ids "o1:p1" looks like "<operator id>:<pipeline id>"; a generic event source expects "<pipeline id>:<operator id>"`
	if status != http.StatusBadRequest || body != expected {
		t.Fatalf("%v %v", status, body)
	}
	list, err := e.srv.Controller.ListDeployments(ctx, alice, "processes", model.DeploymentListOptions{})
	if err != nil || list.Total != 0 {
		t.Errorf("nothing is deployed: %+v %v", list, err)
	}
}

// With swapped_filter_id_handling correct, the pair is swapped back: the deployment stores and
// describes the operator of the pipeline and shows it in the right order (SNRGY-2174).
func TestDeployDialogCorrectsSwappedFilterIds(t *testing.T) {
	e, _ := swappedFilterIdsEnv(t, true, configuration.SwappedFilterIdCorrect)
	status, body := deploySwapped(e, "o1:p1")
	if status != http.StatusOK {
		t.Fatalf("%v %v", status, body)
	}
	var deployed models.Deployment
	if err := json.Unmarshal([]byte(body), &deployed); err != nil {
		t.Fatal(err)
	}
	version, err := e.srv.Controller.GetDeploymentVersion(ctx, alice, "processes", deployed.Id, 1)
	if err != nil {
		t.Fatal(err)
	}
	if s := version.Selections["prediction"]; s != (model.Selection{PipelineId: "p1", OperatorId: "o1"}) {
		t.Errorf("stored selection: %+v", s)
	}
	var descriptions []model.EventDescription
	_ = e.srv.Store.Tx(ctx, func(tx *store.Tx) (err error) {
		descriptions, err = tx.ListEventDescriptions(deployed.Id, 0)
		return err
	})
	if len(descriptions) != 1 || descriptions[0].PipelineId != "p1" || descriptions[0].OperatorId != "o1" || descriptions[0].Topic != "analytics-stopping" {
		t.Errorf("the worker matches the corrected pair: %+v", descriptions)
	}
	var read models.Deployment
	e.call(alice, http.MethodGet, "/deployment/v3/deployments/"+deployed.Id+"?with_options=false", nil, &read)
	if source := elementById(read, "prediction").ConditionalEvent.Selection.SelectedGenericEventSource; source == nil || source.FilterIds != "p1:o1" {
		t.Errorf("reading shows the corrected pair: %+v", source)
	}
}

// Without analytics_pipeline_url nothing is checked: the deployment is rejected as every
// analytics event is, without a lookup.
func TestDeployDialogWithoutPipelinesDoesNotCheckFilterIds(t *testing.T) {
	for _, handling := range []string{configuration.SwappedFilterIdReject, configuration.SwappedFilterIdCorrect} {
		e, lookups := swappedFilterIdsEnv(t, false, handling)
		status, body := deploySwapped(e, "o1:p1")
		if status != http.StatusBadRequest || !strings.Contains(body, "analytics events are not configured") {
			t.Errorf("%v: %v %v", handling, status, body)
		}
		if n := lookups.Load(); n != 0 {
			t.Errorf("%v: no lookup: %v", handling, n)
		}
	}
}

// A pair that is neither right nor swapped is rejected by the describer as before.
func TestDeployDialogRejectsAnUnknownPipelineAsBefore(t *testing.T) {
	for _, handling := range []string{configuration.SwappedFilterIdReject, configuration.SwappedFilterIdCorrect} {
		e, _ := swappedFilterIdsEnv(t, true, handling)
		status, body := deploySwapped(e, "p9:o9")
		if status != http.StatusBadRequest || body != "validation failed: prediction: pipeline p9 does not exist or the owner of the deployment may not read it" {
			t.Errorf("%v: %v %v", handling, status, body)
		}
	}
}

// A correct pair costs the one read of the pipeline the deploy made before (SNRGY-2174).
func TestDeployDialogReadsThePipelineOfACorrectPairOnce(t *testing.T) {
	for _, handling := range []string{configuration.SwappedFilterIdReject, configuration.SwappedFilterIdCorrect} {
		e, lookups := swappedFilterIdsEnv(t, true, handling)
		if status, body := deploySwapped(e, "p1:o1"); status != http.StatusOK {
			t.Fatalf("%v: %v %v", handling, status, body)
		}
		if n := lookups.Load(); n != 1 {
			t.Errorf("%v: one lookup: %v", handling, n)
		}
	}
}

// The deployment stores the corrected pair; sending the same swapped pair again is no change and
// makes no new version.
func TestDeployDialogRepeatsAnUpdateWithSwappedFilterIdsWithoutChange(t *testing.T) {
	e, _ := swappedFilterIdsEnv(t, true, configuration.SwappedFilterIdCorrect)
	status, body := deploySwapped(e, "o1:p1")
	if status != http.StatusOK {
		t.Fatalf("%v %v", status, body)
	}
	var deployed models.Deployment
	if err := json.Unmarshal([]byte(body), &deployed); err != nil {
		t.Fatal(err)
	}
	update := withFilterIds(e, "o1:p1")
	update.Id, update.Name = deployed.Id, deployed.Name
	if status, body = send(e, http.MethodPut, "/deprecated/deployment/v3/deployments/"+deployed.Id+"?source=sepl", update); status != http.StatusOK {
		t.Fatalf("%v %v", status, body)
	}
	d, err := e.srv.Controller.GetDeployment(ctx, alice, "processes", deployed.Id)
	if err != nil || d.Version != 1 {
		t.Errorf("no new version: %+v %v", d.Version, err)
	}
}
