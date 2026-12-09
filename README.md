# Automation-Engine

Replacement for Camunda 7 on the SENERGY platform: models, deployments and instances of processes and smart services in one engine. Requirements in `docs/requirements.md`, implementation status and decisions in `PLAN.md`.

## Running

```sh
go run . -config config.json
```

The configuration comes from `config.json` and from environment variables (names in `pkg/configuration/config.go`, e.g. `DATABASE=postgres`, `POSTGRES_DSN`, `SERVER_PORT`, `NAMESPACES` as JSON). The default is SQLite in `automation-engine.db`. The engine migrates the schema itself on start.

For platform operation, add:
- `POSTGRES_MAX_CONNS`: open connections per process (default 0, no limit). Behind PgBouncer in session mode, every open connection holds a server connection of the pool, so the limit times the number of pods (both roles and a running migration) has to fit the pool size.
- `PERMISSIONS_V2_URL` with `AUTH_ENDPOINT`, `AUTH_CLIENT_ID`, `AUTH_CLIENT_SECRET`: sharing through permissions-v2; the Keycloak client needs the realm role `admin`. Without the URL, only owners and admins have access.
- `NOTIFIER_URL`, `DEVELOPER_NOTIFICATIONS_URL`: notifications on incidents.
- `INTERNAL_PORT` (default 8081, replaces `METRICS_PORT`): Prometheus metrics under `/metrics` and answers of devices over HTTP under `/responses` and `/errors`. Do not route it through Kong.
- `PPROF_PORT` (default 0, off): profiles of `net/http/pprof` under `/debug/pprof/`, in both roles. The server listens on `127.0.0.1` only, so neither other pods nor a Service reach it; `kubectl port-forward pod/<pod> 6060:<PPROF_PORT>` connects inside the pod and does, e.g. `go tool pprof http://localhost:6060/debug/pprof/heap`. In Docker without Kubernetes it is reachable with `docker exec` only.
- `PPROF_MUTEX_FRACTION`, `PPROF_BLOCK_RATE` (default 0, off; only with `PPROF_PORT`): fill the profiles `mutex` (one of this many lock contentions) and `block` (blocking events of at least this many nanoseconds, 1 for all) under `/debug/pprof/`, which stay empty otherwise. Both cost time at every contention, so they are meant for measurements.
- `RETENTION_DEFAULT_DAYS`, `RETENTION_MAX_DAYS`: retention of the history.
- `KAFKA_URL`: device commands and their answers (`RESPONSE_TOPIC`, `ERROR_TOPIC`), changes to devices and device groups (`DEVICE_TOPIC`, `DEVICE_GROUP_TOPIC`), user deletions (`USER_TOPIC`) and optionally the rights signal of permissions-v2 (`PERMISSIONS_KAFKA_TOPIC`).
- `DEVICE_REPOSITORY_URL`, `MARSHALLER_URL`, `TIMESCALE_WRAPPER_URL`, `DEVICE_SELECTION_URL`, `IMPORT_DEPLOY_URL`, `IMPORT_REPOSITORY_URL`: services for device commands, device selection and device events; in the cloud `DEVICE_REPOSITORY_URL` is also where the task type `device_repository` writes its device groups. Device commands additionally need `AUTH_ENDPOINT` for the token exchange.
- `DEVICE_LOG_TOPIC` (default `device_log`): the Kafka topic of platform-connector with the connection state of devices, compacted, keyed by the device id. The cloud reads it for events that wait for the connection of a device, see `docs/device-connection-state.md`.
- `GATEWAY_DEVICE_MANAGER_URL`: only on a gateway (`MODE=fog`), the device-manager of the gateway, e.g. `http://device-manager:8080`: it gives the connection state of devices at start and for the task `device_connection`. Without it that task fails and the first message of a device counts as a change. The cloud ignores it.
- `MODE` (`cloud` or `fog`, default `cloud`): selects the policy for HTTP calls from processes.
- `MAX_IO_VALUES_PER_USER`, `MAX_IO_VALUE_BYTES`: limits for process-io.
- `MAX_LIVE_CONNECTIONS_PER_USER` (default 5): live debug connections per user and replica.
- `API_DOCS_PROVIDER_BASE_URL`, e.g. `http://api.swagger:5000`: the cloud engine uploads `docs/asyncapi.json` to api-docs-provider on start, under the id `github_com_SENERGY-Platform_automation-engine`, as the other platform services do; it appears in API Docs of the web-ui. A failed upload is logged as warning and repeated on the next start.
- `KEYCLOAK_CERT_URL`, e.g. `http://keycloak.keycloak:8080/auth/realms/master/protocol/openid-connect/certs`: the live stream verifies the signature of its token with it, so that browsers can send the token as first message past Kong. Other requests trust Kong unless `VERIFY_TOKENS=true` (default `false`) verifies them as well; user-management calls the engine with an unsigned admin token and is refused then.
- `SCRIPT_FINGERPRINT` (`text` or `tree`, default `text`): what the blocklist of scripts that ended the engine counts as a copy, see "Scripts that end the process".
- `GROUP_SCHEDULER` (`parallel`, `sequential` or `round_robin`, default `round_robin`): order of device commands to several devices; for the two orders one at a time, the task timeout is the answer window of each try and the retries count per device, see `docs/device-command-groups.md`.
- `GROUP_CONCURRENCY` (default `1`): for `sequential` and `round_robin`, how many devices of a group wait for their answer at the same time; `senergy:groupConcurrency` on the element overrides it per process. No effect on `parallel`, see `docs/device-command-groups.md`.
- `MIN_TIMER_DURATION` (default `5s`): shortest timer interval. A literal `timeDuration` below it is rejected at deploy, in the model or as deploy parameter, as process-deployment had it. Everything else is limited at runtime instead, because expressions have a value only then and schedules are no BPMN: cycles (`R/<duration>` and cron) of timer start and intermediate events, schedules (also cron with seconds and `@every`) and durations or cycles computed by a JavaScript expression are never due earlier than the minimum after their previous due time; without one (first start after deploy or creation of the schedule, a token arriving at an intermediate timer) after that moment. An `R/` interval or `@every` thus runs at the longer of its interval and the minimum, a cron at its first time at or after that point: with `5s`, `* * * * * ?` starts every 5 seconds, `0 * * * * ?` deployed at 12:00:57 first at 12:02:00. Dates (`timeDate`) are not limited. An intermediate timer that was limited names the minimum in its `timer_scheduled` activity (`minimum`). `0s` switches both off.
- `CORS_ALLOWED_ORIGINS`, `CORS_ALLOWED_HEADERS` (default `Authorization, Content-Type`): CORS headers for browser applications that call the engine directly, without Kong in between. Origins are comma separated, without path or trailing slash, e.g. `https://ui.example.org,http://localhost:4200`; `*` allows every origin. Empty, the default, sets no CORS headers, because in the platform Kong sets them. Credentials are not allowed, since the token travels in the `Authorization` header.
- `OTEL_ENDPOINT`: OTLP collector (gRPC) for traces. Empty means the default of `gin-middleware/otelx` (`jaeger.logging.svc.cluster.local:4317`), `off` switches tracing off, for example in the fog or locally.

