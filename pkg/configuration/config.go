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
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/timer"
	confighdl "github.com/SENERGY-Platform/go-service-base/config-hdl"
	"github.com/SENERGY-Platform/go-service-base/config-hdl/types"
	structlogger "github.com/SENERGY-Platform/go-service-base/struct-logger"
	"github.com/SENERGY-Platform/go-service-base/struct-logger/handlers"
	"github.com/robfig/cron/v3"
)

type Config struct {
	ServerPort int    `json:"server_port" env_var:"SERVER_PORT"`
	LogLevel   string `json:"log_level" env_var:"LOG_LEVEL"`

	// "postgres" or "sqlite"
	Database    string       `json:"database" env_var:"DATABASE"`
	PostgresDsn types.Secret `json:"postgres_dsn" env_var:"POSTGRES_DSN"`
	// open connections per process, 0 for no limit; behind PgBouncer in session mode every open
	// connection holds a server connection of the pool
	PostgresMaxConns int    `json:"postgres_max_conns" env_var:"POSTGRES_MAX_CONNS"`
	SqlitePath       string `json:"sqlite_path" env_var:"SQLITE_PATH"`

	// with a certificate URL, the live stream verifies token signatures, because its token may come
	// as first message and then does not pass Kong (DBG-08); other requests only with verify_tokens,
	// otherwise Kong has verified them (SEC-04)
	// e.g. https://<keycloak>/auth/realms/<realm>/protocol/openid-connect/certs
	KeycloakCertUrl string `json:"keycloak_cert_url" env_var:"KEYCLOAK_CERT_URL"`
	// verify the signatures of the tokens of all requests with keycloak_cert_url, not only those of
	// the live stream; callers that build unsigned tokens, as user-management does, are then refused
	VerifyTokens bool `json:"verify_tokens" env_var:"VERIFY_TOKENS"`

	// time zone for timers; empty uses the local zone of the process (TZ)
	Timezone string `json:"timezone" env_var:"TIMEZONE"`

	MaxTokens                 int    `json:"max_tokens" env_var:"MAX_TOKENS"`
	MaxVariableBytes          int    `json:"max_variable_bytes" env_var:"MAX_VARIABLE_BYTES"`
	MaxInstanceVariablesBytes int    `json:"max_instance_variables_bytes" env_var:"MAX_INSTANCE_VARIABLES_BYTES"`
	MaxActivities             int    `json:"max_activities" env_var:"MAX_ACTIVITIES"`
	MaxRuns                   int    `json:"max_runs" env_var:"MAX_RUNS"` // runs kept per instance with their incidents and element statistics (LONG-03)
	ScriptTimeout             string `json:"script_timeout" env_var:"SCRIPT_TIMEOUT"`
	// shortest timer duration of a model, as process-deployment had it; "0s" allows every one
	MinTimerDuration string `json:"min_timer_duration" env_var:"MIN_TIMER_DURATION"`
	TaskTimeout      string `json:"task_timeout" env_var:"TASK_TIMEOUT"`
	TaskRetries      int    `json:"task_retries" env_var:"TASK_RETRIES"`
	PollInterval     string `json:"poll_interval" env_var:"POLL_INTERVAL"`

	RetentionDefaultDays int `json:"retention_default_days" env_var:"RETENTION_DEFAULT_DAYS"`
	// 0: no global maximum
	RetentionMaxDays  int `json:"retention_max_days" env_var:"RETENTION_MAX_DAYS"`
	ModelVersionsKept int `json:"model_versions_kept" env_var:"MODEL_VERSIONS_KEPT"`

	// empty: no permissions-v2, only owners and admins have access
	PermissionsV2Url string `json:"permissions_v2_url" env_var:"PERMISSIONS_V2_URL"`
	// Keycloak base URL and client for internal calls with client credentials (SEC-03)
	AuthEndpoint     string       `json:"auth_endpoint" env_var:"AUTH_ENDPOINT"`
	AuthClientId     string       `json:"auth_client_id" env_var:"AUTH_CLIENT_ID"`
	AuthClientSecret types.Secret `json:"auth_client_secret" env_var:"AUTH_CLIENT_SECRET"`
	// PEM of one or more EC P-256 keys for the JWT authorization grant, which replaces the token
	// exchange for tokens of users; the first key signs. Empty keeps the token exchange.
	AuthAssertionKeys types.Secret `json:"auth_assertion_keys" env_var:"AUTH_ASSERTION_KEYS"`

	// empty disables the target (INC-02)
	NotifierUrl               string `json:"notifier_url" env_var:"NOTIFIER_URL"`
	DeveloperNotificationsUrl string `json:"developer_notifications_url" env_var:"DEVELOPER_NOTIFICATIONS_URL"`

	// internal port, not routed through Kong: Prometheus metrics (OPS-05) and the HTTP answers
	// of protocol handlers (POST /responses, POST /errors, TASK-05); 0 disables
	InternalPort int `json:"internal_port" env_var:"INTERNAL_PORT"`
	// net/http/pprof under /debug/pprof/ on 127.0.0.1 of this port, reachable only from inside the
	// pod, e.g. with kubectl port-forward; 0 disables
	PprofPort int `json:"pprof_port" env_var:"PPROF_PORT"`
	// with pprof_port: one of this many lock contentions is recorded in the profile "mutex"
	// (runtime.SetMutexProfileFraction); 0 records none. For measurements, not for steady operation.
	PprofMutexFraction int `json:"pprof_mutex_fraction" env_var:"PPROF_MUTEX_FRACTION"`
	// with pprof_port: a blocking event of at least this many nanoseconds is recorded in the
	// profile "block" (runtime.SetBlockProfileRate), 1 records every one; 0 records none
	PprofBlockRate int `json:"pprof_block_rate" env_var:"PPROF_BLOCK_RATE"`
	// running instances without element change for this long count as stalled (LONG-13)
	StalledAfter string `json:"stalled_after" env_var:"STALLED_AFTER"`
	// OTLP collector over gRPC for traces; empty selects the platform default of
	// gin-middleware/otelx, "off" disables tracing
	OtelEndpoint string `json:"otel_endpoint" env_var:"OTEL_ENDPOINT"`

	// api-docs-provider, e.g. http://api.swagger:5000: the cloud engine uploads docs/asyncapi.json on
	// start, as the other platform services do, for API Docs of the web-ui; empty uploads nothing
	ApiDocsProviderBaseUrl string `json:"api_docs_provider_base_url" env_var:"API_DOCS_PROVIDER_BASE_URL"`
	// services and options of the module task types of smart services (TASK-29)
	FlowEngineUrl string `json:"flow_engine_url" env_var:"FLOW_ENGINE_URL"`
	// analytics-flow-repo; flows used by deployments are checked for changes (SMS-15)
	FlowRepoUrl string `json:"flow_repo_url" env_var:"FLOW_REPO_URL"`
	// how often the resources deployments use are checked for changes; "off" or "0" switches it off
	ResourceCheckCycle             string `json:"resource_check_cycle" env_var:"RESOURCE_CHECK_CYCLE"`
	FlowParserUrl                  string `json:"flow_parser_url" env_var:"FLOW_PARSER_URL"`
	ServingServiceUrl              string `json:"serving_service_url" env_var:"SERVING_SERVICE_URL"`
	AnalyticsEnableMultiplePaths   bool   `json:"analytics_enable_multiple_paths" env_var:"ANALYTICS_ENABLE_MULTIPLE_PATHS"`
	AnalyticsDevicePathPrefix      string `json:"analytics_device_path_prefix" env_var:"ANALYTICS_DEVICE_PATH_PREFIX"`
	AnalyticsGroupPathPrefix       string `json:"analytics_group_path_prefix" env_var:"ANALYTICS_GROUP_PATH_PREFIX"`
	AnalyticsImportPathPrefix      string `json:"analytics_import_path_prefix" env_var:"ANALYTICS_IMPORT_PATH_PREFIX"`
	AnalyticsRemoveImportPathRoot  bool   `json:"analytics_remove_import_path_root" env_var:"ANALYTICS_REMOVE_IMPORT_PATH_ROOT"`
	DeviceGroupNamePrefix          string `json:"device_group_name_prefix" env_var:"DEVICE_GROUP_NAME_PREFIX"`
	DeviceGroupAttributeOrigin     string `json:"device_group_attribute_origin" env_var:"DEVICE_GROUP_ATTRIBUTE_ORIGIN"`
	InfoAdditionalModuleDataFields bool   `json:"info_additional_module_data_fields" env_var:"INFO_ADDITIONAL_MODULE_DATA_FIELDS"`
	// watcher task type (TASK-27): requests from models besides device criteria, and intervals
	AllowGenericWatchRequests bool   `json:"allow_generic_watch_requests" env_var:"ALLOW_GENERIC_WATCH_REQUESTS"`
	WatcherMinInterval        string `json:"watcher_min_interval" env_var:"WATCHER_MIN_INTERVAL"`
	WatcherDefaultInterval    string `json:"watcher_default_interval" env_var:"WATCHER_DEFAULT_INTERVAL"`
	// a watch of a device group is checked on announcements of device-repository and, in case
	// one was missed, after this time since its last check (SNRGY-5132)
	WatcherDeviceGroupRecheck string `json:"watcher_device_group_recheck" env_var:"WATCHER_DEVICE_GROUP_RECHECK"`
	// interval of the health checks of modules (SMS-11), and of the check that confirms or clears
	// a finding
	ModuleHealthCheckInterval   string `json:"module_health_check_interval" env_var:"MODULE_HEALTH_CHECK_INTERVAL"`
	ModuleHealthRecheckInterval string `json:"module_health_recheck_interval" env_var:"MODULE_HEALTH_RECHECK_INTERVAL"`
	// dependency lists of deployment versions (DEP-13, DEP-14): a device group or device is read
	// this long after the last message about it, so that a burst of messages is one read
	DependencyRefreshDelay string `json:"dependency_refresh_delay" env_var:"DEPENDENCY_REFRESH_DELAY"`
	// a 404 counts as deleted only when a read at least this much later still has it, and
	// defective entries are read again in this interval
	DependencyRecheckInterval string `json:"dependency_recheck_interval" env_var:"DEPENDENCY_RECHECK_INTERVAL"`
	// when the devices and device groups of every dependency list are read again with the rights
	// of the owners, also without a message, e.g. for rights lost through a Keycloak group, which
	// publishes nothing (SNRGY-3936): a cron of 5 fields (6 with seconds first) or a descriptor
	// such as @daily, in timezone; what it finds only marks. "off" or empty switches it off
	DependencyAccessCheckSchedule string `json:"dependency_access_check_schedule" env_var:"DEPENDENCY_ACCESS_CHECK_SCHEDULE"`
	// the owner of deployments that became defective or whose instances a defect ended gets one
	// notification listing all of them, replaced by a later change while it waits (SNRGY-3936)
	NotifyOwnerOnLostAccess bool `json:"notify_owner_on_lost_access" env_var:"NOTIFY_OWNER_ON_LOST_ACCESS"`
	// process_deployment and process_deployment_start of a process on a gateway complete once the
	// gateway has acknowledged the deployment or the start, so that the user can work with it
	// (SNRGY-5158): whether they wait unless the task input <type>.wait_for_gateway says otherwise,
	// for how long at most, and what then: "continue" completes the task as without waiting, with a
	// warning in the log, "fail" fails it with an incident
	WaitForGateway          bool   `json:"wait_for_gateway" env_var:"WAIT_FOR_GATEWAY"`
	WaitForGatewayTimeout   string `json:"wait_for_gateway_timeout" env_var:"WAIT_FOR_GATEWAY_TIMEOUT"`
	WaitForGatewayOnTimeout string `json:"wait_for_gateway_on_timeout" env_var:"WAIT_FOR_GATEWAY_ON_TIMEOUT"`

	// live debug streams per user and replica (DBG-10)
	MaxLiveConnectionsPerUser int `json:"max_live_connections_per_user" env_var:"MAX_LIVE_CONNECTIONS_PER_USER"`

	// CORS headers for browser applications that call the engine directly; in the platform Kong
	// sets them. Comma separated origins such as https://ui.example.org, "*" for every origin;
	// empty sets no CORS headers.
	CorsAllowedOrigins string `json:"cors_allowed_origins" env_var:"CORS_ALLOWED_ORIGINS"`
	// comma separated request headers a browser may send to an allowed origin
	CorsAllowedHeaders string `json:"cors_allowed_headers" env_var:"CORS_ALLOWED_HEADERS"`

	// Kafka for device commands, their answers and cache invalidation; empty disables Kafka
	KafkaUrl           string `json:"kafka_url" env_var:"KAFKA_URL"`
	KafkaConsumerGroup string `json:"kafka_consumer_group" env_var:"KAFKA_CONSUMER_GROUP"`
	ResponseTopic      string `json:"response_topic" env_var:"RESPONSE_TOPIC"`
	ErrorTopic         string `json:"error_topic" env_var:"ERROR_TOPIC"`
	// written into each command; the handlers answer there
	MetadataResponseTo string `json:"metadata_response_to" env_var:"METADATA_RESPONSE_TO"`
	MetadataErrorTo    string `json:"metadata_error_to" env_var:"METADATA_ERROR_TO"`
	// any message on these topics clears the device cache; devices and device groups clear their entry
	CacheInvalidationAllTopics []string `json:"cache_invalidation_all_topics" env_var:"CACHE_INVALIDATION_ALL_TOPICS"`
	DeviceTopic                string   `json:"device_topic" env_var:"DEVICE_TOPIC"`
	DeviceGroupTopic           string   `json:"device_group_topic" env_var:"DEVICE_GROUP_TOPIC"`

	// device commands are available when device-repository and marshaller are configured (TASK-01);
	// in the cloud the task type device_repository writes its device groups there (TASK-25)
	DeviceRepositoryUrl string `json:"device_repository_url" env_var:"DEVICE_REPOSITORY_URL"`
	MarshallerUrl       string `json:"marshaller_url" env_var:"MARSHALLER_URL"`
	// empty: services that only send events cannot be read (TASK-08)
	TimescaleWrapperUrl string `json:"timescale_wrapper_url" env_var:"TIMESCALE_WRAPPER_URL"`
	DeviceSelectionUrl  string `json:"device_selection_url" env_var:"DEVICE_SELECTION_URL"`
	ImportDeployUrl     string `json:"import_deploy_url" env_var:"IMPORT_DEPLOY_URL"`
	// what device-selection offers in deploy dialogs, as in process-deployment (DEP-01)
	DeviceGroupsForTasks  bool `json:"device_groups_for_tasks" env_var:"DEVICE_GROUPS_FOR_TASKS"`
	DeviceGroupsForEvents bool `json:"device_groups_for_events" env_var:"DEVICE_GROUPS_FOR_EVENTS"`
	ImportsForEvents      bool `json:"imports_for_events" env_var:"IMPORTS_FOR_EVENTS"`
	ModifiedDevices       bool `json:"modified_devices" env_var:"MODIFIED_DEVICES"`
	// parallel, sequential or round_robin for device groups (TASK-06)
	GroupScheduler     string `json:"group_scheduler" env_var:"GROUP_SCHEDULER"`
	DeviceCacheTimeout string `json:"device_cache_timeout" env_var:"DEVICE_CACHE_TIMEOUT"`
	// sub-tasks of a sequential or round robin group with an open try at the same time; the
	// element overrides it with senergy:groupConcurrency (SNRGY-5093)
	GroupConcurrency int `json:"group_concurrency" env_var:"GROUP_CONCURRENCY"`

	// engine or event: the event role evaluates device data and correlates events (section 10)
	Role string `json:"role" env_var:"ROLE"`
	// consumer group of event workers, which share the device data topics
	EventConsumerGroup string `json:"event_consumer_group" env_var:"EVENT_CONSUMER_GROUP"`
	// deployments whose waiting instances the event role correlates with a message at the same
	// time; each holds a database connection. 1 correlates one after the other.
	EventCorrelationWorkers int    `json:"event_correlation_workers" env_var:"EVENT_CORRELATION_WORKERS"`
	ImportRepositoryUrl     string `json:"import_repository_url" env_var:"IMPORT_REPOSITORY_URL"`
	// analytics-pipeline, e.g. http://pipeline.analytics:8000: events can wait for the output of an
	// operator of a pipeline (SNRGY-5113); empty rejects such events at deploy
	AnalyticsPipelineUrl string `json:"analytics_pipeline_url" env_var:"ANALYTICS_PIPELINE_URL"`
	// filter_ids "<operator id>:<pipeline id>" of a generic event source, the order of the pipeline
	// request of analytics-flow-engine instead of "<pipeline id>:<operator id>": reject or correct
	// (SNRGY-2174); empty is reject. Checked at deploy when analytics_pipeline_url cannot read the
	// first part as pipeline; without the url not at all.
	SwappedFilterIdHandling string `json:"swapped_filter_id_handling" env_var:"SWAPPED_FILTER_ID_HANDLING"`
	// the topic of platform-connector with the connection state of devices (compacted, keyed by
	// device id), which events of the kind device connection read in the cloud (SNRGY-5151)
	DeviceLogTopic string `json:"device_log_topic" env_var:"DEVICE_LOG_TOPIC"`
	// user deletions published by user-management, the fallback for users deleted outside of it (SEC-14)
	UserTopic string `json:"user_topic" env_var:"USER_TOPIC"`
	// permissions-v2 publishes rights changes of the engine topics here; the engine restores
	// the owner's administrate right (SEC-10); empty disables
	PermissionsKafkaTopic string `json:"permissions_kafka_topic" env_var:"PERMISSIONS_KAFKA_TOPIC"`
	// directory of the crash brake, which stops a script that ended the process with a fatal error
	// instead of running it again after the restart (EXPR-03); it has to survive a container
	// restart, e.g. an emptyDir or the volume of a gateway. Empty disables the brake.
	ScriptCrashDir string `json:"script_crash_dir" env_var:"SCRIPT_CRASH_DIR"`
	// how the blocklist compares scripts (EXPR-03): text, the text without // comments, or tree,
	// the syntax tree, which matches any formatting at the cost of a parse per script
	ScriptFingerprint string `json:"script_fingerprint" env_var:"SCRIPT_FINGERPRINT"`

	// cloud or fog; selects the http policy of the namespaces (NS-04) and, in fog, the services
	// of the gateway (FOG-01)
	Mode string `json:"mode" env_var:"MODE"`
	// fog: the broker of the gateway for commands and device events, e.g. tcp://broker:1881
	MqttBroker   string       `json:"mqtt_broker" env_var:"MQTT_BROKER"`
	MqttClientId string       `json:"mqtt_client_id" env_var:"MQTT_CLIENT_ID"`
	MqttUser     string       `json:"mqtt_user" env_var:"MQTT_USER"`
	MqttPassword types.Secret `json:"mqtt_password" env_var:"MQTT_PASSWORD"`
	// fog: mgw-last-value, the last values of event services
	LastValueUrl string `json:"last_value_url" env_var:"LAST_VALUE_URL"`
	// fog: the device-manager of the gateway, e.g. http://device-manager:8080: the connection state
	// of devices at start and for the task device_connection (SNRGY-5151); empty makes that task
	// fail and the first message of each device count as a change. The cloud ignores it.
	GatewayDeviceManagerUrl string `json:"gateway_device_manager_url" env_var:"GATEWAY_DEVICE_MANAGER_URL"`
	// fog: the prefix of the command ids of this engine on the broker of the gateway
	LocalCommandPrefix string `json:"local_command_prefix" env_var:"LOCAL_COMMAND_PREFIX"`
	// fog: concepts for commands before payload version 3 are refreshed at this interval
	ConceptRefreshInterval string `json:"concept_refresh_interval" env_var:"CONCEPT_REFRESH_INTERVAL"`
	// cloud: the broker the gateways reach through mgw-device-cloud-connector; empty disables
	// deployments to gateways (SYNC-04). Replicas share the messages of the gateways in a group.
	SyncMqttBroker   string       `json:"sync_mqtt_broker" env_var:"SYNC_MQTT_BROKER"`
	SyncMqttClientId string       `json:"sync_mqtt_client_id" env_var:"SYNC_MQTT_CLIENT_ID"`
	SyncMqttUser     string       `json:"sync_mqtt_user" env_var:"SYNC_MQTT_USER"`
	SyncMqttPassword types.Secret `json:"sync_mqtt_password" env_var:"SYNC_MQTT_PASSWORD"`
	SyncShareGroup   string       `json:"sync_share_group" env_var:"SYNC_SHARE_GROUP"`
	// unacknowledged desired state goes again after this time (SYNC-08)
	SyncResendAfter string `json:"sync_resend_after" env_var:"SYNC_RESEND_AFTER"`
	// a gateway without status since this time counts as offline
	SyncOfflineAfter string `json:"sync_offline_after" env_var:"SYNC_OFFLINE_AFTER"`
	// how long a read of the history of a gateway waits for its answer (DBG-15)
	SyncCallTimeout string `json:"sync_call_timeout" env_var:"SYNC_CALL_TIMEOUT"`
	// data of a gateway without contact since this time is removed (SYNC-07)
	NetworkCleanupMaxAge string `json:"network_cleanup_max_age" env_var:"NETWORK_CLEANUP_MAX_AGE"`
	// protocol versions of gateways before the own one the cloud serves (SYNC-11)
	SyncProtocolWindow int `json:"sync_protocol_window" env_var:"SYNC_PROTOCOL_WINDOW"`
	// upper bound of the database, in bytes or with a unit such as "1GiB"; 0 is unlimited, in fog
	// 1 GiB, negative unlimited (LONG-07)
	StorageBudget ByteSize `json:"storage_budget" env_var:"STORAGE_BUDGET"`
	// fog: the Postgres of process-io-worker of the old process module; its values are taken
	// over once at the first start (MIG-06)
	LegacyIoPostgres types.Secret `json:"legacy_io_postgres" env_var:"LEGACY_IO_POSTGRES"`
	// fog: the owner of the taken over values; empty keeps the users of process-io
	LegacyIoOwner string `json:"legacy_io_owner" env_var:"LEGACY_IO_OWNER"`
	// fog: the network of the gateway at the cert-manager of the cloud proxy, e.g.
	// http://{gateway}:8080/api/network; its user_id owns the deployments and instances of the
	// gateway (FOG-11). Empty keeps the owners the cloud sends.
	NetworkInfoUrl string `json:"network_info_url" env_var:"NETWORK_INFO_URL"`
	// fog: the HTTP policy of this gateway (NS-04), set by the gateway module so that its owner
	// decides what processes may call. With HTTP_ENABLED set it replaces the fog policy of every
	// namespace that came from the cloud; unset, the namespaces decide. Lists are comma
	// separated; without allow lists, every target no deny list names is allowed.
	HttpEnabled          string `json:"http_enabled" env_var:"HTTP_ENABLED"`
	HttpAllowHosts       string `json:"http_allow_hosts" env_var:"HTTP_ALLOW_HOSTS"`
	HttpDenyHosts        string `json:"http_deny_hosts" env_var:"HTTP_DENY_HOSTS"`
	HttpAllowNetworks    string `json:"http_allow_networks" env_var:"HTTP_ALLOW_NETWORKS"`
	HttpDenyNetworks     string `json:"http_deny_networks" env_var:"HTTP_DENY_NETWORKS"`
	HttpAllowPorts       string `json:"http_allow_ports" env_var:"HTTP_ALLOW_PORTS"`
	HttpTimeout          string `json:"http_timeout" env_var:"HTTP_TIMEOUT"`
	HttpMaxResponseBytes int    `json:"http_max_response_bytes" env_var:"HTTP_MAX_RESPONSE_BYTES"`
	// limits of the process-io store per user (LONG-11)
	MaxIoValuesPerUser int `json:"max_io_values_per_user" env_var:"MAX_IO_VALUES_PER_USER"`
	MaxIoValueBytes    int `json:"max_io_value_bytes" env_var:"MAX_IO_VALUE_BYTES"`

	// seeds namespaces that do not exist yet; afterwards the admin API manages them (NS-02)
	Namespaces []model.Namespace `json:"namespaces" env_var:"NAMESPACES"`
}

