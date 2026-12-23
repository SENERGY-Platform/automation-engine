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

// Package server wires store, engine, controller and HTTP API.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	runtimedebug "runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/api"
	"github.com/SENERGY-Platform/automation-engine/pkg/auth"
	"github.com/SENERGY-Platform/automation-engine/pkg/configuration"
	"github.com/SENERGY-Platform/automation-engine/pkg/controller"
	"github.com/SENERGY-Platform/automation-engine/pkg/crashbrake"
	"github.com/SENERGY-Platform/automation-engine/pkg/debug"
	"github.com/SENERGY-Platform/automation-engine/pkg/deprecated"
	"github.com/SENERGY-Platform/automation-engine/pkg/engine"
	"github.com/SENERGY-Platform/automation-engine/pkg/events"
	"github.com/SENERGY-Platform/automation-engine/pkg/fogsync"
	"github.com/SENERGY-Platform/automation-engine/pkg/migrate/legacyio"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/modules"
	"github.com/SENERGY-Platform/automation-engine/pkg/mqtt"
	"github.com/SENERGY-Platform/automation-engine/pkg/namespaces"
	"github.com/SENERGY-Platform/automation-engine/pkg/notification"
	"github.com/SENERGY-Platform/automation-engine/pkg/permissions"
	"github.com/SENERGY-Platform/automation-engine/pkg/prepare"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
	"github.com/SENERGY-Platform/automation-engine/pkg/tasks/devicecommand"
	"github.com/SENERGY-Platform/automation-engine/pkg/tasks/deviceconnection"
	"github.com/SENERGY-Platform/automation-engine/pkg/tasks/httpcall"
	"github.com/SENERGY-Platform/automation-engine/pkg/tasks/processio"
	"github.com/SENERGY-Platform/automation-engine/pkg/tracing"
	devicerepositoryclient "github.com/SENERGY-Platform/device-repository/v3/lib/client"
	dsclient "github.com/SENERGY-Platform/device-selection/v2/pkg/client"
	marshallerclient "github.com/SENERGY-Platform/marshaller/lib/client"
	permclient "github.com/SENERGY-Platform/permissions-v2/pkg/client"
	"github.com/SENERGY-Platform/service-commons/pkg/cache/invalidator"
	"github.com/SENERGY-Platform/service-commons/pkg/jwt"
	"github.com/SENERGY-Platform/service-commons/pkg/kafka"
)

type Server struct {
	Store       *store.Store
	Engine      *engine.Engine
	Controller  *controller.Controller
	Handler     http.Handler
	Namespaces  *namespaces.Registry
	Permissions *permissions.Service
	Metrics     *Metrics
	Live        *debug.Hub
	// removes the resources of deleted modules (SMS-06)
	ModuleRemover *modules.Remover
	// module task types and health checks (TASK-20 to TASK-29)
	Modules *modules.Runtime
	// nil if device commands are not configured
	DeviceCommands *devicecommand.Type
	// fog: the broker of the gateway and the event worker in the process (FOG-01, FOG-06)
	Broker mqtt.Broker
	Events *events.Worker
	// fog: reports the connection state of devices to Events
	Connections *events.DeviceManagerSource
	// fog: the synchronisation with the cloud (SYNC-09)
	Sync *fogsync.Gateway
	// cloud: the synchronisation with gateways (SYNC-09)
	Networks *fogsync.Cloud
	config   configuration.Config
	logger   *slog.Logger
	brake    *crashbrake.Brake
	// the Kafka consumers started by Start, waited for by Run
	consumers sync.WaitGroup
}

// Dependencies replace connections to other services, e.g. in tests.
type Dependencies struct {
	// a permissions-v2 client, e.g. permissions-v2's in-process test client
	Permissions permclient.Client
	AdminToken  auth.TokenSource
	// tokens of other users; the Keycloak token exchange if not given
	UserToken auth.UserTokenSource
	// device command dependencies; set together, they enable device commands without URLs
	DeviceRepository devicerepositoryclient.Interface
	Marshaller       devicecommand.Marshaller
	Timescale        devicecommand.Timescale
	Producer         devicecommand.Producer
	// event debugging: stored device messages and their unmarshalling (EVT-10, DBG-18)
	EventSeries       events.Series
	EventUnmarshaller events.Unmarshaller
	// fog: the broker of the gateway, e.g. mqtt.NewMemory() in tests
	Broker mqtt.Broker
	// cloud: the broker the gateways reach (SYNC-04), e.g. mqtt.NewMemory() in tests
	SyncBroker mqtt.Broker
	// cloud: the hubs, which name the owners of networks (FOG-11); device-repository if not given
	Hubs devicerepositoryclient.Interface
	// fog: the owner of the network of the gateway (FOG-11); the cert-manager of the cloud proxy if not given
	NetworkOwner fogsync.NetworkOwner
	// cloud: the rights of owners on the devices and device groups their deployments select
	// (SNRGY-3936); Permissions if not given
	DependencyRights controller.Rights
}