### Running locally with Docker Compose

For trying the engine by hand, `docker-compose.yml` starts it with Postgres and `devauth`, a stand-in for Keycloak (`tools/devauth`):

```sh
docker compose up --build
```

| Service | Port on localhost | |
|---|---|---|
| engine | 8080, 8081 | API; metrics and device answers |
| devauth | 8090 | `GET /token/{user}[?roles=admin]` returns a token to paste |
| webui | 8088 | test web interface (`tools/webui`) |
| postgres | 5433 | user, password and database `engine` |

The engine does not verify token signatures without `KEYCLOAK_CERT_URL`, so the unsigned tokens of devauth are accepted. Without permissions-v2, only owners and admins have access.

The web interface at http://localhost:8088 takes the token of the selected user from devauth and covers models, deployments with their selections, instances with variables, activities, debug state and the live stream, incidents, messages, and a console for any other route. It passes `/api/` to the engine and `/auth/` to devauth, so the browser talks to one origin. For the live stream it takes the token from the query parameter `access_token`, because a browser cannot set headers on a WebSocket; it is meant for this local setup only.

A walkthrough with the example model (needs `jq`):

```sh
TOKEN=$(curl -s localhost:8090/token/alice)
DEPLOYMENT=$(jq -Rs '{name: "Wait for go", xml: .}' examples/wait-for-message.bpmn \
  | curl -s -H "Authorization: $TOKEN" -H 'Content-Type: application/json' -d @- localhost:8080/namespaces/processes/deployments | jq -r .id)
INSTANCE=$(curl -s -H "Authorization: $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"deployment_id\": \"$DEPLOYMENT\", \"variables\": {\"level\": 21}}" localhost:8080/namespaces/processes/instances | jq -r .id)
curl -s -H "Authorization: $TOKEN" localhost:8080/namespaces/processes/instances/$INSTANCE/debug | jq .
curl -s -H "Authorization: $TOKEN" -H 'Content-Type: application/json' -d "{\"name\": \"go\", \"instance_id\": \"$INSTANCE\"}" localhost:8080/messages
curl -s -H "Authorization: $TOKEN" localhost:8080/namespaces/processes/instances/$INSTANCE/variables | jq .
```

The routes are in `docs/swagger.json`, which API tools such as Postman or Bruno import.

`docker-compose.platform.yml` adds MongoDB, Kafka (on `localhost:29092` for the host), permissions-v2 (8083), device-repository (8084), marshaller (8085), converter, the event role of the engine and `devicesim` (`tools/devicesim`), in the images the platform deploys:

```sh
docker compose -f docker-compose.yml -f docker-compose.platform.yml up --build
```

Sharing then goes through permissions-v2, e.g. `PUT localhost:8083/manage/processes_models/{id}` with the token of the owner; in the namespace `processes` only models are shareable, in `smart-services` all kinds. devauth also takes the messages permissions-v2 sends to developer-notifications and prints them (`docker compose logs devauth`).

Device commands go through the marshaller to the Kafka topic of the protocol handler. `devicesim` answers there in place of platform-connector and the devices: numbers get `NUMBER` (default 21.5), and what a setter receives shows in `docker compose logs devicesim`. `examples/seed-devices.sh` creates a thermostat of alice with a service that reads the room temperature and one that sets the target; `examples/thermostat.bpmn` uses both, with the device selected at deploy:

```sh
./examples/seed-devices.sh
TOKEN=$(curl -s localhost:8090/token/alice)
DEVICE=$(curl -s -H "Authorization: $TOKEN" "localhost:8084/devices/thermostat-1?as=local_id&owner_id=alice" | jq -r .id)
DEPLOYMENT=$(jq -Rs --arg d "$DEVICE" '{name: "Thermostat", xml: ., selections: {
    read: {device_id: $d, service_id: "urn:infai:ses:service:local-get-temperature"},
    set: {device_id: $d, service_id: "urn:infai:ses:service:local-set-temperature"}}}' examples/thermostat.bpmn \
  | curl -s -H "Authorization: $TOKEN" -H 'Content-Type: application/json' -d @- localhost:8080/namespaces/processes/deployments | jq -r .id)
INSTANCE=$(curl -s -H "Authorization: $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"deployment_id\": \"$DEPLOYMENT\", \"variables\": {\"target\": \"23\"}}" localhost:8080/namespaces/processes/instances | jq -r .id)
sleep 3   # two commands, each a round trip through marshaller, Kafka and devicesim
curl -s -H "Authorization: $TOKEN" localhost:8080/namespaces/processes/instances/$INSTANCE/variables | jq -c 'map({(.name): .value}) | add'
```

devicesim also sends an event every 10 seconds for each device in device-repository and each of its services with the interaction `event` or `event+request`, on the device data topic of the service. Numbers swing between 18.5 and 24.5 within two minutes (`NUMBER`, `AMPLITUDE`, `PERIOD`, `EVENT_INTERVAL`); answers to commands carry the same current value. `examples/room-temperature.bpmn` waits until the room is warmer than 23 °C and then until it is cooler than 20 °C; it completes within about two minutes:

```sh
S=urn:infai:ses:service:local-get-temperature
DEPLOYMENT=$(jq -Rs --arg d "$DEVICE" --arg s $S '{name: "Room temperature", xml: ., selections: {
    warm: {device_id: $d, service_id: $s}, cool: {device_id: $d, service_id: $s}}}' examples/room-temperature.bpmn \
  | curl -s -H "Authorization: $TOKEN" -H 'Content-Type: application/json' -d @- localhost:8080/namespaces/processes/deployments | jq -r .id)
INSTANCE=$(curl -s -H "Authorization: $TOKEN" -H 'Content-Type: application/json' \
  -d "{\"deployment_id\": \"$DEPLOYMENT\"}" localhost:8080/namespaces/processes/instances | jq -r .id)
```