func Default() Config {
	return Config{
		ServerPort:                 8080,
		LogLevel:                   "info",
		Database:                   "sqlite",
		SqlitePath:                 "automation-engine.db",
		MaxTokens:                  100,
		MaxVariableBytes:           1 << 20,
		MaxInstanceVariablesBytes:  4 << 20,
		MaxActivities:              10000,
		MaxRuns:                    100,
		ScriptTimeout:              "2s",
		ScriptFingerprint:          "text",
		MinTimerDuration:           "5s",
		TaskTimeout:                "2m",
		TaskRetries:                0,
		PollInterval:               "1s",
		RetentionDefaultDays:       7,
		ModelVersionsKept:          50,
		InternalPort:               8081,
		KafkaConsumerGroup:         "automation-engine",
		ResponseTopic:              "response",
		ErrorTopic:                 "errors",
		MetadataResponseTo:         "response",
		MetadataErrorTo:            "errors",
		CacheInvalidationAllTopics: []string{"device-types", "protocols"},
		DeviceTopic:                "devices",
		DeviceGroupTopic:           "device-groups",
		DeviceLogTopic:             "device_log",
		GroupScheduler:             "round_robin",
		GroupConcurrency:           1,
		DeviceCacheTimeout:         "1m",
		StalledAfter:               "24h",
		ModifiedDevices:            true,
		Mode:                       "cloud",
		MqttClientId:               "automation-engine",
		LocalCommandPrefix:         "automation-engine-",
		ConceptRefreshInterval:     "1h",
		SyncShareGroup:             "automation-engine",
		SyncResendAfter:            "1m",
		SyncOfflineAfter:           "15m",
		SyncCallTimeout:            "10s",
		NetworkCleanupMaxAge:       "730h",
		SyncProtocolWindow:         1,
		Role:                       "engine",
		EventConsumerGroup:         "automation-engine-events",
		EventCorrelationWorkers:    4,
		UserTopic:                  "user",
		MaxIoValuesPerUser:         10000,
		MaxIoValueBytes:            256 << 10,
		MaxLiveConnectionsPerUser:  5,
		CorsAllowedHeaders:         "Authorization, Content-Type",
		// the values of the former module workers
		AnalyticsDevicePathPrefix:      "value.",
		AnalyticsGroupPathPrefix:       "value.",
		DeviceGroupNamePrefix:          "smart-service generated: ",
		DeviceGroupAttributeOrigin:     "smart-service",
		InfoAdditionalModuleDataFields: true,
		ModuleHealthCheckInterval:      "1h",
		WaitForGateway:                 true,
		WaitForGatewayTimeout:          "10m",
		WaitForGatewayOnTimeout:        WaitForGatewayContinue,
		SwappedFilterIdHandling:        SwappedFilterIdReject,
		ModuleHealthRecheckInterval:    "5m",
		ResourceCheckCycle:             "1h",
		DependencyRefreshDelay:         "2s",
		DependencyRecheckInterval:      "10m",
		DependencyAccessCheckSchedule:  "0 3 * * *",
		NotifyOwnerOnLostAccess:        true,
		WatcherMinInterval:             "1m",
		WatcherDefaultInterval:         "1h",
		WatcherDeviceGroupRecheck:      "24h",
		Namespaces:                     DefaultNamespaces(),
	}
}

