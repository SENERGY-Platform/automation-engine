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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/events"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	devicerepository "github.com/SENERGY-Platform/device-repository/v3/lib/client"
	devicerepomodel "github.com/SENERGY-Platform/device-repository/v3/lib/model"
	"github.com/SENERGY-Platform/models/go/models"
)

// refusingRepo is fakeRepo with device groups and devices the owner may not read (403) or that
// are gone (404)
type refusingRepo struct {
	*fakeRepo
	status map[string]int
}

func (this *refusingRepo) ReadDevice(ctx context.Context, id string, token string, action devicerepomodel.AuthAction) (models.Device, error, int) {
	if code := this.status[id]; code != 0 {
		return models.Device{}, errors.New(http.StatusText(code)), code
	}
	return this.fakeRepo.ReadDevice(ctx, id, token, action)
}

func (this *refusingRepo) ReadDeviceGroup(ctx context.Context, id string, token string, filter bool) (models.DeviceGroup, error, int) {
	if code := this.status[id]; code != 0 {
		return models.DeviceGroup{}, errors.New(http.StatusText(code)), code
	}
	return this.fakeRepo.ReadDeviceGroup(ctx, id, token, filter)
}

// Described again after a change of rights, a device or device group the owner may no longer read
// or that is gone is left out, and the other events stay; a deploy stays strict and fails, and
// any other failure fails describing again as well (SNRGY-3936).
func TestDescribingAgainLeavesOutWhatTheOwnerMayNotRead(t *testing.T) {
	repo := &refusingRepo{fakeRepo: &fakeRepo{groups: map[string]models.DeviceGroup{"g": {Id: "g", DeviceIds: []string{"d1", "d2", "d3"}}}},
		status: map[string]int{"d2": http.StatusForbidden, "d3": http.StatusNotFound, "g-denied": http.StatusForbidden, "d-down": http.StatusBadGateway}}
	strict := events.NewDescriber(repo, time.Minute, tokens, fakeImports{}).WithConnectionTopic("device_log")
	again := strict.Again()
	process, _, err := bpmn.Parse(eventProcess())
	if err != nil {
		t.Fatal(err)
	}
	deployment := model.Deployment{Id: "dep", Namespace: "processes", Owner: "alice"}
	devices := func(result []model.EventDescription) (ids []string) {
		for _, d := range result {
			ids = append(ids, d.DeviceId)
		}
		return ids
	}
	cases := []struct {
		selection model.Selection
		expected  []string
	}{
		{model.Selection{DeviceGroupId: "g"}, []string{"d1"}},
		{model.Selection{DeviceId: "d2"}, nil},
		{model.Selection{DeviceGroupId: "g-denied"}, nil},
		{model.Selection{ConnectionDeviceId: "d2"}, nil},
	}
	for _, c := range cases {
		selections := map[string]model.Selection{"reading": c.selection}
		if _, _, err := strict.Describe(context.Background(), deployment, 1, process, selections); err == nil {
			t.Errorf("a deploy with %+v fails", c.selection)
		}
		result, groups, err := again.Describe(context.Background(), deployment, 1, process, selections)
		if err != nil || !slices.Equal(devices(result), c.expected) {
			t.Errorf("described again, %+v leaves out what the owner may not read: %v %v", c.selection, devices(result), err)
		}
		if c.selection.DeviceGroupId != "" && !slices.Equal(groups, []string{c.selection.DeviceGroupId}) {
			t.Errorf("the group stays among the groups, so that a regrant describes it again: %v", groups)
		}
	}
	if _, _, err = again.Describe(context.Background(), deployment, 1, process, map[string]model.Selection{"reading": {DeviceId: "d-down"}}); err == nil {
		t.Error("another failure fails describing again")
	}
}

// Described again, device groups and devices are read past the cache, which may still hold what
// the change replaced; device types stay cached (SNRGY-3936).
func TestDescribingAgainReadsDevicesPastTheCache(t *testing.T) {
	output := []models.Content{{ContentVariable: models.ContentVariable{Name: "value", FunctionId: measuring, AspectId: "air"}}}
	answers := map[string]any{
		"/devices/d1":      models.Device{Id: "d1", DeviceTypeId: "dt"},
		"/device-groups/g": models.DeviceGroup{Id: "g", DeviceIds: []string{"d1"}},
		"/device-types/dt": models.DeviceType{Id: "dt", Services: []models.Service{{Id: "s1", Interaction: models.EVENT, Outputs: output}}},
	}
	var mux sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.Lock()
		defer mux.Unlock()
		requests[r.URL.Path]++
		answer, ok := answers[r.URL.Path]
		if !ok {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer server.Close()
	client := devicerepository.NewClient(server.URL, devicerepository.Options{})
	describer := events.NewDescriber(client, time.Minute, auth.UnsignedTokens, nil)
	count := func(path string) int {
		mux.Lock()
		defer mux.Unlock()
		return requests[path]
	}
	for _, d := range []*events.Describer{describer, describer, describer.Again(), describer.Again()} {
		describe(t, d, eventWith(""), model.Selection{DeviceGroupId: "g"})
	}
	if groups, devices, deviceTypes := count("/device-groups/g"), count("/devices/d1"), count("/device-types/dt"); groups != 3 || devices != 3 || deviceTypes != 1 {
		t.Errorf("one cached read and one per description again of group and device, one of the device type: %v %v %v", groups, devices, deviceTypes)
	}
}