`examples/event-loop.bpmn` runs until it is stopped: it waits for every event of the thermostat (one every 10 seconds), counts them, and sets the target temperature to 20 °C when the room is warmer than 23 °C and to 23 °C when it is cooler than 20 °C. It gives the live debugging of the web interface something to show at any time. Deploy it like the room temperature example, with the get service selected for `reading` and the set service for `cool_down` and `heat_up`.

Commands to services that only send events need timescale-wrapper or mgw-last-value and are not part of the setup.

`docker compose down -v` removes the containers with their data.

## Smart services and modules

Smart services are the namespace `smart-services`. Their task types replace the eight module workers:
- `info`, `import`, `export`, `analytics`, `device_repository`: the behaviour of the previous workers, implemented in this repository and checked against their test cases (`pkg/modules/testdata`). Inputs with the prefix `<type>.`, Go templates against the instance variables (`{{.param}}`), `prescript*`/`postscript*` with `variables`, `inputs`, `outputs`, `util`, `deviceRepo`. The script API of both JavaScript environments (module scripts and BPMN scripts) is in [docs/scripts](docs/scripts/README.md), as TypeScript declarations, JSDoc and Ace completion; generated with `go generate ./pkg/scriptdoc`.
- `process_deployment`, `process_deployment_start`: deploy or start processes in the referenced namespace (`processes`) with the token of the owner. The deployment refers to the managing instance (`managed_by`). The engine reports completion with the message `deployment_done_<id>`, which the instance receives at once the next time it waits for it; waiting points name it with `senergy:messageName` (JavaScript). With `prefer_fog_deployment`, the process goes to the first gateway that carries every selected device; if the target namespace is `cloud_only`, it stays in the cloud without an error. Devices a process finds only at runtime, such as targets of a command whose payload a script builds, are given to `devices` as a JSON list of device ids, e.g. `["urn:infai:ses:device:1"]`; the gateway has to carry them as well, otherwise the deployment stays in the cloud. Invalid JSON fails the task, because ignored it would put the process on a gateway its commands do not reach. On a gateway, the deploy task completes once the gateway has the deployment, and the start task once it has started the instance, so that the process goes on only when the user can work with it; the done event follows the completion. `<task type>.wait_for_gateway` (`true`, `false`) decides per task, without it `WAIT_FOR_GATEWAY` (default `true`). A task waits at most `WAIT_FOR_GATEWAY_TIMEOUT` (default `10m`) and then completes as without waiting, with a warning in the log, or with `WAIT_FOR_GATEWAY_ON_TIMEOUT=fail` fails with an incident (default `continue`). A deployment or start the gateway refuses fails the task with its error and without retries. A time (`<element>.time`) or input (`<element>.parameter.<name>`) that is a JUEL expression such as `${timer}` keeps the expression of the model, which the engine converts at deploy and the process evaluates at runtime, as Camunda did; a different expression is rejected, because a deploy parameter is a value.
- `watcher`: checks device selections (or, with `ALLOW_GENERIC_WATCH_REQUESTS`, any request under the HTTP policy of the namespace) at intervals and starts a maintenance procedure on a change.

Configuration: `DEVICE_REPOSITORY_URL`, `DEVICE_SELECTION_URL`, `FLOW_ENGINE_URL`, `FLOW_PARSER_URL`, `IMPORT_DEPLOY_URL`, `SERVING_SERVICE_URL`, plus the options of the workers (`ANALYTICS_*`, `DEVICE_GROUP_*`, `INFO_ADDITIONAL_MODULE_DATA_FIELDS`, `WATCHER_MIN_INTERVAL`, `WATCHER_DEFAULT_INTERVAL`, `WATCHER_DEVICE_GROUP_RECHECK`, `MODULE_HEALTH_CHECK_INTERVAL`, `MODULE_HEALTH_RECHECK_INTERVAL`). A task type is registered only when its services are configured; otherwise a deploy rejects it. `device_repository` needs `DEVICE_REPOSITORY_URL` and `DEVICE_SELECTION_URL` and is registered in the cloud only, as the device-repository of a gateway is a read-only mirror.

API:
- Modules: `GET .../modules?instance_id=&module_type=&key=`, `GET|DELETE .../modules/{id}`. Resources are deleted through an outbox with retries; retention does not delete instances with modules, but trims their history like any other.
- Status of every instance (`status`, `status_message`): `running`, `ready`, `error`, from the run state and the module errors of the hourly health check. A finding becomes a module error only when a check `MODULE_HEALTH_RECHECK_INTERVAL` (5 min) later still has it, so a pipeline whose pod is replaced shows no error; a module with an error is checked again at the same interval. The checks: an analytics pipeline runs, an export exists, the container of an import runs (or, for one without restart, did not fail), a deployment exists and a started instance runs. A confirmed module error is sent once to the owner of the instance, title "Smart-Service-Module Error in <instance>" ("Module Error in" outside `smart-services`), with a copy to developer-notifications; it is sent again only after the module recovered and failed anew.
- Start parameters with options: `GET .../deployments/{id}/parameters`; the engine fills `auto_select_all` fields on start.
- Changing parameters: `PUT .../instances/{id}/parameters`. Every new run removes the modules of the previous one. Loops in the sequence flow are allowed, also in `smart-services`; a namespace with `forbid_cycles` rejects them at deploy.
- Maintenance procedures: `GET .../instances/{id}/maintenance-procedures[/{procedure}/parameters]`, `POST .../{procedure}/start`. Message starts in `smart-services` start only this way, not through `/messages`. What they are for, what a run sees and changes, and why an update starts none: `docs/smart-service-maintenance-procedures.md`.
- Setting and deleting variables, also on ended instances: `PUT|DELETE .../instances/{id}/variables/{name}`.
- Deploy parameters per element: `parameters` on the deployment override inputs, event variables, timers and start defaults.
- Used resources: a version names the process models, flows and import types of its module tasks (`used_resources`) and what of them changed or was deleted since the deploy (`changed_resources`). The check runs every `RESOURCE_CHECK_CYCLE` (default `1h`, `off` switches it off) against `FLOW_REPO_URL` and `IMPORT_REPOSITORY_URL`. `GET /namespaces/{ns}/resource-usage/{kind}/{id}` counts the versions and instances that use a resource; only an admin deletes a model in use, with `?force=true`.
- Instances per version: `GET .../deployments/{id}/instance-count?version=` (administrators of the deployment).