// DefaultNamespaces reproduce today's behavior of processes and smart services (NS-02, NS-03,
// NS-05, NS-06): process models are shareable, deployments and instances of processes belong to
// their owner; smart service designs belong to their owner, releases and instances are shareable.
func DefaultNamespaces() []model.Namespace {
	return []model.Namespace{
		{
			Name:             "processes",
			Description:      "processes",
			TaskTypes:        model.ListRule{Allow: []string{"device_command", "device_connection", "process_io", "notification", "http"}},
			DeviceSelection:  model.DeviceSelection{AtDeploy: true},
			Models:           model.LevelSettings{Shareable: true},
			IncidentHandling: model.IncidentHandling{Restart: false, Notify: true},
			// in the cloud a user process must not reach services of the cluster; on a gateway it
			// may call devices in the local network (BPMN-10)
			Http: model.HttpSettings{
				Cloud: model.HttpPolicy{Enabled: false},
				Fog:   model.HttpPolicy{Enabled: true, AllowNetworks: []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "fe80::/10"}},
			},
		},
		{
			Name:                 "smart-services",
			Description:          "smart services",
			TaskTypes:            model.ListRule{Allow: []string{"info", "import", "export", "analytics", "device_repository", "watcher", "process_deployment", "process_deployment_start"}},
			Elements:             model.ListRule{Deny: []string{"startEvent:timer"}},
			DeviceSelection:      model.DeviceSelection{AtStart: true},
			ReferencedNamespaces: []string{"processes"},
			Deployments:          model.LevelSettings{Shareable: true},
			Instances:            model.LevelSettings{Shareable: true},
			IncidentHandling:     model.IncidentHandling{Restart: false, Notify: true},
			// every new run removes the modules of the last one; loops within a run are allowed,
			// as existing designs use them (decided 2026-10-22), forbid_cycles makes it stricter
			MessageStartsAreProcedures: true,
			JsonStringParameters:       true,
			// smart services run on the platform only; the processes they deploy may go to gateways
			CloudOnly: true,
			// versions of smart service designs are releases, which users delete themselves
			KeepVersions: true,
		},
	}
}