func openStore(ctx context.Context, config configuration.Config) (*store.Store, error) {
	if config.Database == "postgres" {
		s, err := store.Open(ctx, store.Postgres, config.PostgresDsn.Value())
		if err == nil && config.PostgresMaxConns > 0 {
			s.SetMaxOpenConns(config.PostgresMaxConns)
		}
		return s, err
	}
	return store.Open(ctx, store.SQLite, config.SqlitePath)
}

func engineConfig(config configuration.Config) (engine.Config, error) {
	location, err := config.Location()
	if err != nil {
		return engine.Config{}, err
	}
	result := engine.DefaultConfig()
	result.Location = location
	result.MaxTokens = config.MaxTokens
	result.MaxVariableBytes = config.MaxVariableBytes
	result.MaxInstanceVariablesBytes = config.MaxInstanceVariablesBytes
	result.MaxActivities = config.MaxActivities
	result.MaxRuns = config.MaxRuns
	result.ScriptTimeout = configuration.Duration(config.ScriptTimeout)
	result.MinTimerDuration = configuration.Duration(config.MinTimerDuration)
	result.TaskTimeout = configuration.Duration(config.TaskTimeout)
	result.TaskRetries = config.TaskRetries
	result.PollInterval = configuration.Duration(config.PollInterval)
	result.RetentionDefaultDays = config.RetentionDefaultDays
	result.RetentionMaxDays = config.RetentionMaxDays
	result.ModelVersionsKept = config.ModelVersionsKept
	result.StorageBudget = int64(config.StorageBudget)
	return result, nil
}

// deviceRepositoryTimeout bounds every request to device-repository
const deviceRepositoryTimeout = 10 * time.Second

// deviceSelectionTimeout bounds every request to device-selection; a selectables query for many
// devices takes longer than a read of device-repository
const deviceSelectionTimeout = 30 * time.Second

// marshallerTimeout bounds every request to the marshaller service
const marshallerTimeout = 10 * time.Second

// deviceCacheTimeout is how long reads of device-repository are cached per user
func deviceCacheTimeout(config configuration.Config) (time.Duration, error) {
	timeout := time.Minute
	if config.DeviceCacheTimeout != "" && config.DeviceCacheTimeout != "-" {
		var err error
		if timeout, err = time.ParseDuration(config.DeviceCacheTimeout); err != nil {
			return 0, fmt.Errorf("invalid device_cache_timeout: %w", err)
		}
	}
	return timeout, nil
}