## Debugging

- `GET .../instances/{id}/debug`: current state with active elements, reasons for waiting, variables, open incidents and pass counters of elements and sequence flows. Large values are cut; `GET .../instances/{id}/variables/{name}` returns them one by one.
- `GET .../instances/{id}/live`: WebSocket with snapshot, deltas and final state; `after=<seq>` resumes after a disconnect. The token comes in the `Authorization` header or, for browsers, as subprotocols `new WebSocket(url, ["bearer", token])` (the answer names only `bearer`) or as the first message `{"type":"auth","token":"..."}`. The browser forms count only with `KEYCLOAK_CERT_URL`, because their token does not pass Kong as header and the engine verifies the signature itself; with the URL set, the stream verifies a header token too, independent of `VERIFY_TOKENS`. On the platform Ladon reads the token only from the header, and the NGINX ingress in front of Kong drops the upgrade headers; browsers therefore reach the stream through an own ingress past Kong, which routes only the live path to the engine, as device-waiting-room and the notifier do (rancher-2-defs, `processes/automation-engine/environments/prod/ingress-live.yaml`). The stream sends a ping every 20 seconds, so that a proxy does not close it while nothing happens.
- `GET .../instances/{id}/history?seq=|time=`: the state after a step of the history, reconstructed from full states and activities; `first_seq` names the earliest step that can still be reconstructed.
- `GET .../instances/{id}/event-evaluations?element_id=`: evaluations of a device event, reconstructed from the values in Timescale, next to the actual correlations. Needs `TIMESCALE_WRAPPER_URL`, `DEVICE_REPOSITORY_URL` and `AUTH_ENDPOINT` (token of the owner); the same values allow `evaluate_events=true` on the debug state and on the live stream.
- In the Go client: `client.Follow` merges snapshot and deltas and resumes after disconnects, `client.OpenHistory` steps through the history.

Several replicas need no sticky sessions: every write operation of an instance lands in the change stream (table `changes`), Postgres announces it through LISTEN/NOTIFY, SQLite is polled.

## Tracing

As in the other platform services, through `gin-middleware/otelx`:
- Incoming requests take over the trace context and baggage of the caller; otelx puts `user_id` and `username` from the token into the baggage.
- Requests to platform services (permissions-v2, notifier, import-deploy, HTTP answer targets of device commands) carry trace context and baggage on. They are not passed to device-selection, device-repository and marshaller, whose clients take no context.
- The task type `http` passes nothing on: its targets lie outside the platform, and the baggage contains user ids.
- Every execution of a task and every evaluation of a device event is a span of its own; instance, deployment, namespace and owner are in span and baggage as `automation_instance_id`, `automation_deployment_id`, `automation_namespace` and `user_id`. Execution runs in the background, so its span starts a trace of its own instead of hanging off the starting request.
- Log entries with context (`InfoContext`, ...) carry the baggage and become events of the span.

## Roles

The same binary runs in two roles, scalable separately and bound to the same database:
- `ROLE=engine` (default): API, execution, tasks, schedules.
- `ROLE=event`: event worker. Reads the event descriptions from the database, subscribes to the related device data topics in the consumer group `EVENT_CONSUMER_GROUP` and correlates matches directly. Needs `KAFKA_URL` and, for the evaluation, `DEVICE_REPOSITORY_URL` with the `AUTH_*` values; unmarshalling runs in the process. If device-repository is not reachable, a QoS 1 message is read again instead of being reported to the owner.
- `EVENT_CORRELATION_WORKERS` (default 4): how many deployments the event role correlates with one message at the same time; the descriptions of one deployment stay in their order, and the message is committed when all are handled. Each worker holds a database connection while it correlates, besides the up to 20 evaluations of QoS 0 events, so `POSTGRES_MAX_CONNS` of the event role should leave room for them. 1 correlates one after the other, as before. Gateways always correlate one after the other.

## Scripts that end the process

Scripts run on goja, which recurses natively over values a script builds: a built-in assigned as `toString` (`var o = {}; o.toString = String.prototype.trim; String(o)`) or an array nested a million times ends the process with `fatal error: stack overflow`, which no `recover` catches. The trigger of the script, a due timer, a job, an automatic restart or an uncommitted Kafka message, would run it again after every restart. With `SCRIPT_CRASH_DIR` the engine records which script runs on which goroutine, and the next start stops the one the Go crash report names:
- a script of an instance (script task, mapping, condition, timer, message name, pre- or postscript of a module task): an incident at its element; if the crash happened in an automatic restart after an incident, the restart is cancelled. The deployment version is quarantined, unless a newer one is active, and its other running instances get an incident too: they would run the same script at the element, also one a mapping assembles at runtime, which no fingerprint catches;
- the condition of a device or import event: the condition is no longer evaluated (`suspended` of the event description), and the instances waiting for it, and those reaching it later, get an incident;
- the expression of a start timer, or a script of an instance whose creation the crash rolled back, e.g. started by a message or a timer: the deployment version is quarantined and the deployment disabled, also when it is created only after the crash, as when a gateway applies it again. A quarantined deployment evaluates no start timer expressions.

The script itself goes on a blocklist (`GET /blocked-scripts`, admins only), also when its unit is gone since, and the replica that adds it logs at level error the process, the task and the owner it came from. `SCRIPT_FINGERPRINT` decides what counts as a copy:
- `text` (default): the text without `//` comments, the spaces before them and lines that held only a comment, and without blank space around the script; everything else counts as written, also indentation and spacing. A `//` counts as a comment only at the start of a line or after a space or tab, and with no quote and no slash after it on the line, so that `//` in a string, a regular expression or a URL is never taken for one. A fingerprint costs about 0.3 us for a short script and 3 to 7 us for 5 KB, once per script and process.
- `tree`: the syntax tree goja parses, without positions: comments, whitespace, inserted semicolons and redundant parentheses do not count, names and literals as written do. It costs a parse per script, about 0.5 ms for 5 KB.

