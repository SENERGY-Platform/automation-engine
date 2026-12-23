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

package configuration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultIsValid(t *testing.T) {
	config := Default()
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}
	if config.Mode != "cloud" || config.Role != "engine" || !config.ModifiedDevices || config.MaxIoValuesPerUser == 0 {
		t.Fatalf("unexpected defaults %+v", config)
	}
}

func TestLoadReadsEnvironment(t *testing.T) {
	t.Setenv("ROLE", "event")
	t.Setenv("KAFKA_URL", "kafka:9092")
	config, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if config.Role != "event" || config.KafkaUrl != "kafka:9092" || len(config.Namespaces) != 2 {
		t.Fatalf("unexpected %+v", config)
	}
}

// device groups of smart services go to device-repository in the cloud; the device-manager of a
// gateway has a name of its own, the cloud has no device-manager (SNRGY-5151)
func TestDeviceRepositoryAndGatewayDeviceManagerFromEnvironment(t *testing.T) {
	t.Setenv("DEVICE_REPOSITORY_URL", "http://api.device-repository:8080")
	t.Setenv("AUTH_ENDPOINT", "http://keycloak:8080")
	t.Setenv("GATEWAY_DEVICE_MANAGER_URL", "http://device-manager:8080")
	config, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if config.DeviceRepositoryUrl != "http://api.device-repository:8080" || config.GatewayDeviceManagerUrl != "http://device-manager:8080" {
		t.Fatalf("unexpected %v, %v", config.DeviceRepositoryUrl, config.GatewayDeviceManagerUrl)
	}
	t.Setenv("GATEWAY_DEVICE_MANAGER_URL", "")
	t.Setenv("DEVICE_MANAGER_URL", "http://device-manager:8080")
	if config, err = Load(""); err != nil || config.GatewayDeviceManagerUrl != "" {
		t.Fatalf("DEVICE_MANAGER_URL is no longer read: %v, %v", config.GatewayDeviceManagerUrl, err)
	}
}

// the process module of the gateway sets both (SNRGY-5093); round robin, as the cloud has run
// it since the external-task-worker, and one place, as before the setting
func TestGroupSchedulerAndConcurrencyFromEnvironment(t *testing.T) {
	if config := Default(); config.GroupScheduler != "round_robin" || config.GroupConcurrency != 1 {
		t.Fatalf("unexpected defaults %v, %v", config.GroupScheduler, config.GroupConcurrency)
	}
	t.Setenv("GROUP_SCHEDULER", "round_robin")
	t.Setenv("GROUP_CONCURRENCY", "3")
	config, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if config.GroupScheduler != "round_robin" || config.GroupConcurrency != 3 {
		t.Fatalf("unexpected %v, %v", config.GroupScheduler, config.GroupConcurrency)
	}
	t.Setenv("GROUP_CONCURRENCY", "0")
	if _, err = Load(""); err == nil {
		t.Fatal("expected an error for 0")
	}
}

func TestValidateRejectsUnknownRole(t *testing.T) {
	config := Default()
	config.Role = "worker"
	if err := config.validate(); err == nil {
		t.Fatal("expected error")
	}
}

func TestValidatePprofPort(t *testing.T) {
	config := Default()
	if config.PprofPort != 0 {
		t.Fatal("pprof must be off by default")
	}
	for _, port := range []int{-1, 65536, config.ServerPort, config.InternalPort} {
		config.PprofPort = port
		if err := config.validate(); err == nil {
			t.Fatalf("expected error for pprof_port %v", port)
		}
	}
	config.PprofPort = 6060
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}
}

// The lock profiles are off by default and need the pprof port.
func TestValidatePprofLockProfiles(t *testing.T) {
	config := Default()
	if config.PprofMutexFraction != 0 || config.PprofBlockRate != 0 {
		t.Fatal("the lock profiles must be off by default")
	}
	config.PprofMutexFraction = 5
	if err := config.validate(); err == nil {
		t.Error("a mutex fraction without pprof_port is rejected")
	}
	config.PprofMutexFraction, config.PprofBlockRate = 0, 1000
	if err := config.validate(); err == nil {
		t.Error("a block rate without pprof_port is rejected")
	}
	config.PprofPort, config.PprofMutexFraction = 6060, -1
	if err := config.validate(); err == nil {
		t.Error("a negative fraction is rejected")
	}
	config.PprofMutexFraction = 5
	if err := config.validate(); err != nil {
		t.Error(err)
	}
}