// Load reads the JSON file at path (optional) and then environment variables.
func Load(path string) (Config, error) {
	config := Default()
	if path != "" {
		if _, err := os.Stat(path); err != nil {
			path = ""
		}
	}
	err := confighdl.Load(&config, nil, []confighdl.EnvTypeParser{types.SecretEnvTypeParser, ByteSizeEnvTypeParser}, nil, path)
	if err != nil {
		return config, err
	}
	if config.Mode == "fog" && config.StorageBudget == 0 {
		config.StorageBudget = DefaultGatewayStorageBudget
	}
	if config.SwappedFilterIdHandling == "" {
		// an empty value in the file or the environment is the default
		config.SwappedFilterIdHandling = SwappedFilterIdReject
	}
	return config, config.validate()
}

// What a process task does when the gateway has not acknowledged within wait_for_gateway_timeout.
const (
	WaitForGatewayContinue = "continue"
	WaitForGatewayFail     = "fail"
)

// What a deployment does with swapped filter_ids of a generic event source (SNRGY-2174).
const (
	SwappedFilterIdReject  = "reject"
	SwappedFilterIdCorrect = "correct"
)

// DefaultGatewayStorageBudget bounds the database on a gateway unless storage_budget is set;
// a negative budget is unlimited (LONG-07).
const DefaultGatewayStorageBudget = 1 << 30