Entries keep their source, so that they still match after the setting changed. A deployment with a copy is refused, also when a deploy parameter brings it in, a model with one gets a hint on save, and a copy no longer runs, in BPMN scripts and in module scripts. The stored deployments are searched for copies: a deployment whose current version has one is quarantined, the running instances of every version with one are stopped with an incident, and conditions with one are suspended. A deployment a smart service created through a module (`managed_by`) also stops that smart service instance, also when the crash rolled the deployment back, or cancels its automatic restart if it waits for one, and every deployment it manages is quarantined with its running instances stopped. Replicas take up new entries within 5 seconds; `DELETE /blocked-scripts/{fingerprint}` removes one, which is logged at level warning.

The deployment is marked faulty, which pauses automatic restarts, and its owner is notified. `POST /namespaces/{ns}/deployments/{id}/reset-restarts` lifts all of it but the blocklist. An update evaluates a suspended condition again and clears the faulty mark; a quarantine it lifts only with a newer version than the quarantined one, so that applying the same version again does not run the script. Enabling a quarantined deployment lifts the quarantine too. A death without crash report, such as an OOM kill or SIGKILL, stops nothing. goja would read the file a `//# sourceMappingURL=` comment names before a script runs, `file:///dev/zero` until the memory runs out; the engine therefore compiles every script without source maps. A script whose syntax tree is deeper than 5000 levels, e.g. a chain `a + a + ... + a` of that length, is refused before goja compiles it: its compiler recurses over the tree and would overflow the stack already when a model is validated. The brake works per process: with several replicas, each may crash once on the same script before its next start stops it. The directory belongs to one process, which locks it; a second process on it runs without the brake, and `automation-engine migrate` does not use it. It has to survive a container restart, e.g. an `emptyDir`, on a gateway the volume of the module. With the brake on, the stack of a goroutine is capped at 256 MB, so that an overflow ends with a report before the container's memory limit. An empty `SCRIPT_CRASH_DIR` disables the brake.


### Patched goja

The engine runs on a copy of goja with patches of its own: `go.mod` replaces `github.com/dop251/goja` with `third_party/goja`, so that the import path stays and the build needs nothing else. The copy is the version `go.mod` requires with the patches in `third_party/goja-patches` applied, which `third_party/goja.sh` builds; CI fails if the committed copy differs from that. To change goja, edit the copy, run its tests there (`cd third_party/goja && go test .`), and save the edits as the next patch with `third_party/goja.sh save <name>`. To update goja, change the version in `go.mod` and run `third_party/goja.sh`; a patch that no longer applies stops it. `goja.EnginePatches()` names the applied patches, and the engine refers to it, so that it does not build with goja unpatched. The patches:
- `native-depth`: goja's own Go code recursed without a bound over values a script builds, e.g. a native as an object's own `toString`, a nested array turned into text or JSON, a long prototype chain, a `yield*` chain or a deep value exported to Go, and overflowed the goroutine stack, which ends the process. A counter at each such recursion ends the run with a `*goja.StackOverflowError` past 10000 levels (`SetMaxNativeDepth`); chains of proxies and bound functions longer than that are refused when created. The call limit counts JavaScript frames only and did not see it.
- `regexp-timeout`: a regular expression that needs backtracking runs on regexp2, which ignores the interrupt of the script timeout; `/^(a+)+(?!x)$/` against 32 a's and a b ran for minutes and reported no match when it gave up. Past the timeout the engine sets, one second per match, the run ends with a `*goja.RegExpTimeoutError`. Neither error can be caught by the script.
## Gateway (fog)

With `MODE=fog`, the same binary runs on a gateway, as the only container of the process module and with SQLite:
- Device commands go to `command/{local device id}/{local service id}` of the gateway broker (`MQTT_BROKER`, e.g. `tcp://broker:1881`); answers come through `response/#`, errors through `error/command/#`, recognised by the prefix `LOCAL_COMMAND_PREFIX` (default `automation-engine-`).
- Device events come from `event/#`; the event role runs in the same process. The connection state of devices comes from `device-manager/device/+` and its last will `device-manager/device/+/lw`, the state at start and the task `device_connection` from `GATEWAY_DEVICE_MANAGER_URL`, see `docs/device-connection-state.md`.
- `DEVICE_REPOSITORY_URL` is the device-repository mirror of the gateway, without a token; marshalling happens in the process.
- `LAST_VALUE_URL` is mgw-last-value, for services that only send events.
- `NOTIFIER_URL` points to the cloud proxy (`http://{gateway}/notifications-v2`; the engine appends `/notifications`).
- `NETWORK_INFO_URL` is the network at the cert-manager of the cloud proxy (`http://{gateway}:8080/api/network`). Its `user_id`, the user the certificate of the gateway names, owns every deployment and instance on the gateway, also those received before (FOG-11); the engine reads it every minute. The cloud proxy sends the token of that user, and the notifier accepts notifications only for the user of the token. Without the setting, or while the gateway has no network, the gateway keeps the owners the cloud sent. In the cloud the setting is rejected.
- `STORAGE_BUDGET` limits the database, in bytes or with a unit (`500MB`, `1GiB`, `1.5GiB`; B, kB, MB, GB, TB in powers of 1000, KiB, MiB, GiB, TiB in powers of 1024). The default in the fog is 1 GiB, a negative value means unlimited. From 80 %, the history is trimmed beyond retention, oldest entries first, down to 70 %, with one warning per day. If the disk is full, execution stops and `/ready` reports an error until writing succeeds again.
- The local API is read-only and needs no token; deployments, starts and stops come from the cloud through the synchronisation.
- Namespaces come from the cloud with the deployments (NS-10). Whether a namespace may run on gateways (`cloud_only`) is decided in the cloud; the gateway runs what it receives and stores the setting without acting on it.
- `HTTP_ENABLED` (`true` or `false`) makes the HTTP policy of the gateway its own: it replaces the fog policy of every namespace from the cloud, so that the owner of the gateway decides what processes may call (the gateway module offers it as settings). With it, `HTTP_ALLOW_HOSTS`, `HTTP_DENY_HOSTS` (host names, `*.example.org` for subdomains), `HTTP_ALLOW_NETWORKS`, `HTTP_DENY_NETWORKS` (CIDR), `HTTP_ALLOW_PORTS` (comma separated each), `HTTP_TIMEOUT` (default `10s`) and `HTTP_MAX_RESPONSE_BYTES` (default 1 MiB). Deny lists win; without allow lists every target no deny list names is allowed. Unset, the namespace decides, by default targets in the local network only. In the cloud the setting is rejected, there the namespaces decide.
- `LEGACY_IO_POSTGRES` (DSN of the Postgres of process-io-worker of the old process module) takes over its values once on the first start, trying again with growing pauses while that Postgres is not reachable yet (the start waits up to two minutes for it, then the attempts go on in the background); values of instances are dropped, because the instances from Camunda do not continue. `LEGACY_IO_OWNER` sets the owner of the values, because the Camunda of the gateway knew no platform users. Deployments and starts of the gateway come from the cloud, which takes them over from process-sync during the migration.

