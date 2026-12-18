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
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/events"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// filterIdPipelines answers GET /pipeline/{id} with p1 of alice and its operator o1; the id
// "broken" answers 500, every other id 404. It records the requests as "<token> <id>".
type filterIdPipelines struct {
	url    string
	mux    sync.Mutex
	lookup []string
}

func newFilterIdPipelines(t *testing.T) *filterIdPipelines {
	result := &filterIdPipelines{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := strings.CutPrefix(r.URL.Path, "/pipeline/")
		result.mux.Lock()
		result.lookup = append(result.lookup, r.Header.Get("Authorization")+" "+id)
		result.mux.Unlock()
		switch id {
		case "p1":
			_ = json.NewEncoder(w).Encode(events.Pipeline{Id: "p1", UserId: "alice", Operators: []events.PipelineOperator{{Id: "o1", Name: "stopping", DeploymentType: "cloud", OutputTopic: analyticsTopic}}})
		case "broken":
			http.Error(w, "unavailable", http.StatusInternalServerError)
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	result.url = server.URL
	return result
}

func (this *filterIdPipelines) lookups() []string {
	this.mux.Lock()
	defer this.mux.Unlock()
	return append([]string(nil), this.lookup...)
}

type filterIdCase struct {
	pipelines *filterIdPipelines
	logs      *bytes.Buffer
	described map[string]model.Selection
	result    []model.EventDescription
	err       error
}

// describeFilterIds describes the event "prediction" of a deployment of alice on the pair; marked
// tells that the pair came from filter_ids. handling is "", reject or correct; "" leaves the
// describer without WithSwappedFilterIds.
func describeFilterIds(t *testing.T, handling string, pipelineId string, operatorId string, marked bool) filterIdCase {
	t.Helper()
	process, _, err := bpmn.Parse(analyticsProcess())
	if err != nil {
		t.Fatal(err)
	}
	c := filterIdCase{pipelines: newFilterIdPipelines(t), logs: &bytes.Buffer{}}
	describer := events.NewDescriber(&fakeRepo{}, time.Minute, tokens, fakeImports{}).WithPipelines(events.NewPipelines(c.pipelines.url))
	if handling != "" {
		describer = describer.WithSwappedFilterIds(handling == "correct", slog.New(slog.NewJSONHandler(c.logs, nil)))
	}
	selections := map[string]model.Selection{"prediction": {PipelineId: pipelineId, OperatorId: operatorId}}
	var filterIds []string
	if marked {
		filterIds = []string{"prediction"}
	}
	c.result, _, c.described, c.err = describer.DescribeFilterIds(ctx, model.Deployment{Id: "dep", Namespace: "processes", Owner: "alice"}, 1, process, selections, filterIds)
	if !reflect.DeepEqual(selections, map[string]model.Selection{"prediction": {PipelineId: pipelineId, OperatorId: operatorId}}) {
		t.Errorf("the selections of the caller are not changed: %+v", selections)
	}
	return c
}

// logRecords are the JSON log records in the buffer, without time
func logRecords(t *testing.T, logs *bytes.Buffer) []map[string]any {
	t.Helper()
	var result []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		record := map[string]any{}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		delete(record, "time")
		result = append(result, record)
	}
	return result
}

const unreadableP9 = "validation failed: prediction: pipeline p9 does not exist or the owner of the deployment may not read it"

func TestDescribeFilterIdsReadsACorrectPairOnce(t *testing.T) {
	for _, handling := range []string{"reject", "correct"} {
		c := describeFilterIds(t, handling, "p1", "o1", true)
		if c.err != nil || len(c.result) != 1 || c.result[0].PipelineId != "p1" || c.result[0].OperatorId != "o1" {
			t.Fatalf("%v: %+v %v", handling, c.result, c.err)
		}
		if lookups := c.pipelines.lookups(); !reflect.DeepEqual(lookups, []string{"Bearer alice p1"}) {
			t.Errorf("%v: one lookup, as before: %v", handling, lookups)
		}
		if c.described["prediction"] != (model.Selection{PipelineId: "p1", OperatorId: "o1"}) || c.logs.Len() != 0 {
			t.Errorf("%v: %+v %s", handling, c.described, c.logs)
		}
	}
}

func TestDescribeFilterIdsRejectsASwappedPairWithTheExpectedOrder(t *testing.T) {
	c := describeFilterIds(t, "reject", "o1", "p1", true)
	e := model.AsError(c.err)
	expected := `filter_ids "o1:p1" looks like "<operator id>:<pipeline id>"; a generic event source expects "<pipeline id>:<operator id>"`
	if c.err == nil || e.Kind != model.KindBadRequest || e.Error() != expected || c.result != nil {
		t.Fatalf("a bad request naming the expected order: %#v %+v", e, c.result)
	}
	if lookups := c.pipelines.lookups(); !reflect.DeepEqual(lookups, []string{"Bearer alice o1", "Bearer alice p1"}) {
		t.Errorf("the describer reads the first part, the check the second, both with the token of the owner: %v", lookups)
	}
	records := logRecords(t, c.logs)
	want := []map[string]any{{"level": "WARN", "msg": "swapped filter_ids of a generic event source", "filter_ids": "o1:p1", "handling": "reject",
		"deployment_id": "dep", "element_id": "prediction"}}
	if !reflect.DeepEqual(records, want) {
		t.Errorf("one warning with the received value and the handling, no token: %v", records)
	}
}

func TestDescribeFilterIdsCorrectsASwappedPairAndDescribesItAgain(t *testing.T) {
	c := describeFilterIds(t, "correct", "o1", "p1", true)
	if c.err != nil || len(c.result) != 1 || c.result[0].PipelineId != "p1" || c.result[0].OperatorId != "o1" || c.result[0].Topic != analyticsTopic {
		t.Fatalf("%+v %v", c.result, c.err)
	}
	if c.described["prediction"] != (model.Selection{PipelineId: "p1", OperatorId: "o1"}) {
		t.Errorf("the corrected selection is returned for storing: %+v", c.described)
	}
	if lookups := c.pipelines.lookups(); !reflect.DeepEqual(lookups, []string{"Bearer alice o1", "Bearer alice p1", "Bearer alice p1"}) {
		t.Errorf("describe, check, describe again: %v", lookups)
	}
	records := logRecords(t, c.logs)
	want := []map[string]any{{"level": "WARN", "msg": "swapped filter_ids of a generic event source", "filter_ids": "o1:p1", "handling": "correct",
		"corrected_filter_ids": "p1:o1", "deployment_id": "dep", "element_id": "prediction"}}
	if !reflect.DeepEqual(records, want) {
		t.Errorf("one warning with the received and the corrected value: %v", records)
	}
}

// A pair that is neither right nor swapped keeps the error of the describer.
func TestDescribeFilterIdsKeepsTheErrorOfAPairThatIsNotSwapped(t *testing.T) {
	for _, handling := range []string{"reject", "correct"} {
		c := describeFilterIds(t, handling, "p9", "o9", true)
		if c.err == nil || c.err.Error() != unreadableP9 || model.AsError(c.err).Kind != model.KindValidation {
			t.Errorf("%v: %v", handling, c.err)
		}
		if lookups := c.pipelines.lookups(); !reflect.DeepEqual(lookups, []string{"Bearer alice p9", "Bearer alice o9"}) || c.logs.Len() != 0 {
			t.Errorf("%v: %v %s", handling, lookups, c.logs)
		}
	}
}

// A failed check is no swap: the error of the describer stays, with a warning.
func TestDescribeFilterIdsKeepsTheErrorOfTheDescriberWhenTheCheckFails(t *testing.T) {
	c := describeFilterIds(t, "correct", "p9", "broken", true)
	if c.err == nil || c.err.Error() != unreadableP9 {
		t.Fatalf("%v", c.err)
	}
	records := logRecords(t, c.logs)
	if len(records) != 1 || records[0]["level"] != "WARN" || records[0]["msg"] != "unable to check filter_ids of a generic event source for swapped parts" ||
		records[0]["filter_ids"] != "p9:broken" || !strings.Contains(records[0]["error"].(string), "500") {
		t.Errorf("%v", records)
	}
}

// A selection that did not come from filter_ids, and a describer without the check, fail as
// before, after one lookup.
func TestDescribeFilterIdsChecksOnlyMarkedElementsWithTheCheckConfigured(t *testing.T) {
	for name, c := range map[string]filterIdCase{
		"not from filter_ids": describeFilterIds(t, "correct", "o1", "p1", false),
		"check not set":       describeFilterIds(t, "", "o1", "p1", true),
	} {
		if c.err == nil || !strings.Contains(c.err.Error(), "pipeline o1 does not exist") {
			t.Errorf("%v: %v", name, c.err)
		}
		if lookups := c.pipelines.lookups(); !reflect.DeepEqual(lookups, []string{"Bearer alice o1"}) {
			t.Errorf("%v: %v", name, lookups)
		}
	}
}

// ids are the pipeline ids of the lookups, without token
func (this *filterIdPipelines) ids() []string {
	var result []string
	for _, lookup := range this.lookups() {
		result = append(result, lookup[strings.LastIndex(lookup, " ")+1:])
	}
	return result
}

// The module process_deployment marks an event on filter_ids and deploys through the controller:
// a correct pair is read once, a swapped one is stored corrected, and a maintenance procedure that
// deploys the same swapped pair again changes nothing (SNRGY-2174).
func TestDeploymentOfMarkedFilterIdsStoresTheCorrectedPair(t *testing.T) {
	pipelines := newFilterIdPipelines(t)
	e := newEnvWith(t, func(config *configuration.Config) {
		config.AnalyticsPipelineUrl = pipelines.url
		config.SwappedFilterIdHandling = configuration.SwappedFilterIdCorrect
	})
	c := e.srv.Controller
	input := func(pipelineId string, operatorId string) model.DeploymentInput {
		return model.DeploymentInput{Xml: analyticsProcess(), UpdateStrategy: model.UpdateRestart, FilterIdElements: []string{"prediction"},
			Selections: map[string]model.Selection{"prediction": {PipelineId: pipelineId, OperatorId: operatorId}}}
	}
	if _, err := c.PutDeployment(ctx, alice, "processes", "correct", input("p1", "o1")); err != nil {
		t.Fatal(err)
	}
	if ids := pipelines.ids(); !reflect.DeepEqual(ids, []string{"p1"}) {
		t.Errorf("a correct pair is read once: %v", ids)
	}
	if _, err := c.PutDeployment(ctx, alice, "processes", "swapped", input("o1", "p1")); err != nil {
		t.Fatal(err)
	}
	version, err := c.GetDeploymentVersion(ctx, alice, "processes", "swapped", 1)
	if err != nil || version.Selections["prediction"] != (model.Selection{PipelineId: "p1", OperatorId: "o1"}) {
		t.Fatalf("the corrected pair is stored: %+v %v", version.Selections, err)
	}
	d, err := c.PutDeployment(ctx, alice, "processes", "swapped", input("o1", "p1"))
	if err != nil || d.Version != 1 {
		t.Errorf("the same swapped pair again is no change: %v %v", d.Version, err)
	}
}