func (this Config) validate() error {
	if _, err := this.DependencyAccessSchedule(); err != nil {
		return err
	}
	for _, d := range []string{this.ScriptTimeout, this.MinTimerDuration, this.TaskTimeout, this.PollInterval, this.StalledAfter, this.ConceptRefreshInterval, this.SyncResendAfter, this.SyncOfflineAfter, this.SyncCallTimeout, this.NetworkCleanupMaxAge, this.WaitForGatewayTimeout} {
		if _, err := time.ParseDuration(d); err != nil {
			return fmt.Errorf("invalid duration %q: %w", d, err)
		}
	}
	if this.WaitForGatewayOnTimeout != WaitForGatewayContinue && this.WaitForGatewayOnTimeout != WaitForGatewayFail {
		return fmt.Errorf("wait_for_gateway_on_timeout must be %q or %q, not %q", WaitForGatewayContinue, WaitForGatewayFail, this.WaitForGatewayOnTimeout)
	}
	if this.SwappedFilterIdHandling != SwappedFilterIdReject && this.SwappedFilterIdHandling != SwappedFilterIdCorrect {
		return fmt.Errorf("swapped_filter_id_handling must be %q or %q, not %q", SwappedFilterIdReject, SwappedFilterIdCorrect, this.SwappedFilterIdHandling)
	}
	if Duration(this.WaitForGatewayTimeout) <= 0 {
		return fmt.Errorf("wait_for_gateway_timeout must be positive")
	}
	if this.PprofPort < 0 || this.PprofPort > 65535 {
		return fmt.Errorf("pprof_port must be between 0 and 65535")
	}
	if this.PprofPort != 0 && (this.PprofPort == this.ServerPort || this.PprofPort == this.InternalPort) {
		return fmt.Errorf("pprof_port must differ from server_port and internal_port")
	}
	if this.PprofMutexFraction < 0 || this.PprofBlockRate < 0 {
		return fmt.Errorf("pprof_mutex_fraction and pprof_block_rate must not be negative")
	}
	if this.PprofPort == 0 && (this.PprofMutexFraction > 0 || this.PprofBlockRate > 0) {
		return fmt.Errorf("pprof_mutex_fraction and pprof_block_rate need pprof_port")
	}
	if this.EventCorrelationWorkers < 1 {
		return fmt.Errorf("event_correlation_workers must be at least 1")
	}
	if this.Database != "postgres" && this.Database != "sqlite" {
		return fmt.Errorf("database must be postgres or sqlite, got %q", this.Database)
	}
	if this.Role != "engine" && this.Role != "event" {
		return fmt.Errorf("role must be engine or event")
	}
	if this.Mode != "cloud" && this.Mode != "fog" {
		return fmt.Errorf("mode must be cloud or fog")
	}
	if this.ScriptFingerprint != "text" && this.ScriptFingerprint != "tree" {
		return fmt.Errorf("script_fingerprint must be text or tree, got %q", this.ScriptFingerprint)
	}
	switch this.GroupScheduler {
	case "parallel", "sequential", "round_robin":
	default:
		return fmt.Errorf("group_scheduler must be parallel, sequential or round_robin")
	}
	if this.GroupConcurrency < 1 {
		return fmt.Errorf("group_concurrency must be at least 1")
	}
	if this.Mode == "fog" && this.SyncMqttBroker != "" {
		return fmt.Errorf("sync_mqtt_broker is for the cloud; a gateway reaches the cloud through its own broker")
	}
	if this.Mode != "fog" && this.NetworkInfoUrl != "" {
		return fmt.Errorf("network_info_url is for a gateway; the cloud reads the owners of networks from device-repository")
	}
	if this.Mode == "fog" && this.MqttBroker == "" {
		return fmt.Errorf("mode fog needs mqtt_broker, the broker of the gateway")
	}
	if this.Mode == "fog" && this.LocalCommandPrefix == "" {
		return fmt.Errorf("mode fog needs local_command_prefix")
	}
	// the device-repository mirror of a gateway needs no token
	if this.DeviceRepositoryUrl != "" && this.AuthEndpoint == "" && this.Mode != "fog" {
		return fmt.Errorf("device commands need auth_endpoint for token exchange")
	}
	if this.VerifyTokens && this.KeycloakCertUrl == "" {
		return fmt.Errorf("verify_tokens needs keycloak_cert_url")
	}
	if this.PermissionsV2Url != "" && (this.AuthEndpoint == "" || this.AuthClientId == "") {
		return fmt.Errorf("permissions_v2_url needs auth_endpoint and auth_client_id for internal calls")
	}
	for _, origin := range List(this.CorsAllowedOrigins) {
		// an origin with a path or a trailing slash never equals the Origin header of a browser
		if u, err := url.Parse(origin); origin != "*" && (err != nil || u.Scheme == "" || u.Host == "" || u.Path != "" || u.RawQuery != "") {
			return fmt.Errorf("cors_allowed_origins: %q is not an origin like https://ui.example.org", origin)
		}
	}
	if _, local, err := this.LocalHttpPolicy(); err != nil {
		return err
	} else if local && this.Mode != "fog" {
		return fmt.Errorf("http_enabled is the policy of a gateway; in the cloud the namespaces set it")
	}
	seen := map[string]bool{}
	for _, ns := range this.Namespaces {
		if seen[ns.Name] {
			return fmt.Errorf("namespace %q is configured twice", ns.Name)
		}
		seen[ns.Name] = true
		if err := ns.WithDefaults().Validate(); err != nil {
			return fmt.Errorf("namespace %q: %w", ns.Name, err)
		}
	}
	return nil
}