func TestValidateEventCorrelationWorkers(t *testing.T) {
	config := Default()
	if config.EventCorrelationWorkers != 4 {
		t.Fatalf("default: %v", config.EventCorrelationWorkers)
	}
	config.EventCorrelationWorkers = 0
	if err := config.validate(); err == nil {
		t.Error("at least one worker")
	}
}

func TestValidateRejectsVerifyTokensWithoutCertUrl(t *testing.T) {
	config := Default()
	config.VerifyTokens = true
	if err := config.validate(); err == nil {
		t.Fatal("verifying every token needs the certificates of Keycloak")
	}
	config.KeycloakCertUrl = "http://keycloak:8080/auth/realms/master/protocol/openid-connect/certs"
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRejectsCorsOriginWithPath(t *testing.T) {
	for _, origin := range []string{"https://ui.example.org/", "ui.example.org", "https://ui.example.org/app"} {
		config := Default()
		config.CorsAllowedOrigins = "https://ok.example.org, " + origin
		if err := config.validate(); err == nil {
			t.Errorf("%v: expected error", origin)
		}
	}
}

func TestValidateAcceptsCorsOrigins(t *testing.T) {
	config := Default()
	config.CorsAllowedOrigins = "https://ui.example.org, http://localhost:4200,*"
	if err := config.validate(); err != nil {
		t.Fatal(err)
	}
	if origins := List(config.CorsAllowedOrigins); len(origins) != 3 || origins[1] != "http://localhost:4200" {
		t.Fatalf("got %q", origins)
	}
}

// Smart services may loop in their sequence flow like processes (decided 2026-10-22); a
// namespace that wants to forbid it sets forbid_cycles itself.
func TestDefaultNamespacesAllowLoops(t *testing.T) {
	for _, ns := range DefaultNamespaces() {
		if ns.ForbidCycles {
			t.Errorf("namespace %v forbids loops", ns.Name)
		}
	}
}

// The gateway module sets the HTTP policy of the gateway as comma separated lists (NS-04).
func TestLocalHttpPolicyFromEnvironment(t *testing.T) {
	t.Setenv("MODE", "fog")
	t.Setenv("MQTT_BROKER", "tcp://broker:1881")
	t.Setenv("HTTP_ENABLED", "true")
	t.Setenv("HTTP_ALLOW_HOSTS", "api.sunrise-sunset.org, *.example.org")
	t.Setenv("HTTP_ALLOW_NETWORKS", "192.168.0.0/16,10.0.0.0/8")
	t.Setenv("HTTP_ALLOW_PORTS", "80,443")
	config, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	policy, local, err := config.LocalHttpPolicy()
	if err != nil || !local {
		t.Fatalf("local %v, %v", local, err)
	}
	if !policy.Enabled || len(policy.AllowHosts) != 2 || policy.AllowHosts[1] != "*.example.org" || len(policy.AllowNetworks) != 2 || len(policy.AllowPorts) != 2 || policy.AllowPorts[1] != 443 {
		t.Fatalf("unexpected %+v", policy)
	}
	if policy.Timeout != "10s" || policy.MaxResponseBytes != 1<<20 {
		t.Fatalf("defaults missing: %+v", policy)
	}
}

func TestLocalHttpPolicyUnsetKeepsNamespaces(t *testing.T) {
	if _, local, err := Default().LocalHttpPolicy(); local || err != nil {
		t.Fatalf("local %v, %v", local, err)
	}
}

func TestValidateRejectsInvalidLocalHttpPolicy(t *testing.T) {
	for name, change := range map[string]func(*Config){
		"in the cloud":          func(c *Config) { c.HttpEnabled = "true" },
		"list without enabled":  func(c *Config) { c.Mode = "fog"; c.HttpAllowHosts = "example.org" },
		"no boolean":            func(c *Config) { c.Mode = "fog"; c.HttpEnabled = "yes please" },
		"invalid network":       func(c *Config) { c.Mode = "fog"; c.HttpEnabled = "true"; c.HttpAllowNetworks = "192.168.0.0" },
		"invalid port":          func(c *Config) { c.Mode = "fog"; c.HttpEnabled = "true"; c.HttpAllowPorts = "80,https" },
		"invalid timeout":       func(c *Config) { c.Mode = "fog"; c.HttpEnabled = "true"; c.HttpTimeout = "10" },
		"negative response cap": func(c *Config) { c.Mode = "fog"; c.HttpEnabled = "true"; c.HttpMaxResponseBytes = -1 },
	} {
		config := Default()
		config.MqttBroker = "tcp://broker:1881"
		change(&config)
		if err := config.validate(); err == nil {
			t.Errorf("%v: expected error", name)
		}
	}
}

func TestValidateAcceptsNetworkInfoUrlOnlyOnAGateway(t *testing.T) {
	config := Default()
	config.NetworkInfoUrl = "http://gateway:8080/api/network"
	if err := config.validate(); err == nil {
		t.Error("the cloud reads the owners of networks from device-repository (FOG-11)")
	}
	config.Mode, config.MqttBroker = "fog", "tcp://broker:1881"
	if err := config.validate(); err != nil {
		t.Errorf("a gateway reads the owner of its network from the cloud proxy: %v", err)
	}
}

// swapped filter_ids of a generic event source are rejected unless configured otherwise
// (SNRGY-2174)
func TestSwappedFilterIdHandlingDefaultsToReject(t *testing.T) {
	config, err := Load("")
	if err != nil || config.SwappedFilterIdHandling != SwappedFilterIdReject {
		t.Fatalf("%q %v", config.SwappedFilterIdHandling, err)
	}
	t.Setenv("SWAPPED_FILTER_ID_HANDLING", "correct")
	if config, err = Load(""); err != nil || config.SwappedFilterIdHandling != SwappedFilterIdCorrect {
		t.Fatalf("%q %v", config.SwappedFilterIdHandling, err)
	}
}

func TestLoadRejectsAnUnknownSwappedFilterIdHandling(t *testing.T) {
	t.Setenv("SWAPPED_FILTER_ID_HANDLING", "ignore")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "swapped_filter_id_handling") {
		t.Fatalf("expected a start error naming the option: %v", err)
	}
}