Images exist for `linux/amd64` and `linux/arm64`, not for `arm/v7`. The Dockerfile compiles on the platform of the build host for the target platform, so arm64 needs no emulation.

## Synchronisation with gateways

In the cloud, `SYNC_MQTT_BROKER` connects the engine to the broker the gateways reach through mgw-device-cloud-connector. Deployments for a gateway are created through the same API with `network_id` (the hub id) and run there, not in the cloud; the cloud starts, stops and deletes the instances of a gateway, the gateway reports their state. The replicas share the messages of the gateways (`SYNC_SHARE_GROUP`); the protocol acknowledges and resends by itself (`SYNC_RESEND_AFTER`), gateways without contact since `SYNC_OFFLINE_AFTER` count as offline, and after `NETWORK_CLEANUP_MAX_AGE` their data is removed. `GET /networks` shows contact, versions and backlog per gateway, `GET /networks/{id}` the desired and the actual state per resource. permissions-v2 checks the rights on gateways (topic `hubs`: `rx` to read and start, `a` to deploy). Deployments and instances of a gateway belong to the owner of its hub in device-repository (`owner_id`), whoever deploys or starts them; another `owner` is rejected, and after the start the engine gives existing ones that owner (FOG-11). Whoever deploys or starts there without being that owner gets the rights `gateway_creator_rights` of the namespace on the new resource in permissions-v2 (default `rwa`), which the engine evaluates for resources of gateways also in namespaces that do not share deployments and instances. The protocol is described in `pkg/fogsync/protocol.go`.

Namespaces with `"cloud_only": true` run only in the cloud: creating or updating one of their deployments with `network_id`, and preparing one for a gateway (`network_id` on `prepare`), is rejected with 400 naming the namespace. `smart-services` sets it, so smart services never run on a gateway; the processes they deploy into `processes` may. `processes` and every namespace without the field may run on gateways. If a namespace becomes `cloud_only` while it has deployments on gateways, the change is accepted and, as with other rules of a namespace, existing deployments are not checked again: they keep running, start, stop and can be deleted, but an update is rejected; the engine logs their ids with the change.

Debug routes and the live endpoint of a gateway instance ask the gateway through the same protocol and wait at most `SYNC_CALL_TIMEOUT` (default 10 s). If it is not reachable, the debug state answers with the last reported state and `offline: true`, the other routes with 503.

Deleting a deployment or instance of a gateway, removing the module that created it and deleting its owner all reach the gateway through the desired state. Restarts after an incident are the gateway's own; the cloud shows the planned time but never runs a gateway instance. A start the gateway refuses ends the instance in the cloud with an incident naming the gateway and its error, with a notification to the owner if the deployment has `notify`; the health check of a smart service that started it then reports a module error. Schedules start instances in the cloud and are rejected for deployments of a gateway. While a gateway is offline, retention and storage budget keep every instance whose end the cloud has not acknowledged, however long it takes; the change stream keeps the latest entry of each such instance. The cloud serves gateways of an older protocol version within `SYNC_PROTOCOL_WINDOW` in their version; a change of the protocol therefore updates the cloud first.

Switching deployments off: `PUT .../deployments/{id}/disabled` with `{"disabled": true}` stops running instances; after that the deployment starts nothing, not through messages and schedules either, until it is switched on again. Cloud deployments only.

Namespaces from `NAMESPACES` are created only if they do not exist yet; after that, `PUT /namespaces/{ns}` manages them (admins). A `smart-services` namespace stored by an earlier version lacks `cloud_only`; the schema migration 12 sets it once, and an admin may change it afterwards. An own `NAMESPACES` list replaces the defaults and has to set `cloud_only` for `smart-services` itself.

## API

OpenAPI in `docs/swagger.json` and `docs/swagger.yaml`, generated with `go generate ./...` from the Go types in `pkg/model` and the annotations in `pkg/api`. Regenerate after changes to the API or the types and check the files in.

The running engine serves the document under `GET /doc`, where api-docs-provider collects it from every service behind Kong for API Docs and the API Playground of the web-ui. The provider groups Kong routes by host and port and ignores the path of a Kong service, so the document also appears under the prefixes of the old APIs (`/process/engine`, `/smart-services/repository`, ...), whose Kong services point to the same port with a path below `/deprecated/`; their paths do not fit there. Accepted on 2026-10-27 rather than changing the provider; the entry under `/automation-engine` is the valid one and contains the `/deprecated/` routes.

A model or a deployment of BPMN sent without `bpmndi:BPMNDiagram` is stored with a generated one, so that the designer can show it: flow nodes in layers along the sequence flows, lanes as bands, participants of a collaboration as pools, boundary events on the lower edge of their activity, a subprocess with content collapsed with a diagram of its own. Annotations, data objects and message flows get no position. A model with a diagram is stored as sent.

A model or deployment version stored without SVG gets one drawn from its diagram (`pkg/bpmn/svg.go`), so that lists and exports show a picture; an SVG the client sends is stored as sent. The drawing follows the designer (bpmn-js) but uses symbols of its own, and every element carries `data-element-id`. A generated SVG starts with `<!-- generated by automation-engine svg generator v<n> -->`; raise `bpmn.SvgGeneratorVersion` with every change to the drawing, so that older generated SVGs can be found (`bpmn.GeneratedSvgVersion`) and drawn anew. Versions stored before get their SVG in the housekeeping, 50 per pass and table, once per start of the engine; a version that cannot be drawn stays without. To undo, set `svg = ''` in `model_versions` and `deployment_versions` where `svg LIKE '%generated by automation-engine svg generator%'`.