// LocalHttpPolicy is the HTTP policy the gateway sets for itself; local is false without
// http_enabled, then the policy of the namespace applies.
func (this Config) LocalHttpPolicy() (policy model.HttpPolicy, local bool, err error) {
	if this.HttpEnabled == "" {
		if this.HttpAllowHosts+this.HttpDenyHosts+this.HttpAllowNetworks+this.HttpDenyNetworks+this.HttpAllowPorts+this.HttpTimeout != "" || this.HttpMaxResponseBytes != 0 {
			return policy, false, fmt.Errorf("http_* settings apply only with http_enabled")
		}
		return policy, false, nil
	}
	policy.Enabled, err = strconv.ParseBool(this.HttpEnabled)
	if err != nil {
		return policy, false, fmt.Errorf("http_enabled: %q is no boolean", this.HttpEnabled)
	}
	policy.AllowHosts = List(this.HttpAllowHosts)
	policy.DenyHosts = List(this.HttpDenyHosts)
	policy.AllowNetworks = List(this.HttpAllowNetworks)
	policy.DenyNetworks = List(this.HttpDenyNetworks)
	for _, entry := range List(this.HttpAllowPorts) {
		port, err := strconv.Atoi(entry)
		if err != nil || port < 1 || port > 65535 {
			return policy, false, fmt.Errorf("http_allow_ports: %q is no port", entry)
		}
		policy.AllowPorts = append(policy.AllowPorts, port)
	}
	if this.HttpMaxResponseBytes < 0 {
		return policy, false, fmt.Errorf("http_max_response_bytes must not be negative")
	}
	policy.Timeout = this.HttpTimeout
	policy.MaxResponseBytes = this.HttpMaxResponseBytes
	policy = policy.WithDefaults()
	return policy, true, policy.Validate()
}