// New opens the store, applies migrations, loads the namespaces and builds engine, controller
// and handler of the engine role. Nothing runs yet; see Run.
func New(ctx context.Context, config configuration.Config, logger *slog.Logger, deps Dependencies) (*Server, error) {
	s, err := openStore(ctx, config)
	if err != nil {
		return nil, err
	}
	engineSettings, err := engineConfig(config)
	if err != nil {
		s.Close()
		return nil, err
	}

	permissionsClient, adminToken, userToken := deps.Permissions, deps.AdminToken, deps.UserToken
	if permissionsClient == nil && config.PermissionsV2Url != "" {
		permissionsClient = permclient.New(config.PermissionsV2Url)
	}
	if adminToken == nil && config.AuthEndpoint != "" {
		adminToken = auth.ClientCredentials(config.AuthEndpoint, config.AuthClientId, config.AuthClientSecret.Value())
	}
	if userToken == nil && config.AuthEndpoint != "" {
		assertionKeys, err := auth.LoadAssertionKeys(config.AuthAssertionKeys.Value())
		if err != nil {
			s.Close()
			return nil, err
		}
		userToken = auth.NewJWTGrant(config.AuthEndpoint, config.AuthClientId, config.AuthClientSecret.Value(), assertionKeys).Token
	}
	fog := config.Mode == "fog"
	// the services of a gateway check no tokens; the mirror sets its own user (FOG-01)
	if userToken == nil && fog {
		userToken = auth.UnsignedTokens
	}
	broker := deps.Broker
	if broker == nil && fog {
		client, err := mqtt.Connect(ctx, mqtt.Config{Broker: config.MqttBroker, ClientId: config.MqttClientId, User: config.MqttUser, Password: config.MqttPassword.Value()}, logger)
		if err != nil {
			s.Close()
			return nil, err
		}
		broker = client
	}
	var authorizer permissions.Authorizer = permissions.OwnerOnly{}
	var service *permissions.Service
	var topics namespaces.Topics
	if permissionsClient != nil {
		if adminToken == nil || userToken == nil {
			s.Close()
			return nil, errors.New("permissions-v2 needs admin and user token sources, configure auth_endpoint")
		}
		service = permissions.New(permissionsClient, adminToken, userToken, nil, s, logger)
		authorizer, topics = service, service
	}
	registry, err := namespaces.New(ctx, s, config.Namespaces, topics, logger)
	if err != nil {
		s.Close()
		return nil, err
	}
	if service != nil {
		service.SetNamespaces(registry)
	} else {
		s.DisablePermissionRemovals()
	}

	e := engine.New(s, engineSettings, registry, logger)
	notifier := notification.New(config.NotifierUrl, config.DeveloperNotificationsUrl, logger)
	e.SetNotifier(notifier)
	m := NewMetrics(configuration.Duration(config.StalledAfter))
	e.SetMetrics(m)
	brake := openCrashBrake(ctx, config, e, logger)
	started := false
	defer func() {
		// a failed start frees the directory for the next attempt
		if !started {
			closeCrashBrake(brake)
		}
	}()

	io := processio.New(s, processio.Limits{MaxValuesPerUser: config.MaxIoValuesPerUser, MaxValueBytes: config.MaxIoValueBytes})
	e.RegisterTaskType(processio.TaskType, processio.NewType(io))
	e.RegisterTaskType(notification.TaskType, notification.NewTask(s, notifier))
	httpCalls := httpcall.New(registry, config.Mode)
	if policy, local, _ := config.LocalHttpPolicy(); local {
		httpCalls.SetLocalPolicy(policy)
	}
	e.RegisterTaskType(httpcall.TaskType, httpCalls)
	// one device-repository client for the engine role; the copies that devicerepository.WithCache
	// makes of it at the calls share its cache, which the invalidation signals clear
	iot := devicerepositoryclient.NewClient(config.DeviceRepositoryUrl, devicerepositoryclient.Options{Timeout: deviceRepositoryTimeout})
	devicerepositoryclient.InvalidateOnSignals(iot, nil)
	// nil without a url, for the parts that then work without device-repository
	var configuredIot devicerepositoryclient.Interface
	if config.DeviceRepositoryUrl != "" {
		configuredIot = iot
	}
	// nil without a url, for the parts that then work without device-selection
	var selection dsclient.Client
	if config.DeviceSelectionUrl != "" {
		selection = dsclient.NewClient(config.DeviceSelectionUrl, dsclient.Options{Timeout: deviceSelectionTimeout})
	}
	moduleSettings := moduleSettings(config, configuredIot, selection)
	runtime := modules.NewRuntime(s, moduleSettings, userToken, logger)
	runtime.SetCrashBrake(brake)
	runtime.SetBlocklist(e.Blocklist())

	// device-repository for device commands and event descriptions; nil if neither configured
	// nor given
	repo := deps.DeviceRepository
	if repo == nil {
		repo = configuredIot
	}
	cacheTimeout, err := deviceCacheTimeout(config)
	if err != nil {
		s.Close()
		return nil, err
	}
	commands, err := deviceCommands(ctx, config, deps, broker, iot, repo, cacheTimeout, userToken, s, m, logger)
	if err != nil {
		s.Close()
		return nil, err
	}
	if commands != nil {
		commands.SetCompleter(e)
		e.RegisterTaskType(devicecommand.TaskType, commands)
	}

	// the connection state of a device (SNRGY-5151): device-repository in the cloud, the
	// device-manager of the gateway on a gateway
	var deviceManager *events.DeviceManager
	if config.GatewayDeviceManagerUrl != "" && fog {
		deviceManager = events.NewDeviceManager(config.GatewayDeviceManagerUrl)
	}
	if repo != nil {
		if fog {
			var gateway deviceconnection.Gateway
			if deviceManager != nil {
				gateway = deviceManager
			}
			e.RegisterTaskType(deviceconnection.TaskType, deviceconnection.NewLocal(repo, userToken, gateway))
		} else {
			e.RegisterTaskType(deviceconnection.TaskType, deviceconnection.New(repo, userToken))
		}
	}

	var certs *jwt.KeycloakCertProvider
	if config.KeycloakCertUrl != "" {
		certs = &jwt.KeycloakCertProvider{CertUrl: config.KeycloakCertUrl}
	}
	// the controller verifies every token only with verify_tokens; the live stream verifies its own
	// regardless, see apiSettings
	var verifyAll *jwt.KeycloakCertProvider
	if config.VerifyTokens {
		verifyAll = certs
	}
	c := controller.New(s, e, registry, authorizer, verifyAll)
	var characteristics prepare.Characteristics
	if configuredIot != nil {
		characteristics = configuredIot
	}
	c.SetParameters(prepare.NewDescriber(selection, characteristics), userToken)
	runtime.AddProcessModules(c, registry)
	runtime.AddWatcher(c, httpCalls, modules.WatcherSettings{AllowGenericRequests: config.AllowGenericWatchRequests,
		MinInterval: configuration.Duration(config.WatcherMinInterval), DefaultInterval: configuration.Duration(config.WatcherDefaultInterval),
		DeviceGroupEvents:  config.KafkaUrl != "" && config.DeviceGroupTopic != "" && config.DeviceTopic != "",
		DeviceGroupRecheck: configuration.Duration(config.WatcherDeviceGroupRecheck)})
	runtime.Register(e, moduleSettings)
	runtime.SetAdminToken(adminToken)
	c.SetIo(io)
	c.SetPreparation(
		prepare.New(selection, prepare.Config{GroupsForTasks: config.DeviceGroupsForTasks, GroupsForEvents: config.DeviceGroupsForEvents, ImportsForEvents: config.ImportsForEvents, ModifiedDevices: config.ModifiedDevices,
			DeviceRepository: configuredIot}),
		prepare.NewAccess(permissionsClient, config.ImportDeployUrl),
	)
	if repo != nil {
		var imports events.Imports
		if config.ImportDeployUrl != "" && config.ImportRepositoryUrl != "" {
			imports = events.NewImports(config.ImportDeployUrl, config.ImportRepositoryUrl)
		}
		describer := events.NewDescriber(repo, cacheTimeout, userToken, imports)
		if config.AnalyticsPipelineUrl != "" {
			// the old formats name an operator by filter_ids, which may come in the order of the
			// flow engine (SNRGY-2174)
			describer = describer.WithPipelines(events.NewPipelines(config.AnalyticsPipelineUrl)).
				WithSwappedFilterIds(config.SwappedFilterIdHandling == configuration.SwappedFilterIdCorrect, logger)
		}
		describer = describer.WithConnectionTopic(config.DeviceLogTopic)
		if fog {
			describer = describer.Local()
		}
		c.SetDescriber(describer)
	}
	if !fog {
		// a gateway does not know the mark of a defective deployment; the cloud keeps the lists of
		// the deployments of gateways as well (DEP-13). repo is not wrapped with WithCache: a
		// change of a group has to be seen at once.
		rights := deps.DependencyRights
		if rights == nil && permissionsClient != nil {
			rights = permissionsClient
		}
		accessCheck, err := config.DependencyAccessSchedule()
		if err != nil {
			s.Close()
			return nil, err
		}
		c.SetDependencies(repo, userToken, adminToken, rights, controller.DependencySettings{
			Delay: configuration.Duration(config.DependencyRefreshDelay), Recheck: configuration.Duration(config.DependencyRecheckInterval),
			AccessCheck: accessCheck, NotifyOwners: config.NotifyOwnerOnLostAccess}, logger)
		runtime.SetDependencies(c)
	}
	if service != nil && config.PermissionsKafkaTopic != "" && config.KafkaUrl != "" {
		service.PublishTo(config.PermissionsKafkaTopic)
	}
	dsn := ""
	if config.Database == "postgres" {
		dsn = config.PostgresDsn.Value()
	}
	series, unmarshaller := deps.EventSeries, deps.EventUnmarshaller
	if series == nil && config.TimescaleWrapperUrl != "" {
		series = events.NewTimescale(config.TimescaleWrapperUrl)
	}
	if series != nil && unmarshaller == nil && config.DeviceRepositoryUrl != "" {
		if unmarshaller, err = newUnmarshaller(config); err != nil {
			s.Close()
			return nil, err
		}
	}
	if series != nil && unmarshaller != nil {
		c.SetEventDebugging(series, events.NewEvaluator(unmarshaller).WithCrashBrake(brake).WithBlocklist(e.Blocklist()), userToken)
	}
	var worker *events.Worker
	var connections *events.DeviceManagerSource
	if fog && repo != nil {
		eventUnmarshaller := deps.EventUnmarshaller
		if eventUnmarshaller == nil {
			if eventUnmarshaller, err = newUnmarshaller(config); err != nil {
				s.Close()
				return nil, err
			}
		}
		workerConfig := events.DefaultWorkerConfig()
		workerConfig.Local = true
		// SQLite has one connection, correlations would only wait for it
		workerConfig.CorrelationWorkers = 1
		worker = events.NewWorker(workerConfig, s, events.NewEvaluator(eventUnmarshaller).WithCrashBrake(brake).WithBlocklist(e.Blocklist()), e, events.LocalConsumer(broker, 1, logger), logger)
		connections = events.NewDeviceManagerSource(broker, deviceManager, logger)
	}
	var networks *fogsync.Cloud
	syncBroker := deps.SyncBroker
	if syncBroker == nil && config.SyncMqttBroker != "" {
		clientId := config.SyncMqttClientId
		if clientId == "" {
			// every replica has its own session; they share the messages of the gateways
			host, _ := os.Hostname()
			clientId = "automation-engine-" + host
		}
		client, err := mqtt.Connect(ctx, mqtt.Config{Broker: config.SyncMqttBroker, ClientId: clientId, User: config.SyncMqttUser, Password: config.SyncMqttPassword.Value(), CleanSession: true}, logger)
		if err != nil {
			s.Close()
			return nil, err
		}
		syncBroker = client
	}
	if syncBroker != nil && !fog {
		settings := fogsync.DefaultCloudSettings()
		settings.EngineVersion, settings.Group, settings.ProtocolWindow = Version(), config.SyncShareGroup, config.SyncProtocolWindow
		settings.ResendAfter, settings.OfflineAfter = configuration.Duration(config.SyncResendAfter), configuration.Duration(config.SyncOfflineAfter)
		settings.CleanupMaxAge = configuration.Duration(config.NetworkCleanupMaxAge)
		settings.CallTimeout = configuration.Duration(config.SyncCallTimeout)
		networks = fogsync.NewCloud(settings, s, syncBroker, logger)
		c.SetNetworks(networks)
		hubs := deps.Hubs
		if hubs == nil {
			hubs = configuredIot
		}
		if hubs != nil {
			c.SetHubs(hubs, adminToken)
		}
	}
	var agent *fogsync.Gateway
	if fog {
		settings := fogsync.DefaultGatewaySettings()
		settings.EngineVersion, settings.StorageBudget = Version(), int64(config.StorageBudget)
		agent = fogsync.NewGateway(settings, s, e, registry, broker, logger)
		agent.SetLocal(c)
		networkOwner := deps.NetworkOwner
		if networkOwner == nil && config.NetworkInfoUrl != "" {
			networkOwner = fogsync.NetworkInfo(config.NetworkInfoUrl)
		}
		agent.SetNetworkOwner(networkOwner)
	}
	apiSettings := api.Settings{Gateway: fog, Cors: api.Cors{
		Origins: configuration.List(config.CorsAllowedOrigins),
		Headers: configuration.List(config.CorsAllowedHeaders),
	}}
	if certs != nil {
		apiSettings.VerifyToken = func(token string) error {
			_, err := jwt.ParseWithValidation(certs, token)
			return err
		}
	}
	if !fog {
		// the old APIs exist only in the cloud; Kong rewrites their paths (API-08)
		apiSettings.Deprecated = deprecated.New(c, m)
	}
	hub := debug.NewHub(s, dsn, logger)
	liveSettings := controller.DefaultLiveSettings()
	liveSettings.MaxPerUser = config.MaxLiveConnectionsPerUser
	c.SetLive(hub, liveSettings)
	// module removals of gateway resources reach the gateway through the controller (SMS-12)
	remover := modules.NewRemover(s, userToken, logger)
	remover.SetResources(c)
	remover.SetImportDeployUrl(config.ImportDeployUrl)
	started = true
	return &Server{
		Store: s, Engine: e, Controller: c, Handler: api.New(c, s, logger, apiSettings), Namespaces: registry, Permissions: service, Metrics: m,
		Live: hub, ModuleRemover: remover, Modules: runtime, DeviceCommands: commands, Broker: broker, Events: worker, Connections: connections, Sync: agent, Networks: networks, config: config, logger: logger, brake: brake,
	}, nil
}