AsyncAPI 3.0.0 in `docs/asyncapi.json`: the Kafka topics and MQTT topics the engine reads and writes (device commands, device and import data, platform signals, gateway, synchronisation). Also generated with `go generate ./...`, by `docs/asyncapi-gen`; the payload schemas come from the Go types of the messages, the topic names from the defaults of the configuration. Unlike other platform services, there is no conversion from 2.4.0 by hand, and CI checks the file as it does the OpenAPI.

A deployment made from a model names the newest version of the model as `model_latest_version` on reads; `POST /namespaces/{ns}/deployments/{id}/model-update` creates a new version of the deployment from it with the selections, parameters and settings the deployment has, running instances restarted on it unless `update_strategy` says otherwise (SNRGY-5180). The deploy routes of the format version 3 (`/deprecated/deployment/v3/deployments`, `/deprecated/fog-deployment/deployments/{networkId}`) take the model the dialog deployed as query parameters `model_id` and `model_version`; the deployment keeps the reference while the BPMN of the dialog stays its content.

Go client in `pkg/client`: `client.New(url)` for a running server, `client.NewTestClient(ctx)` for tests without network and containers; both implement the same interface.

## Models from Camunda

`POST /namespaces/{ns}/convert` rewrites a model written for Camunda 7 into the format of the engine without storing anything (MIG-04). JUEL becomes JavaScript (a single expression keeps its type, text with expressions becomes a template literal in which `null` is empty as in JUEL; the operator `empty` becomes a check written into the model that is true for `null`, an empty text and an empty list or map), Groovy with `println` becomes `log`, the topics `pessimistic`, `optimistic`, `process_io` and those of the modules become task types, the `http-connector` becomes the task type `notification` (target `notification` of the old process-deployment) or `http`, message names like `${done_event}` become `senergy:messageName`. The answer names what was rewritten, what has to be checked by hand and what is not supported (`mail-send`, conditions without a language), plus the findings under the rules of the namespace. Known differences to Camunda: a string `"false"` is a boolean in JUEL for `== false`, in JavaScript it is not; integral doubles appear in texts as `30` instead of `30.0`.

`/convert` is not needed before a deploy: deploying (create and update, by `xml` or by `model_id`), `prepared-deployments`, `validate` and saving a model convert on the fly. The rewrite itself tells the formats apart: a model in the format of the engine contains nothing it rewrites and stays byte for byte as it is, with an empty report; of a mixed model only the old parts are rewritten. Models are stored as they are submitted, because the designer of the web-ui recognizes device tasks by `camunda:type="external"` with `camunda:topic` and could not edit a converted model. The deployment version holds the converted BPMN, and the answer of the create or update names in `conversion` what was rewritten and what to check; it is not stored. Parts that cannot be converted reject the deploy with a validation error naming them. Saving and validating answer with the issues of the converted model and a hint (`"hint": true`) that the model is converted at deploy; hints do not keep a model from deploying. The payloads of device tasks of the old designer stay as they are: the engine reads their version 0 (function, aspect object, `device_class`, `characteristic_id`, `input`, `retries`; `label` is ignored) as the external-task-worker did. A version 2 payload with a device selected at deploy goes out as version 3, as process-deployment deployed it: the marshaller then finds the content variable by function and aspect, which the marshalling by characteristic of version 2 cannot when the characteristic is not set at the variable itself. The result is a list in both versions.


## Migration from Camunda

`automation-engine migrate` takes over the data of the old services (MIG-01 to MIG-09). The engine is configured as for operation (`-config`, environment); it needs `permissions_v2_url` and `auth_endpoint`, because the tool writes as admin and transfers rights. The sources:

- `MIGRATE_MONGO_URL`: the MongoDB of the old services; databases by the names of the platform, changeable with `-db-*`.
- `-camunda`: base URLs of the Camunda engines of the processes (all shards), each up to `/engine-rest`; `-camunda-user` and `MIGRATE_CAMUNDA_PASSWORD` for basic auth, or, with an empty `-camunda-user`, the credentials in each URL. The report names the engines without them. The Camunda of the smart services is not a source: designs, releases and instances come from the MongoDB of smart-service-repository, and its deployments would only show up as deployments that exist only in Camunda.

Without `-apply`, it is a dry run. A run creates only what is missing, keeps ids and derives necessary new ids from the old ones, so it can be repeated. The report names per step what was taken over, planned, already present, skipped, left to decide or failed; exit code 0 means complete, 1 open or partial, 2 not run. Left to decide are resources without a valid owner (`-owner old=new`), models with unsupported parts (e.g. `mail-send`) and deployments that exist only in Camunda (`-camunda-only <ids>`). `-no-restart` only lists running instances instead of restarting them; with `-json`, the report comes as JSON. For every model and every rewritten deployment the report also lists the findings of the rewrite with the kind `model`: `rewritten` (e.g. `R/P1D` became `P1D`), `check` (to look at by hand) and `unsupported`; for a model, they say what the conversion at deploy would do. They do not change the exit code, an unsupported part already leaves its deployment to decide.

Models stay in the format of the old designer, with the issues of a save; deployments are rewritten and keep their reference to the model when owner and BPMN match. Running instances restart with the current values of the variables named like the start fields. The business key becomes the instance id only if no other running instance, fog start or earlier step of the run has it; otherwise the id is generated from the Camunda id and the report says why. A later run keeps the ids of an earlier one: an instance that already exists under its key is recognised by owner, deployment, start time (read from the Camunda history) and start values, and is not restarted again; if that does not tell several candidates apart, none of them is restarted and they are left to decide. IO values follow their instance in key and binding; values of ended instances are dropped.

Smart service designs become models in the namespace `smart-services`, the releases of a design the versions of one deployment with the id of the newest release. Instances whose setup has ended are taken over with their modules and variables and not run again, because that would create every module a second time; an instance still in setup restarts. Delete references of modules to process-deployment and process-sync become deployments and instances of the engine, other URLs stay; a reference by a business key that several instances had keeps its URL and is left to decide. What process-sync holds for gateways becomes a deployment and a start of the network and runs as soon as the gateway has the engine; the owner is the one administrator of the hub or the one named with `-owner network:<id>=<user>`.

## Moving gateways into a new cloud

A gateway with process module v2.x keeps its deployments in SQLite and runs them; a new, empty cloud deletes nothing there, but drops the instances the gateway reports, because it does not know their deployments. Two steps take them over with ids and versions, without a new deployment on the gateway (SNRGY-5066); mgw-migrate runs both.