// List splits a comma separated value and drops empty entries.
func List(value string) []string {
	var result []string
	for _, entry := range strings.Split(value, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			result = append(result, entry)
		}
	}
	return result
}

func Duration(value string) time.Duration {
	d, _ := time.ParseDuration(value)
	return d
}

// DependencyAccessSchedule is the schedule of the access check in the timezone, nil when it is
// switched off (SNRGY-3936).
func (this Config) DependencyAccessSchedule() (cron.Schedule, error) {
	spec := strings.TrimSpace(this.DependencyAccessCheckSchedule)
	if spec == "" || spec == "off" {
		return nil, nil
	}
	location, err := this.Location()
	if err != nil {
		return nil, fmt.Errorf("timezone: %w", err)
	}
	schedule, err := timer.ParseSchedule(spec, location)
	if err != nil {
		return nil, fmt.Errorf("dependency_access_check_schedule: %w", err)
	}
	return schedule, nil
}

func (this Config) Location() (*time.Location, error) {
	if this.Timezone == "" {
		return time.Local, nil
	}
	return time.LoadLocation(this.Timezone)
}

// Logger writes structured logs. Records logged with a context (InfoContext, ...) carry the
// baggage of that context and become events of its span.
func (this Config) Logger() *slog.Logger {
	base := structlogger.New(structlogger.Config{
		Handler:    structlogger.JsonHandlerSelector,
		Level:      this.LogLevel,
		TimeFormat: time.RFC3339Nano,
		TimeUtc:    true,
		AddMeta:    true,
	}, os.Stdout, "github.com/SENERGY-Platform", "automation-engine")
	return slog.New(handlers.NewOpenTelemetryHandler(base.Handler()))
}