// deviceCommands creates the task type device_command if its services are configured (TASK-01)
func deviceCommands(ctx context.Context, config configuration.Config, deps Dependencies, broker mqtt.Broker, iot devicerepositoryclient.Interface, repo devicerepositoryclient.Interface, cacheTimeout time.Duration, userToken auth.UserTokenSource, s *store.Store, m *Metrics, logger *slog.Logger) (*devicecommand.Type, error) {
	mar, ts, producer := deps.Marshaller, deps.Timescale, deps.Producer
	prefix := ""
	if config.Mode == "fog" && repo != nil {
		// marshaller in the process, mgw-last-value and the broker of the gateway (FOG-01)
		prefix = config.LocalCommandPrefix
		if mar == nil {
			var err error
			mar, err = devicecommand.NewLocalMarshaller(ctx, iot, configuration.Duration(config.DeviceCacheTimeout), configuration.Duration(config.ConceptRefreshInterval), logger)
			if err != nil {
				return nil, err
			}
		}
		if ts == nil && config.LastValueUrl != "" {
			ts = devicecommand.NewLastValues(config.LastValueUrl)
		}
		if producer == nil {
			producer = devicecommand.NewLocalTransport(broker, prefix)
		}
	}
	if repo == nil || (mar == nil && config.MarshallerUrl == "") {
		return nil, nil
	}
	if mar == nil {
		mar = marshallerclient.NewClient(config.MarshallerUrl, marshallerclient.Options{Timeout: marshallerTimeout})
	}
	if ts == nil && config.TimescaleWrapperUrl != "" {
		ts = devicecommand.NewTimescale(config.TimescaleWrapperUrl)
	}
	if producer == nil {
		producer = devicecommand.NewTransport(ctx, config.KafkaUrl)
	}
	return devicecommand.New(devicecommand.Config{
		GroupScheduler: config.GroupScheduler, ResponseTo: config.MetadataResponseTo, ErrorTo: config.MetadataErrorTo, LocalCommandPrefix: prefix,
		DeviceCacheTimeout: cacheTimeout, GroupConcurrency: config.GroupConcurrency,
	}, s, repo, userToken, mar, ts, producer, m, logger), nil
}