// an empty value, in the environment or in the file, is the default (SNRGY-2174)
func TestEmptySwappedFilterIdHandlingIsReject(t *testing.T) {
	t.Setenv("SWAPPED_FILTER_ID_HANDLING", "")
	config, err := Load("")
	if err != nil || config.SwappedFilterIdHandling != SwappedFilterIdReject {
		t.Fatalf("environment: %q %v", config.SwappedFilterIdHandling, err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err = os.WriteFile(path, []byte(`{"swapped_filter_id_handling": ""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if config, err = Load(path); err != nil || config.SwappedFilterIdHandling != SwappedFilterIdReject {
		t.Fatalf("file: %q %v", config.SwappedFilterIdHandling, err)
	}
}

// The access check runs nightly by default, at its cron in the timezone; off or empty switches it
// off, an invalid cron stops the start (SNRGY-3936).
func TestDependencyAccessCheckSchedule(t *testing.T) {
	config := Default()
	config.Timezone = "Europe/Berlin"
	schedule, err := config.DependencyAccessSchedule()
	if err != nil || schedule == nil {
		t.Fatalf("on by default: %v %v", schedule, err)
	}
	from := time.Date(2027, time.January, 14, 0, 0, 0, 0, time.UTC)
	if next := schedule.Next(from); !next.Equal(time.Date(2027, time.January, 14, 2, 0, 0, 0, time.UTC)) {
		t.Errorf("03:00 in Berlin, 02:00 UTC in January: %v", next)
	}
	for _, off := range []string{"off", "", " "} {
		config.DependencyAccessCheckSchedule = off
		if schedule, err := config.DependencyAccessSchedule(); err != nil || schedule != nil {
			t.Errorf("%q switches it off: %v %v", off, schedule, err)
		}
	}
	t.Setenv("DEPENDENCY_ACCESS_CHECK_SCHEDULE", "every night")
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "dependency_access_check_schedule") {
		t.Errorf("an invalid cron stops the start: %v", err)
	}
	t.Setenv("DEPENDENCY_ACCESS_CHECK_SCHEDULE", "@every 6h")
	if config, err := Load(""); err != nil || config.DependencyAccessCheckSchedule != "@every 6h" {
		t.Errorf("a descriptor: %+v %v", config.DependencyAccessCheckSchedule, err)
	}
}