`automation-engine export-gateway [-sqlite <path>]` writes the deployments of the gateway as JSON to stdout (format `automation-engine-gateway-export`, version 1, the types of `pkg/model`): namespaces, every deployment with all its versions, event descriptions and device groups, and for diagnosis what the gateway applied of its former cloud. The path is the flag, else `SQLITE_PATH`, else `/root/data/automation-engine.db`. It opens the database read-only and migrates nothing, so that it runs in a throwaway container beside the module, with the volume mounted read-only: `docker run --rm --network none --volumes-from <container>:ro <image> export-gateway`. While the module writes, WAL mode gives a consistent state; with the module stopped, the database is read as immutable. It reads every schema from process module v2.0.0 (migration 12) on, and columns of later migrations read as their default. Errors go to stderr with an exit code other than 0. The image carries the label `org.senergy-platform.automation-engine.export-gateway=1`, and the binary ends with exit code 2 on an unknown subcommand instead of starting an engine.

`PUT /networks/{id}/import` (admins) takes the document unchanged. Deployments belong to the owner of the hub in device-repository (422 if it does not know the hub; another owner in the export is replaced and named in the report). Namespaces come from the configuration of the cloud; deployments of unknown and `cloud_only` namespaces are skipped. A deployment whose id exists stays as it is; the others are written with id, version, all versions, event descriptions and device groups and desired on the gateway in the version it runs, so that the gateway only replaces their event descriptions. Not through the regular deploy: that starts at version 1, which the gateway ignores now and for every later change. Missing process models of the created deployments are created from the deployment versions, one model version per model version; of an existing model only missing versions are added. That includes models deleted in the former cloud: a deletion only marks the deployments in the cloud (`model_deleted`), the gateway never learns of it, and the former cloud, which knew it, is gone. Such a model comes back unpublished, owned by the owner of the hub, and can be deleted again. The gateway then sends all its instances again: the import sets the position of its change stream back and tells the gateway at once. Everything runs in one transaction, and a second import creates nothing. A gateway keeps only the versions it applied, so a version a later one overtook is missing there and after the import. Query parameters:

- `dry_run=true`: the same report without writing.
- `create_network=true`: creates the network if the cloud has never heard from the gateway, with the import as its last contact. Without it, the first contact of the gateway creates it; a network created with no contact at all would be removed after `NETWORK_CLEANUP_MAX_AGE` together with the imported deployments.

## Tests

```sh
go test ./...          # with the container variants of the integration tests
go test -short ./...   # without them, as CI runs
```

Store and engine tests run against SQLite and against Postgres in a container (testcontainers). Without a container runtime, the Postgres variants are skipped; `AE_TEST_POSTGRES=off` switches them off. The comparison of the rewrite with Camunda 7.24 (MIG-05) and the readers of the migration start Camunda and MongoDB in containers as well; `AE_TEST_CAMUNDA=off` and `AE_TEST_MONGO=off` switch them off. `AE_BPMN_EXPORT_DIR=<directory>` additionally checks parser and rewrite against exported models.

`pkg/integration` plays through the usual user flows over HTTP against a complete server: a process from model to completion, a schedule with switching off and on, an incident repaired through a new version, values through process-io, the path of the web-ui through the `deprecated/` routes, a smart service from design to upgrade and a smart service that manages a process. The event scenarios additionally start an event role of their own on the same database: a waiting process continued by a device or an import (with conversion from kelvin to celsius), and starts by the devices of a group, which stay away while the deployment is switched off. The tests of the other packages check single features. Every scenario runs twice: `fakes` with stand-ins in the process (permissions-v2 in the process, SQLite, for the events a Kafka stand-in and a fake for device-repository, import-deploy, import-repository and Keycloak) and `containers` against the real dependencies in testcontainers (Postgres, MongoDB, Kafka and the `:dev` images of permissions-v2, device-repository, import-repository and import-deploy; Keycloak and Rancher stay stand-ins, because the services do not verify signatures in tests and import-deploy would otherwise start import containers). The containers start once per test run and are shared; without Docker, the variant fails instead of skipping itself. `go test -short ./...` skips the container variants; that is how CI runs.

### Soak test (LONG-15)

`pkg/soak` runs a gateway engine with a cloud engine in the same process under steady load: the cloud starts instances of a process that waits for a device event, queries a device, waits one second and writes a variable of about 1 KiB; simulated devices answer through the broker of the gateway and send events. The connection to the cloud drops at times. At fixed intervals, the size of the database, the used space, heap, goroutines, open files, instances and the backlog of the synchronisation land in a CSV.

Without `SOAK_DURATION`, it runs for 5 s in the normal suite and only checks that all started instances complete. From 30 min on, it additionally checks that the resources stop growing after settling: database file, heap, goroutines and open files in the last quarter against the second. The median of the used space in the last quarter has to stay below the budget; peaks above it are allowed, because the budget is enforced only per cleanup round and instances stay after an offline phase until the cloud knows their end.

On an arm64 gateway, as a pre-built test binary:

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go test -c -o soak.test ./pkg/soak
# on the gateway
SOAK_DURATION=72h SOAK_DIR=/data/soak ./soak.test -test.run TestSoak -test.timeout 0 -test.v
```

Variables: `SOAK_DURATION`, `SOAK_DIR` (databases and report, default a temporary directory), `SOAK_REPORT` (CSV, default `SOAK_DIR/soak.csv`), `SOAK_SAMPLE_INTERVAL`, `SOAK_STARTS_PER_SECOND` (default 2), `SOAK_EVENT_INTERVAL` (default 500 ms), `SOAK_STORAGE_BUDGET` (default 32 MiB; the change stream and receipts are cleaned up only after 1 h and 24 h, a budget that is too small leaves no history), `SOAK_OFFLINE_EVERY` and `SOAK_OFFLINE_FOR` (default a quarter and a fortieth of the duration). `SOAK_MQTT_BROKER` with `SOAK_MQTT_USER` and `SOAK_MQTT_PASSWORD` uses a real broker instead of one in the process; the synchronisation then runs over its topics `processes/cmd/...` and `processes/state/...`, so use it on a gateway without a running mgw-device-cloud-connector, otherwise the messages reach the real cloud. Marshaller and device repository are simulated in the test; what is measured is the behaviour of the engine over time, not the conversion of values.