func (this *Server) kafkaConfig(group string, start int64) kafka.Config {
	return kafka.Config{
		KafkaUrl: this.config.KafkaUrl, ConsumerGroup: group, StartOffset: start, PartitionWatchInterval: time.Minute,
		OnError: func(err error) {
			this.logger.Error("kafka consumer failed", "error", err)
		},
		Wg: &this.consumers,
	}
}

// startKafka consumes answers of protocol handlers and keeps the device cache fresh
func (this *Server) startKafka(ctx context.Context) error {
	if this.config.KafkaUrl == "" {
		return nil
	}
	if this.DeviceCommands != nil {
		group := this.kafkaConfig(this.config.KafkaConsumerGroup, kafka.LastOffset)
		err := kafka.NewConsumer(ctx, group, this.config.ResponseTopic, func(delivery []byte) error {
			return this.DeviceCommands.HandleResponse(ctx, delivery)
		})
		if err != nil {
			return err
		}
		err = kafka.NewConsumer(ctx, group, this.config.ErrorTopic, func(delivery []byte) error {
			return this.DeviceCommands.HandleError(ctx, delivery)
		})
		if err != nil {
			return err
		}
	}
	group := this.kafkaConfig(this.config.KafkaConsumerGroup, kafka.LastOffset)
	err := kafka.NewConsumer(ctx, group, this.config.DeviceGroupTopic, func(delivery []byte) error {
		return this.HandleDeviceGroupMessage(ctx, delivery)
	})
	if err != nil {
		return err
	}
	if this.config.DeviceTopic != "" {
		err = kafka.NewConsumer(ctx, group, this.config.DeviceTopic, func(delivery []byte) error {
			return this.HandleDeviceMessage(ctx, delivery)
		})
		if err != nil {
			return err
		}
	}
	if this.config.UserTopic != "" {
		// fallback for users deleted outside of user-management (SEC-14)
		err = kafka.NewConsumer(ctx, group, this.config.UserTopic, func(delivery []byte) error {
			var msg struct {
				Command string `json:"command"`
				Id      string `json:"id"`
			}
			if json.Unmarshal(delivery, &msg) != nil || msg.Command != "DELETE" || msg.Id == "" {
				return nil
			}
			if err := this.Controller.DeleteUserData(ctx, msg.Id); err != nil {
				if errors.Is(err, model.ErrConflict) {
					this.logger.Warn("user deletion from kafka rejected, resources of others depend on the user", "user_id", msg.Id, "error", err)
					return nil
				}
				return err
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if this.Permissions != nil && this.config.PermissionsKafkaTopic != "" {
		err = kafka.NewConsumer(ctx, group, this.config.PermissionsKafkaTopic, func(delivery []byte) error {
			return this.Permissions.HandleRightsMessage(ctx, delivery)
		})
		if err != nil {
			return err
		}
	}
	// every replica clears its own cache, so there is no consumer group
	all := this.kafkaConfig("", kafka.LastOffset)
	if len(this.config.CacheInvalidationAllTopics) > 0 {
		if err := invalidator.StartCacheInvalidatorAll(ctx, all, this.config.CacheInvalidationAllTopics, nil); err != nil {
			return err
		}
	}
	return invalidator.StartKnownCacheInvalidators(ctx, all, invalidator.KnownTopics{DeviceTopic: this.config.DeviceTopic, DeviceGroupTopic: this.config.DeviceGroupTopic}, nil)
}

// HandleDeviceGroupMessage reacts to a device group that device-repository wrote or deleted or
// whose rights permissions-v2 changed: the watches of the group are checked (SNRGY-5132), and a
// read of the group is queued, which follows the dependency lists, reads the right of the owners
// again after RIGHTS and derives the event descriptions of deployments that select it again
// (DEP-08, DEP-13, SNRGY-3936); a DELETE marks their entries at once (DEP-14). Only without the
// lists, e.g. on a gateway, the handler derives the descriptions itself. An error repeats the
// message.
func (this *Server) HandleDeviceGroupMessage(ctx context.Context, delivery []byte) error {
	var msg struct {
		Command string `json:"command"`
		Id      string `json:"id"`
	}
	if json.Unmarshal(delivery, &msg) != nil || msg.Id == "" {
		return nil
	}
	// the watches first: a cheap update that a failing recomputation would otherwise hold up
	if err := this.Modules.DeviceGroupChanged(ctx, msg.Id); err != nil {
		return err
	}
	// only the database: the read is done by the queue, not here
	queued, err := this.Controller.DeviceGroupAnnounced(ctx, msg.Command, msg.Id)
	if err != nil || queued {
		return err
	}
	return this.Controller.RecomputeDeviceGroup(ctx, msg.Id)
}

// HandleDeviceMessage reacts to a device that device-repository deleted or whose rights
// permissions-v2 changed: the watches of the device groups it was in are checked, since the
// groups keep it without an announcement of their own (SNRGY-5132), and its direct entries in
// dependency lists become defective on a DELETE. A DELETE and changed rights queue a read of the
// device, which reads the right of the owners that select it directly and the groups that contain
// it (DEP-13, DEP-14, SNRGY-3936); the rights in the message are not used. An error repeats the
// message.
func (this *Server) HandleDeviceMessage(ctx context.Context, delivery []byte) error {
	var msg struct {
		Command string `json:"command"`
		Id      string `json:"id"`
	}
	if json.Unmarshal(delivery, &msg) != nil || msg.Id == "" {
		return nil
	}
	if msg.Command == "DELETE" || msg.Command == "RIGHTS" {
		if err := this.Modules.DeviceChanged(ctx, msg.Id); err != nil {
			return err
		}
	}
	return this.Controller.DeviceAnnounced(ctx, msg.Command, msg.Id)
}

// Version is the version of the engine from the build: the module version of a release, else
// the revision of the source.
func Version() string {
	info, ok := runtimedebug.ReadBuildInfo()
	if !ok {
		return "unknown"
	}
	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" {
			return setting.Value
		}
	}
	return "unknown"
}

// importLegacyIo takes the values of the old process module once; a failure is retried at the
// next start (MIG-06)
func (this *Server) importLegacyIo(ctx context.Context) {
	if this.config.Mode != "fog" || this.config.LegacyIoPostgres.Value() == "" {
		return
	}
	// the Postgres of the old module may still be starting next to the engine (MIG-06)
	retry(ctx, legacyIoRetry, func() error {
		result, done, err := legacyio.Import(ctx, this.Store, this.config.LegacyIoPostgres.Value(), this.config.LegacyIoOwner)
		switch {
		case err != nil:
			this.logger.Warn("unable to take over the values of process-io, trying again", "error", err)
		case done:
			this.logger.Info("values of process-io taken over", "imported", result.Imported, "existing", result.Existing, "instance_values_left_out", result.Skipped)
		}
		return err
	})
}

// retrySettings: the start waits up to Block for success, then the attempts go on in the
// background; the wait between them doubles from First up to Max
type retrySettings struct {
	First, Max, Block time.Duration
}

var legacyIoRetry = retrySettings{First: time.Second, Max: 30 * time.Second, Block: 2 * time.Minute}

// retry calls attempt until it succeeds or ctx is done
func retry(ctx context.Context, settings retrySettings, attempt func() error) {
	deadline := time.Now().Add(settings.Block)
	wait := settings.First
	next := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
		wait = min(wait*2, settings.Max)
		return true
	}
	for attempt() != nil {
		if time.Now().After(deadline) {
			go func() {
				for next() && attempt() != nil {
				}
			}()
			return
		}
		if !next() {
			return
		}
	}
}

// startLocal reads answers of device connectors and device events from the broker of a gateway
func (this *Server) startLocal(ctx context.Context) error {
	if this.Broker == nil {
		return nil
	}
	if this.Events != nil {
		go this.Events.Run(ctx)
		// connection states of devices reach the worker from the device-manager topics (SNRGY-5151)
		if this.Connections != nil {
			if err := this.Connections.Start(ctx, func(m events.Message) error { return this.Events.Handle(ctx, m) }); err != nil {
				return err
			}
		}
	}
	if this.Sync != nil {
		if err := this.Sync.Start(ctx); err != nil {
			return err
		}
	}
	if this.DeviceCommands == nil {
		return nil
	}
	if err := this.Broker.Subscribe(devicecommand.LocalResponseTopic, 2, func(topic string, payload []byte) error {
		return this.DeviceCommands.HandleLocalResponse(ctx, topic, payload)
	}); err != nil {
		return err
	}
	return this.Broker.Subscribe(devicecommand.LocalErrorTopic, 2, func(topic string, payload []byte) error {
		return this.DeviceCommands.HandleLocalError(ctx, topic, payload)
	})
}

// internalHandler serves metrics and the HTTP answers of protocol handlers, which today post to
// the port of the external-task-worker (TASK-05)
func (this *Server) internalHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", this.Metrics.Handler())
	answer := func(handle func(context.Context, []byte) error) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if this.DeviceCommands == nil {
				http.Error(w, "device commands are not configured", http.StatusServiceUnavailable)
				return
			}
			body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err = handle(r.Context(), body); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
		}
	}
	mux.HandleFunc("POST /responses", answer(func(ctx context.Context, body []byte) error { return this.DeviceCommands.HandleResponse(ctx, body) }))
	mux.HandleFunc("POST /"+strings.TrimPrefix(this.config.ErrorTopic, "/"), answer(func(ctx context.Context, body []byte) error { return this.DeviceCommands.HandleError(ctx, body) }))
	return mux
}

