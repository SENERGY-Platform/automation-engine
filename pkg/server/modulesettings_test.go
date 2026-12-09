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

package server

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/modules"
	"github.com/SENERGY-Platform/automation-engine/pkg/mqtt"
	"github.com/SENERGY-Platform/automation-engine/pkg/store/storetest"
)

// device groups of the task type device_repository go to DEVICE_REPOSITORY_URL in the cloud,
// never to the device-manager of a gateway
func TestDeviceGroupsGoToTheDeviceRepositoryOfTheCloud(t *testing.T) {
	config := configuration.Default()
	config.DeviceRepositoryUrl = "http://api.device-repository:8080"
	config.GatewayDeviceManagerUrl = "http://device-manager:8080"
	if got := moduleSettings(config, nil, nil).DeviceRepositoryUrl; got != config.DeviceRepositoryUrl {
		t.Fatalf("cloud: %q", got)
	}
	config.Mode = "fog"
	if got := moduleSettings(config, nil, nil).DeviceRepositoryUrl; got != "" {
		t.Fatalf("the device-repository of a gateway is a read-only mirror: %q", got)
	}
}

// a gateway does not offer the task type device_repository, even with DEVICE_SELECTION_URL set
func TestGatewayHasNoDeviceGroupTaskType(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	config := configuration.Default()
	config.SqlitePath = storetest.MemoryDsn()
	config.Mode, config.MqttBroker = "fog", "memory"
	config.DeviceRepositoryUrl = "http://device-repo-mirror:8080"
	config.DeviceSelectionUrl = "http://device-selection:8080"
	config.GatewayDeviceManagerUrl = "http://device-manager:8080"
	srv, err := New(ctx, config, slog.New(slog.NewTextHandler(io.Discard, nil)), Dependencies{Broker: mqtt.NewMemory()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	if srv.Engine.TaskTypeAvailable(modules.TypeDeviceRepository) {
		t.Error("device_repository is available on a gateway")
	}
}