// Start runs the background loops of engine, namespaces, permissions and metrics until ctx is done.
func (this *Server) Start(ctx context.Context) {
	go this.Engine.Run(ctx)
	go this.Engine.WatchBlocklist(ctx, blocklistInterval)
	go this.Namespaces.Run(ctx, 10*time.Second)
	if this.Permissions != nil {
		go this.Permissions.Run(ctx, time.Second)
	}
	go this.Metrics.Run(ctx, this.Store, time.Minute, this.logger)
	go this.Live.Run(ctx)
	go this.ModuleRemover.Run(ctx, 10*time.Second)
	go this.Modules.RunHealthChecks(ctx, configuration.Duration(this.config.ModuleHealthCheckInterval), configuration.Duration(this.config.ModuleHealthRecheckInterval))
	go this.Modules.RunWatches(ctx, 5*time.Second)
	go this.Modules.RunResourceChecks(ctx, configuration.Duration(this.config.ResourceCheckCycle))
	// every replica fills what it finds empty; a version filled meanwhile is left alone, and the
	// queued reads are claimed by one replica each (DEP-13)
	go this.Controller.FillDependencies(ctx)
	go this.Controller.RunDependencyRefreshes(ctx, configuration.Duration(this.config.PollInterval))
	if err := this.startKafka(ctx); err != nil {
		this.logger.Error("unable to start kafka consumers", "error", err)
	}
	if this.Networks != nil {
		if err := this.Networks.Start(ctx); err != nil {
			this.logger.Error("unable to subscribe to the gateways", "error", err)
		}
		go this.takeOverNetworkOwners(ctx, 10*time.Minute)
	}
	this.importLegacyIo(ctx)
	if err := this.startLocal(ctx); err != nil {
		this.logger.Error("unable to subscribe at the broker of the gateway", "error", err)
	}
}

// takeOverNetworkOwners corrects the owners of gateway resources once after the start, again
// after interval while the owner of a network cannot be read (FOG-11)
func (this *Server) takeOverNetworkOwners(ctx context.Context, interval time.Duration) {
	for {
		err := this.Controller.TakeOverNetworkOwners(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		this.logger.Warn("unable to give resources of gateways the owner of their network", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// Run starts the background loops and serves the API and the metrics until ctx is done.
func (this *Server) Run(ctx context.Context) error {
	this.Start(ctx)
	go this.publishAsyncApi(ctx)
	go servePprof(ctx, this.config.PprofPort, this.config.PprofMutexFraction, this.config.PprofBlockRate, this.logger)
	if this.config.InternalPort > 0 {
		internal := &http.Server{Addr: net.JoinHostPort("", strconv.Itoa(this.config.InternalPort)), Handler: this.internalHandler(), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := internal.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				this.logger.Error("internal server stopped", "error", err)
			}
		}()
		go func() {
			<-ctx.Done()
			_ = internal.Close()
		}()
	}
	handler := tracing.Handler(this.config.OtelEndpoint, this.Handler)
	srv := &http.Server{Addr: net.JoinHostPort("", strconv.Itoa(this.config.ServerPort)), Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	this.logger.Info("listening", "port", this.config.ServerPort, "internal_port", this.config.InternalPort)
	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		waitForConsumers(&this.consumers, this.logger)
		return nil
	}
	return fmt.Errorf("http server: %w", err)
}

// consumerLeaveTimeout bounds the wait at shutdown below the grace period of the pod; a consumer
// still retrying a message (service-commons retries without looking at the context) is left behind.
const consumerLeaveTimeout = 15 * time.Second

// waitForConsumers waits until the Kafka consumers have closed their readers, which leaves their
// consumer groups. A process that exits before that keeps its members registered until the session
// timeout, and the group consumes nothing until the coordinator drops them.
func waitForConsumers(wg *sync.WaitGroup, logger *slog.Logger) {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(consumerLeaveTimeout):
		logger.Warn("kafka consumers did not stop in time, exiting without leaving their groups", "timeout", consumerLeaveTimeout.String())
	}
}

func (this *Server) Close() error {
	closeCrashBrake(this.brake)
	return this.Store.Close()
}

// moduleSettings are the values of the former module workers (TASK-29)
func moduleSettings(config configuration.Config, iot devicerepositoryclient.Interface, selection dsclient.Client) modules.Settings {
	settings := modules.Settings{
		DeviceRepository: iot, DeviceSelection: selection, DeviceSelectionUrl: config.DeviceSelectionUrl,
		FlowEngineUrl: config.FlowEngineUrl, FlowParserUrl: config.FlowParserUrl, ImportDeployUrl: config.ImportDeployUrl, ServingServiceUrl: config.ServingServiceUrl,
		FlowRepoUrl: config.FlowRepoUrl, ImportRepositoryUrl: config.ImportRepositoryUrl,
		AnalyticsEnableMultiplePaths: config.AnalyticsEnableMultiplePaths, AnalyticsDevicePathPrefix: config.AnalyticsDevicePathPrefix,
		AnalyticsGroupPathPrefix: config.AnalyticsGroupPathPrefix, AnalyticsImportPathPrefix: config.AnalyticsImportPathPrefix,
		AnalyticsRemoveImportPathRoot: config.AnalyticsRemoveImportPathRoot, DeviceGroupNamePrefix: config.DeviceGroupNamePrefix,
		DeviceGroupAttributeOrigin: config.DeviceGroupAttributeOrigin, InfoAdditionalModuleDataFields: config.InfoAdditionalModuleDataFields,
		WaitForGateway: config.WaitForGateway, WaitForGatewayTimeout: configuration.Duration(config.WaitForGatewayTimeout),
		WaitForGatewayFailOnTimeout: config.WaitForGatewayOnTimeout == configuration.WaitForGatewayFail,
	}
	// device groups are written to device-repository in the cloud; on a gateway it is the
	// read-only mirror, so the task type device_repository stays unavailable there
	if config.Mode != "fog" {
		settings.DeviceRepositoryUrl = config.DeviceRepositoryUrl
	}
	return settings
}
