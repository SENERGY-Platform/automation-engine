# Open items outside this repository

Collection point for tasks and questions that concern other repositories, operations or the platform configuration. They are gone through together once all milestones are done. Until then, new items are added here, not scattered across `PLAN.md`.

Every item names its occasion (requirement id or milestone) and is either a **task** (what has to be done there) or a **question** (what has to be settled before anyone acts). Done items are checked off, not deleted, until the list as a whole is through.

## Rollout (2026-10-22)

The engine runs on ses-prod-rke2 (`processes/automation-engine` in rancher-2-defs, v0.1.5, two engine and two event pods, central Postgres) and has replaced the Camunda stack:

- Kong: `/automation-engine` for the new API; the old routes, `/process-sync` and `/process-fog-deployment` included, are served by `deprecated/` through the service path. Ladon allows `/automation-engine` for every client and role that had the process routes and denies `/users` and `PUT`/`DELETE /namespaces/{ns}` to `full_user`.
- Migrated (three runs of the job in `processes/automation-engine/migration`): 216 models, 73 deployments, 47 running instances restarted, 30 gateway deployments with 24 starts, 84 designs, 219 releases, 47 smart service instances with their modules and variables.
- The old services stood at zero with their databases (`automation-engine-off.yaml` per overlay) until 2026-11-02, so that removing the patches and the Kong redirect would have restored them; see the next paragraph. fog-processes keeps running for gateways with the old process module where it is still deployed.

Since 2026-11-02 this cluster is unavailable, and the platform moves to a replacement cluster (rancher-2-defs branch `senergy`). The old process stack with its databases, ArgoCD applications and the migration job is removed from rancher-2-defs (`f2824017` on `master`, merged into `senergy`); a rollback to Camunda is no longer possible. fog-processes is removed on `senergy` only (`b9da12b2`). The engine is entered there with v0.23.1 (2026-11-02) and v0.24.0 (2026-11-03); whether ArgoCD synced it is not checked yet.

- [ ] **Question (operations):** Does the replacement cluster get the engine's Postgres from the old one? Without it, the migrated models, deployments, instances and designs are gone, and the leftovers of the migration below no longer apply; with it, they do. The old Camunda and Mongo data does not come over either way.

Left over from the migration, to decide or to tell the owners:

- [x] 3 smart service designs with a loop in the sequence flow were rejected by `forbid_cycles` of `smart-services`. Decided: smart services may loop; the stored namespace was changed through the admin API and a fourth run migrated their releases, 2 instances, 72 modules and 14 variables.
- [x] The design Surplus Charging (jonah) used the JUEL operator `empty`, which the conversion translates since v0.3.0; a fifth run migrated both releases and the instance with its 3 modules.
- [ ] 2 designs "Thermostatsteuerung nach Lüftungsverhalten" (owners shared-resources-prod and shared-resources-test, from platform-content) are left out with all their releases because of a Groovy script beyond `println` in `Task_12pf9lz`; 3 instances with 13 modules and 27 variables are not migrated (one of jonah, two "content-standing" of shared-resources-test). The script has to be rewritten in platform-content; 2 deployments with `mail-send` and their schedule; 2 deployments whose device selection is missing or whose device no longer exists; 21 deployments only in Camunda, all without instances or timers, not migrated.
- [ ] 1 module of the old watcher keeps its URL (MIG-01).
- [ ] transfer of platform-content (SNRGY-5010): the owner changes it calls are served since v0.4.0. Two things in transfer itself do not fit the engine yet: it refuses a design whose releases are not all uuids, while the older versions of a release are `<id>:v<n>` here; and it reads and writes the rights of the review on the topics `processmodel` and `smart_service_releases`, while the engine checks `processes_models` and `smart-services_deployments`, the latter once per deployment for all its versions. Until transfer moves over, the rights it sets have no effect in the engine; the previous owner keeps their entry, the review group gets none.
- [ ] An instance of `pv_auto` ended in an incident in the script `event_location` (`JSON.parse` of an object); not yet clear whether the model or a difference to Camunda is the cause.
- [ ] Events that arrive while the event role restarts can be missed (once each in canary and snowflake-canary during rollouts).
- [ ] moses has no image with `deployment_id`: its CI stops at the vulnerability gate (Go 1.26.9, GO-2026-6809 fixed in 1.26.10). The engine still sends `process_definition_id`.
- [x] `process-engine-prod` in ArgoCD had failed for a while on a forbidden change of the StatefulSet `engine-db`; wrapper and engine were scaled to zero by hand. The application is removed with the old stack (`f2824017`).

## Prepared in other repositories

Feature branches, each forked from the default branch. Since 2026-10-22 all of them are merged and deployed (user-management v0.1.0, canary and snowflake-canary v0.1.0, device-selection v2.1.0, senergy-platform-connector v0.2.0, lorawan-platform-connector v0.0.45, web-ui v0.49.0, mgw-module-repository `main/process` v2.0.0 with the engine v0.1.5), except moses (merged, no image, see Rollout) and device-command (not changed). The column "Before merging" keeps what was open at the time.

| Repository | Branch | Open item | Changes | Tests | Before merging |
|---|---|---|---|---|---|
| user-management | `feat/automation-engine-user-deletion` (`cc7c427`) | user-management: dry run and delete at the engine (SEC-14) | Deleting a user asks `GET /users/{id}/dependents` before the `user` message goes out and rejects with 412 listing the dependants; then `DELETE /users/{id}` at the engine before any other service (409 stops the deletion). The process-scheduler call is removed (the engine deletes schedules). Config `AUTOMATION_ENGINE_URL` (empty or `-` skips), `PROCESS_SCHEDULER_URL` removed. Files: `pkg/ctrl/automationengine.go` (new), `pkg/ctrl/user.go`, `pkg/ctrl/events.go`, `pkg/configuration/config.go`, `config.json`, tests. | new unit test green; `TestUserDelete` does not run because the `dashboard:latest` container fails at start, already on master | Set `AUTOMATION_ENGINE_URL` in the deployment; the engine is called with an unsigned admin token, so with `KEYCLOAK_CERT_URL` in the engine a signed client token with role `admin` is needed; fix the dashboard container of the test separately |
| process-model-repository, analytics-flow-repo-v2, import-repository | none, configuration only | Ask the engine who uses a resource before deleting it (SMS-15) | No code change: all three call `{url}/resource-usage/{kind}/{id}` and expect `releases` and `instances`, which `/deprecated/smart-services/resource-usage/{process-models\|flows\|import-types}/{id}` answers in the same format. The new API (`/namespaces/smart-services/resource-usage/...`) answers with `versions` and would make every delete fail. process-model-repository is replaced by the engine after the redirect anyway. | – | Set `SMART_SERVICE_REPOSITORY_URL` (process-model-repository, analytics-flow-repo-v2) and `smart_service_repo_url` (import-repository) to `http://<engine>/deprecated/smart-services` when smart-service-repository is shut down |
| cost-calculator, opencost-wrapper | none, configuration only | Command costs from the engine pods (TASK-12) | No code change: pods, PromQL and the instance-id map are configuration (`config.json`, each field overridable by environment); `process_definition_id` is only an opaque key, the deployment id takes its place. | – | cost-calculator: add `"<engine namespace>": ["automation-engine.*"]` to `PROCESS_COST_SOURCES` next to the old workers, and `"automation-engine": "<ServiceMonitor port of INTERNAL_PORT>"` to the instance-id map; opencost-wrapper: the same, and `process_marshaller_cost_fraction_query` filters `call_source=~".*process-task-worker.*"`, which does not match calls of the engine; check the recording rules `user_id:external_task_worker_task_command_send_count_vec:sum` and `marshaller_cost_fraction` outside both repos |
| canary, snowflake-canary | `feat/automation-engine-client` (canary `c515477`, snowflake-canary `c4deb0a`) | Switch to the Go client `pkg/client` (CLI-08) | `pkg/process` and `pkg/events` use `pkg/client` in the namespace `processes` (prepare, create, start, list, delete); the BPMN of the old designer stays, the engine converts it; selections typed, the command value as deploy parameter; metrics unchanged in name and meaning (instances by deployment id, state `completed`). Config `AUTOMATION_ENGINE_URL` replaces `process_deployment_url` and `process_engine_wrapper_url`. Dependency `automation-engine@v0.0.0-20261021070352-edf6929d2df8` (no tag yet); `device-repository` moved to `/v3` v3.4.0, because v0.3.x next to v3 panics at start (swag registered twice); Go 1.27 in the Dockerfile. | `go test ./...` and Docker build green; new tests convert both BPMN with `client.NewTestClient` | Set `AUTOMATION_ENGINE_URL` (the value in `config.json` is a guess); engine deployed with namespace `processes` and `device_command`; the device event start is checked only through the conversion; pin the engine to a tag once there is one. Engine side: `pkg/client` links the in-process test engine (`testclient.go`), which doubles the binary (36 to 75 MB); moving the test client to its own package would avoid that |
| device-selection | `feat/device-repository-v3` (`caa3b45`) | `device-selection/v2` drops `device-repository/v2` | All imports from `device-repository/v2` to `/v3` v3.4.4 (`pkg/model`, `pkg/controller`, two tests); `go.mod` requires only `/v3`. The aliases `model.DeviceGroupHelperResult` and `model.DeviceGroupOption` now point to the `/v3` types: fields and JSON unchanged, but code that mixes them with `device-repository/v2` values no longer compiles (none in the workspace; decided 2026-10-21 to stay on `/v2`, described in the commit body). | `go test -short ./...` green locally; CI not run on the branch | Merge is tagged v2.1.0 by the tag action; then update device-selection in the engine and the canaries and check with `go mod why -m github.com/SENERGY-Platform/device-repository/v2` that v2 is gone |
| device-command (live-data-worker alike) | none, stopped for a decision | Drop `external-task-worker/lib` | Not changed. Small to replace: `lib/devicerepository/model` (aliases of `models/go`, plus `NullCharacteristic` and constants), `lib/marshaller` (about 60 lines around the marshaller client), `lib/messages` (about 110 lines), `util`. Large: the transport in `lib/com` (sarama producer to the topic each protocol names, with sync/async, compression, idempotence, topic creation; kafka-go consumers for responses and errors; HTTP commands), about 700 lines, taking `util.Config`. `device-repository/v2` is a direct dependency of device-command itself as well. | – | Decide: A copy the transport into device-command (about 800 lines, again for live-data-worker); B use `service-commons/pkg/kafka` (less code, but fixed topic per producer and fewer producer settings, so behaviour changes); C move transport and `ProtocolMsg` into a shared library first and switch both workers. Start from `origin/main` in a worktree: local `main` differs from it |
| mgw-module-repository | `feat/process-automation-engine` (`0882ed6`) | Process module `main/process` on the engine (M6, MIG-06) | `main/process/Modfile.yaml` v1.5.4 to v2.0.0: services `automation-engine` (`MODE=fog`, `DATABASE=sqlite`, `SQLITE_PATH` on the new volume `automationEngineData`, dependencies mirror, cloud proxy (`NOTIFIER_URL=http://{gateway}/notifications-v2`), broker, mgw-last-value) and `process-io-db` (kept with its volume, `LEGACY_IO_POSTGRES` passed by service reference); user configs `MQTT_CLIENT_ID`, `STORAGE_BUDGET`, `TIMEZONE`, `LOG_LEVEL`, `LEGACY_IO_OWNER`; Camunda services and volumes dropped. | mgw-module-validator with the CI arguments green for all 27 modules | Replace the image `automation-engine:dev` by a release tag (no engine image exists yet: `dev.yml` builds only from a `dev` branch, `prod.yml` is missing); `LEGACY_IO_OWNER` is entered by hand; v2.1.0 later removes `process-io-db` and the legacy variables, only after every gateway ran v2.0.0 (a channel holds one version); test on an arm64 gateway; consider the `testing` channel first |
| platform-connector-lib | `master` and `dev` (`f4621c8`, allowed directly) | `task_info` gets `deployment_id` (DATA-04) | `model.TaskInfo` gets `DeploymentId` (`deployment_id`); `ProcessDefinitionId` stays as the deprecated name with the same id; `HandleCommandResponse` mirrors the whole struct, so nothing else changed; new test `command_taskinfo_test.go`. Consumers require `v0.0.0-20261021074538-f4621c89f07c` (no tags, no CI in the repo). The engine sends both fields since `9747e43`. | `go test -short ./...` green | Update the connectors that mirror `task_info`: senergy-platform-connector, moses, lorawan-platform-connector (rows below); mqtt-platform-connector and nimbus-connector only forward the payload and need no update. Once all are updated and deployed, the engine drops `process_definition_id` |
| senergy-platform-connector | `feat/task-info-deployment-id` (`f411a5c`) | Mirror `deployment_id` (DATA-04) | platform-connector-lib `8b8b183` to `f4621c8` in the root module and `docs/asyncapi-gen`, which brings only the `deployment_id` commit; no connector code change (the stored request goes back through `HandleCommandResponse`); `deployment_id` added by hand to `ModelTaskInfo` in the hand-converted `docs/asyncapi.json` 3.0.0. Worked in the worktree `senergy-platform-connector-wt-taskinfo`, because local master had uncommitted changes. | CI commands green with Docker | – (the worktree directory can be removed after merging) |
| moses | `feat/task-info-deployment-id` (`7284a97`) | Mirror `deployment_id` (DATA-04) | platform-connector-lib `8b8b183` to `f4621c8` in the root module and `docs/asyncapi-gen`, only the `deployment_id` commit; no code change (`lib/commandhandler.go` passes the received message to `HandleCommandResponse`); `docs/asyncapi.json` regenerated; the pinned lib version in `lib/devices/ingestion_test.go` moved along, the copied `psql/publisher.go` is unchanged. Worktree `moses-wt-taskinfo` (main checkout is on `dev`). | gofmt, vet, build green; two Mongo tests in `lib/repo` fail when the whole package runs, the same on origin/master, alone they pass | Check whether the two Mongo tests also fail in GitHub CI on master; then they need a fix of their own |
| lorawan-platform-connector | `feat/task-info-deployment-id` (`25e7fd7`) | Mirror `deployment_id` (DATA-04) | platform-connector-lib `8b8b183` to `f4621c8` in `go.mod` and `go.sum`, only the `deployment_id` commit; no code change (the lib builds the response, `SetDeviceCommandHandler`); no TaskInfo schema in the docs. | `go build`, `go vet`, `go test ./...` green (CI runs no tests) | – |
| web-ui | `feat/automation-engine` (`cb9aeeca`, `a632cdc6`) | Widgets on the new API; done event of smart service designs | `cb9aeeca`: the widgets `data-table` and `device-status` create and delete their hidden deployments (`source: generated`, device selection on `Task_0os5tro`) and schedules through `/namespaces/processes/...` of the engine, new `automation-engine.service.ts`; stored widgets keep their ids, which the migration keeps as well. `a632cdc6`: the smart service designer adds again a catch event after `process_deployment` tasks (and `device_repository` without the wait parameter) with `senergy:messageName="<taskId>_done_event"` instead of a `${...}` message; message catch events get a field for `senergy:messageName`; old designs are recognised. Config `AUTOMATION_ENGINE_URL` (also in the Ladon preflight list). Assessed and left: conversion display (needs the new deploy API, 1 to 2 days after the switch), fog deployments and network overview (3 to 5 days), debugging UI live and history (1 to 2 weeks, also the gateway view), deploy dialog `parameters` (2 to 3 days after the switch), designer writing the engine format (1 to 2 weeks), switch of the whole area to the new API (several weeks); the switch of deployments off and on works through `deprecated/` already. | `tsc`, `ngc`, eslint clean; full `ng test` 2257 green; `npm run build` green | Kong route and Ladon rules for the new API, `AUTOMATION_ENGINE_URL` in the deployment; the migration done, so that old widgets find their deployments and schedules; decide whether the designer shall add the done event automatically (`ADD_DONE_EVENT` is on again, because the engine buffers the message) |

## Routing and access

### Kong, Ladon

- [x] **Task:** One route for the new API plus `deprecated/`; redirect today's routes to `deprecated/` (API-08, M7), with path rewriting and without the `strip_path` of the old services: `/process/engine` → `/deprecated/engine`, `/process/repository` → `/deprecated/repository`, `/process-io` → `/deprecated/io`, `/process/incidents` → `/deprecated/incidents`, `/process/scheduler` → `/deprecated/scheduler`, `/process/deployment` → `/deprecated/deployment`, `/smart-services/repository` → `/deprecated/smart-services`; `/process-sync` → `/deprecated/process-sync` and `/process-fog-deployment` → `/deprecated/fog-deployment` only once no gateway runs Camunda any more, because the layer covers only gateways with the engine. Ladon rules of the old paths keep applying to the new targets if the rewrite takes effect after Ladon; otherwise they have to be changed as well.
- [ ] **Note (behaviour):** Under `deprecated/`, the status codes of the new API apply (403 instead of 401, 404 instead of 500 for unknown ids). A start with `business_key` creates the instance with this id; a second start with the same key and the same variables answers with it, with other variables with 409, instead of creating a second instance. Deleting a running instance through the engine routes stops it and keeps its history, as Camunda did. Deployments through `/deprecated/deployment` are rewritten on creation (MIG-04); a model with `mail-send` is rejected with 400. `GET /dependencies` no longer names devices, because the engine does not store their names; generic event sources (`selected_generic_event_source`) are rejected. Releases of a smart service design are versions of one deployment: a further release keeps the id, older versions are called `<id>:v<n>`, a release can only be deleted as a whole. `value_label` of parameters is not stored. Under `/deprecated/process-sync`, networks are named by their id (the engine does not know the names of the hubs), `POST /sync/deployments` does nothing any more.
- [x] **Task:** Do not route the internal port (`INTERNAL_PORT`, default 8081). It carries `/metrics` and the HTTP answers of devices (`/responses`, `/errors`) (M3).
- [x] **Task:** Pass the WebSocket upgrade through for `/namespaces/*/instances/*/live` (DBG-01, DBG-08, M4).
- [x] **Task:** Routes and Ladon rules for the paths from M5: `/namespaces/*/modules[/*]`, `/namespaces/*/deployments/*/parameters`, `/namespaces/*/instances/*/parameters`, `/namespaces/*/instances/*/maintenance-procedures[/...]`, `DELETE /namespaces/*/instances/*/variables/*`.
- [x] **Task:** Ladon rules for the admin endpoints `/users` and `PUT` and `DELETE /namespaces/{ns}` (SEC-14, NS-02, M2) and for the debug paths `debug`, `live`, `history`, `event-evaluations`, `variables/{name}` under `/namespaces/*/instances/*` (M4).
- [ ] **Task:** Remove the dead routes `/api-aggregator` and `/eventmanager`.
- [x] **Task:** Routes and Ladon rules for the paths added after M5 (audit 2026-10-20): `/namespaces/*/convert`, `/networks[/*]`, `/namespaces/*/deployments/*/disabled`, `/namespaces/*/deployments/*/instance-count`, `/namespaces/*/resource-usage/*/*`, `/namespaces/*/instances/*/info`, `/namespaces/*/prepared-deployments`.

### Keycloak

- [x] **Task:** The client of the engine needs the realm role `admin` (permissions-v2) and the permission for token exchange. Since the owner check through `CheckPermission`, token exchange is required as soon as permissions-v2 is configured; device commands and the event reconstruction use it as well (SEC-03, SEC-06, SEC-11).

## Platform services

### permissions-v2

- [ ] **Question:** Can the withdrawal of the owner right be prevented in permissions-v2 itself, e.g. through a topic option? Today the engine reacts to the rights signal over Kafka and restores the right (SEC-10, M3). A solution in permissions-v2 would also benefit devices and hubs.
- [ ] **Task (operations):** Set `PERMISSIONS_KAFKA_TOPIC` in the engine (the topic of the rights signal of permissions-v2). Checked on 2026-11-03: neither `processes/automation-engine/app/config.yaml` nor an overlay in rancher-2-defs sets it, so an owner right withdrawn in permissions-v2 stays withdrawn there; in the engine, the owner keeps access (SEC-10, M3).

### analytics-pipeline (SNRGY-5113)

- [ ] **Task (operations):** Set `ANALYTICS_PIPELINE_URL` in the engine (`processes/automation-engine` in rancher-2-defs, branch `senergy`), the in-cluster URL of analytics-pipeline. Without it every deployment with an analytics event is rejected with "analytics events are not configured". The engine reads `GET /pipeline/{id}` with the token of the owner; the event role reads the topics `analytics-<operator name>` in `EVENT_CONSUMER_GROUP`.
- [ ] **Task (platform-content):** The designs "Thermostatsteuerung nach Lüftungsverhalten" select `{"pipeline_id": ..., "operator_id": ...}` at their catch event and drop the operator `event-all` with its token (branch `fix/thermostat-event-target`). The Groovy script in `Task_12pf9lz` (see Rollout) is still to be rewritten as well.

### Device connection state (SNRGY-5151)

- [ ] **Task (operations):** Existing databases do not take the new allowlist of `DefaultNamespaces` (`NAMESPACES` creates only missing namespaces): add `device_connection` to the allowed task types of the namespace `processes` through the admin API, per cloud. Without it a model with that task is rejected.
- [ ] **Task (operations):** `DEVICE_LOG_TOPIC` defaults to `device_log`; rancher-2-defs needs a change only if the topic of platform-connector is named differently.
- [ ] **Task (mgw-module-repository):** The process module needs the new image and a dependency on `github.com/SENERGY-Platform/device-management-service/mgw-module` with `GATEWAY_DEVICE_MANAGER_URL` set to `http://{ref}`; the Modfile still sets the former name `DEVICE_MANAGER_URL`, which an engine with the rename of 2026-12-09 no longer reads. Without it a gateway cannot read the state at start or for the task.
- [ ] **Task (web-ui):** Branch `feat/device-connection`: the deploy dialog offers the devices of the user for events as the generic event source `connectionState`, the smart-service designer offers the connection state of iot form fields as `{"device_connection": ${field}}`. Release, pin and confirmation of the texts are open.
- [ ] **Note:** A gateway with an older engine stores the descriptions and never evaluates them; there is no version gate (`docs/device-connection-state.md`).

### user-management

- [x] **Task:** Before deleting a user, call the dry run of the engine, then the delete call (`/users`), instead of addressing process-scheduler. Kafka `user` remains the fallback (SEC-14, M2).

### gin-middleware (`otelx`)

- [ ] **Question:** `otelx` puts `username` from the token into the baggage; the OpenTelemetry handler of struct-logger writes the baggage into every log entry with context. The user name thus ends up in the logs of all services instrumented this way. Is that intended, or should `otelx` set only `user_id` (tracing, after M3)?

### device-selection, device-repository, marshaller

- [x] The Go clients take a context and pass the trace on: device-repository since 2026-11-02 (client v3.7.0), device-selection (v2.2.0) and marshaller (v0.4.0) since 2026-11-03, see PLAN.md.
- [ ] **Task:** Still without trace: the evaluation of events (no context through `Evaluate`), the ontology reads (characteristics, concepts, functions) of the marshaller library, and `ListImportTypes` inside device-selection, whose import-repository client takes no context even at v0.3.1.

### timescale-wrapper, timescale-rule-manager, timescale-tableworker

- [ ] **Question:** To which tables does timescale-rule-manager apply retention rules (e.g. `retention-one-year`)? That limits how far back the reconstruction of event evaluations reaches (EVT-12).
- [ ] **Question:** Does import data land in Timescale? Whether import events can be reconstructed depends on it; until then, the engine shows only the correlations for them (EVT-12, M4).
- [ ] **Question:** Does the evaluation on Timescale values yield the same as on the Kafka messages? To be checked are paths, conversion, timestamps and lists with fixed entries, which come back from the columns as a map instead of a list (EVT-10, M4).
- [ ] **Task (coordination):** The engine derives the column names from the service outputs as timescale-tableworker does (names joined with a dot, lists with `*` as one column) and queries `/queries` with the token of the owner. Changes to the column naming or to the answer format of `/queries` break the event reconstruction and the evaluation of the current value; both repositories should know (M4).
- [ ] **Question:** Do the device events forwarded by the gateway arrive in Timescale completely, including the mapping of local ids to cloud ids (EVT-13, M6)?

### notifier, developer-notifications

- [ ] **Question (SNRGY-3936):** The notification about defective deployments carries the tag `automation-engine-defective-deployments`, so that the notifier replaces the previous one of the owner. Does the notifier of the cloud (and the mgw-notifier) replace by tag for every topic, also `incident`, or only for the notifications of processes (BPMN-09)? Without it, the owner sees each notification of a change separately.

## Libraries and shared models

### external-task-worker, event-worker (packages)

- [x] Since 2026-10-12, the engine imports neither from external-task-worker nor from event-worker. The parts used are in `pkg/commons`, `pkg/tasks/devicecommand` and `pkg/events/unmarshal.go`.
- [ ] **Task:** device-command and live-data-worker still import from `external-task-worker/lib`. The repository stays for them until they are switched over; the engine is no longer affected.
- [ ] **Note:** The formats of the command payload and the protocol message are now defined twice, in `external-task-worker/lib/messages` and in `pkg/tasks/devicecommand/messages.go`. If platform-connector changes them, both sides have to follow.

### smart-service-module-worker-lib and the worker repositories

- [x] Script API, templates and the handlers of `info`, `import`, `export`, `analytics` and `device_repository` have been in the engine repository since 2026-10-12 (`pkg/modules`, `pkg/modules/compat`); `go.mod` no longer names the repositories. The test cases of the workers keep running there as golden tests (`pkg/modules/testdata`).
- [ ] **Task:** Archive the repositories. Their deployments are removed from rancher-2-defs since 2026-11-02 (`f2824017`); changes to them no longer reach the engine.
- [x] The bugs found are fixed in the engine, not in the repositories: `info` keeps reading after an additional field that is not a string; `analytics` stops on an error of the module lookup instead of creating a second pipeline; a pipeline that was only updated is not deleted on undo. `persistData` as a boolean stays `false` as before.

### device-repository

- [x] Since 2026-10-12, the engine uses `device-repository/v3` (v3.4.0).
- [x] **Task (device-selection):** `device-selection/v2` (up to v2.0.3) still pulls in `device-repository/v2` through `pkg/model`; it is therefore an indirect dependency in the `go.mod` of the engine. With a device-selection on `/v3`, it goes away.

### process-model-repository, analytics-flow-repo-v2, import-repository

- [x] **Task:** Before deleting a resource, they ask smart-service-repository who uses it. After the redirect, their smart service URL points to `/deprecated/smart-services` (same format) or to `GET /namespaces/smart-services/resource-usage/{kind}/{id}` of the new API. The engine checks process models itself: deleting a model in use through `/deprecated/repository` answers with 409; with `?force=true`, an admin deletes it anyway (SMS-15, after M7).
- [ ] **Question (operations):** The check of changed resources reads flows and import types with the token of the owner and, on 401/403, with that of the engine. May the client of the engine read in analytics-flow-repo-v2 and import-repository (realm role `admin`)? Without that, a deleted resource the owner no longer sees stays unreported (after M7).

### web-ui

- [x] **Task:** The switch for switching deployments off and on (camunda-engine-wrapper v1.1.0) keeps working through `/deprecated/engine/v2/deployments/{id}/disabled`; for the new API it is `PUT /namespaces/processes/deployments/{id}/disabled`. The display of changed resources on releases reads `changed_resources` as before (DEP-12, SMS-15, after M7).

### models (`models/go`)

- [ ] **Question:** Do the types of the engine belong there or in the engine repository? Today the engine repository keeps them in `pkg/model` (CLI-01).

### platform-connector-lib

- [x] **Task:** Adapt `task_info` with process ids in the command envelope to the new model (DATA-04).

### smart-service-module-worker-lib

- [ ] **Question:** Is the library imported outside the eight workers? It goes away with the integration of the modules (M5).

## Consumers of the API and the metrics

### web-ui and process designer

- [ ] **Task:** Show what the conversion of a model of Camunda or the old designer does: deploy, prepare, validate and model save convert on the fly, without a call of `POST /namespaces/{ns}/convert`; the answer of the deploy and of `prepared-deployments` names it in `conversion` (rewritten, to check by hand), model save and `validate` add a hint (`hint: true`) to the issues (MIG-04, M7, 2026-10-20).
- [ ] **Task:** Fog deployments through the same API with `network_id` instead of through process-fog-deployment and process-sync; network overview through `GET /networks` and `GET /networks/{id}` with desired and actual state per resource; instances of a gateway are `pending` until its first report (DEP-09, SYNC-12, SYNC-13, M6). Instances of a gateway can be started, stopped and deleted from the cloud, not restarted or changed in variables and parameters. Versions in `GET /networks/{id}` are large numbers (they start at the time in milliseconds) and are only good for comparing desired and actual; the start of an ended instance no longer appears there.
- [ ] **Task:** Debug view of a gateway instance: `offline: true` in the debug state means the last reported state, the gateway is not reachable; variables, runs and history are then not available (503) (DBG-15, M6).

- [ ] **Task:** Switch over to the new API based on the OpenAPI in `docs/swagger.json` (API-04, API-07), with namespaces (NS-09), an update dialog with strategy (DEP-04), model versions (MOD-05) and retention settings (HIST-04).
- [ ] **Task:** Smart service designer: wait for the completion of a deployment with `senergy:messageName` (JavaScript, e.g. `done_event`) instead of a `${...}` message name; no loops in the sequence flow in `smart-services` (M5). Start and procedure dialogs through `.../parameters`, status through `status`/`status_message`, modules through `/modules`.
- [ ] **Task:** Deploy dialog: values of single elements (inputs, event variables, timers, start defaults) through `parameters` of the deployment (DEP-01, M5).
- [ ] **Task:** The designer writes only the supported BPMN subset (BPMN-18), only JavaScript (EXPR-01) and the model format of the engine (until then, the engine converts the old format at deploy and stores models as they are, 2026-10-20): `senergy:taskType` instead of topics, `senergy:retries` and `senergy:timeout` on the service task, `senergy:completionStrategy` on device commands, device and import events with `senergy:*` attributes (M1, M3). One designer for all namespaces (NS-09).
- [x] **Task:** Live and historical debugging (section 13, M4), in web-ui v0.54.0: WebSocket `live` with the token as first message `{"type":"auth","token":"..."}`, close codes 4000 plus HTTP status (4401 means: get a new token and resume with `after`), apply deltas as described in `model.DebugMessage`, steps through `history`, event reconstruction through `event-evaluations`. Taken sequence flows are now in `element-stats` (DBG-07).
- [x] **Task (operations):** If the web-ui sends the token as the first message, the engine needs `KEYCLOAK_CERT_URL`, because the token then does not pass Kong (DBG-08, M4). Since 2026-10-27 the URL makes only the live stream verify signatures; every other request only with `VERIFY_TOKENS=true`, because user-management calls with an unsigned admin token (see its row above).
- [x] **Task:** Switch the widgets `data-table` and `device-status`, which today create hidden deployments (`source=generated`), over to the new API.
- [ ] **Note:** `POST /namespaces/{ns}/prepared-deployments` with `network_id` offers only the devices of the hub of that gateway, as process-fog-deployment did (`25d45ad`); the deploy dialog of a gateway should pass it.
- [ ] **Task:** Mark defective deployments in the deployments list (`defective_since`) and list `defects` (kind, id, name, element ids, reason `deleted`, `no_access`, `no_usable_member` or `empty`, since) in the existing dialog "Missing dependencies" (`offline_reasons`); a start of a defective deployment answers 409 naming the defects. The whole list of a version, with the members of device groups, is `GET /namespaces/{ns}/deployments/{id}/dependencies?version=` (DEP-13 to DEP-15, SNRGY-5235). Both fields are additive and left out while a deployment has no defect. Members of a device group carry `no_access` or `deleted` as their own defect, which does not make the deployment defective; the dialog may show them under their group. Since SNRGY-3936, `no_access` is also the reason of a direct entry: a device or device group a selection names that the owner may no longer use (DEP-16); the dialog has to name it as such, not as a member defect, e.g. "you may no longer use this device".
- [ ] **Note (operations, rollout of SNRGY-5235):** while an engine without the dependency lists runs beside a new one, it writes versions without a list and ignores the mark; the next start of a new engine fills those lists. The fill only marks: running instances are ended only by a later `DELETE` or rights message (decided 2026-12-22). Two settings: `DEPENDENCY_REFRESH_DELAY` (2 s), `DEPENDENCY_RECHECK_INTERVAL` (10 min).
- [ ] **Note (operations, rollout of SNRGY-3936):** the reaction to revoked rights reads permissions-v2 (`PERMISSIONS_V2_URL`, already set for the deploy check). Every start queues a read of the right on each selected device whose right was never read, which after the update are all of them (the lists of step 1 have none); until that read, a revocation only marks. A deploy reads the rights of its selected devices and groups itself. `DEPENDENCY_ACCESS_CHECK_SCHEDULE` (default `0 3 * * *` in `TIMEZONE`, once a night) reads every selected device and device group again: one request to permissions-v2 per device and owner, for a group one per owner plus the reads of device-repository of step 1, spread over the minutes after 03:00 by the batches of the queue; `off` switches it off. Its first run after the update is the next night. `NOTIFY_OWNER_ON_LOST_ACCESS` (default `true`) sends the owners one notification per change, with topic `incident` and a copy to developer-notifications. While an engine of step 1 runs beside a new one, it may claim a queued owner notification and drop it, and a read of a device after `RIGHTS`, of which it does only the groups; the right is then read only by the next message or the access check, which only marks. A device group in a list of step 1 counts as read through the reads of its members, so the first `RIGHTS` message that finds the right on the group missing ends instances after the confirming read even if the right was missing since before the update; left as it is, because the deploy check required that right when the version was deployed.

### Smart services in platform-content (SNRGY-5132)

- [ ] **Task:** Switch Batterieüberwachung, Anomaly-Detection, Thermostatsteuerung nach Lüftungsverhalten and Surplus Charging from the generic `watcher.watch_request` on `device-repository/device-groups/{id}` to `watcher.watch_device_group` with the IoT parameter of the group (engine and web-ui designer option "Watch Device Group" since 2026-11-11, see PLAN.md).
- [ ] **Task (operations):** Afterwards close the HTTP policy of `smart-services` again (`allow_hosts: ["api.senergy.infai.org"]`, `allow_ports: [443]` since 2026-11-10, only in the engine database), unless another generic watch still needs it.
- [ ] **Note:** The watch "Neue Vorschläge melden" of the automation suggestions requests `timescale-wrapper.timescale:8080` internally and stays blocked by that policy either way.
- [ ] **Note (operations):** The engine consumer group now also reads `devices`; alerts on consumer lag of that group see one topic more.
- [ ] **Question (SNRGY-3936, later ticket):** The engine now reacts to `RIGHTS` and group messages and knows the devices of the groups its deployments select (dependency lists, PLAN.md). Should a maintenance procedure be started from such a change directly, so that the watcher task `watch_device_group` becomes superfluous? To settle: groups from start parameters of smart services are not in the lists, and generic watch requests are not about groups.
- [ ] **Note (SNRGY-3936):** A `RIGHTS` message on `devices` makes the watches due whose last check returned the device. A watch whose owner gets a right on a device of the group again is checked only at its periodic recheck (`WATCHER_DEVICE_GROUP_RECHECK`, 24 h), because the last check did not return the device. Closing that needs a lookup of the groups of the device in device-repository (`GET /device-groups?device-ids=` with the engine token) on every `RIGHTS` message on `devices`; decide whether the delay matters.

### dashboard

- [ ] **Task:** Adapt stored widget types with a process reference to the new API.

### canary, snowflake-canary

- [x] **Task:** Switch over to the Go client `pkg/client` (CLI-08).

### cost-calculator, opencost-wrapper

- [x] **Task:** Query the engine pods instead of the external-task-worker pods. The metric names `external_task_worker_task_command_send_count_vec` and `external_task_worker_task_marshalling_latency` stay, and so do the labels; `process_definition_id` now carries the deployment id (TASK-12, M3).

## Migration (M7)

- [x] **Task (operations):** Run the migration as a one-time job in the cluster: first as a dry run, check the report, make the decisions (`-owner`, `-camunda-only`), inform those affected by running instances (MIG-02), then with `-apply`. Needs read access to the MongoDB of the old services (`MIGRATE_MONGO_URL`), the REST API of all Camunda shards with basic auth (`MIGRATE_CAMUNDA_PASSWORD`) and the client of the engine with the admin role.
- [x] **Question:** Where does camunda-engine-wrapper v1.1.0 store the state "disabled" per deployment (`PUT /v2/deployments/{id}/disabled`)? Answered on 2026-10-13: it suspends the process definition in Camunda; the migration reads the `suspended` flag of the definition and takes the deployment over switched off (DEP-12).
- [ ] **Note:** Modules of the old watcher keep their URL; the migration does not take over the watches themselves, they are in the database of the watcher. Smart service instances whose setup was still running during the migration restart; modules already created may then exist twice (the report names them).
- [x] **Question:** What is the collection of process-scheduler called in prod (`process_scheduler` as database is known, locally the collection is called `process_schedule`)? Changeable with `-collection-scheduler`. No longer needed: the migration job and the old databases are removed (`f2824017`).

## Shutdowns

- [x] **Task:** Shut down smart-service-engine (Camunda), smart-service-repository with its Mongo, the eight module workers and the `watcher-db` once M7 has migrated the data (SMS-01). Removed from rancher-2-defs on 2026-11-02 (`f2824017`), the watcher included.
- [x] **Task:** Shut down event-worker and event-deployment; the event worker is a role of the engine (`ROLE=event`, M3). Removed on 2026-11-02 (`f2824017`).
- [ ] **Task:** Archive the repositories event-worker and event-deployment; the engine no longer imports event-worker.
- [ ] **Task:** Remove the Kafka topic `process-deployment-done` once event-deployment is off; check the leftovers `deployments_v3`, `camunda_incident` and probably `processmodel` along with it.
- [ ] **Task:** Archive process-sync, mgw-process-sync-client and process-fog-deployment once no gateway runs Camunda any more. Until then, process-sync serves the old gateways and the engine only gateways with itself; both use separate topics under `processes/{nid}/` (M6, migration M7). Since 2026-11-02 fog-processes is removed on the rancher-2-defs branch `senergy` (`b9da12b2`), so gateways with the old process module are served there by nothing until they run `main/process`; on `master` it stays until `senergy` is merged back.
- [ ] **Task:** Switch off api-aggregator. Still deployed (`ui/api-aggregator` in rancher-2-defs, checked 2026-11-03).
- [x] **Task:** Replace the ArgoCD apps `process-engine-prod` and `smart-service-engine-prod`. Removed with the old stack (`f2824017`).

## Gateway (M6)

- [ ] **Task (operations):** Alerts on `automation_engine_network_last_contact_seconds` for gateways without contact, replacing the ping self-test of process-sync (SYNC-12), and the switch of today's process alerts to the metrics of the engine (OPS-05); neither exists yet (audit 2026-10-20).

- [ ] **Task (acceptance):** Soak test on an arm64 gateway with `pkg/soak` for at least 72 h, file the report (CSV) (LONG-15). Locally it ran for 30 min on amd64; whether flash storage, a slower CPU and the real broker change anything only the gateway shows.
- [x] **Task (operations):** Create the workflow for prod images (`prod.yml` with tagging as in the other repositories) once the engine is to be released; until then there is only `dev.yml`. The secrets `DOCKERHUB_USERNAME`, `DOCKERHUB_TOKEN` and `CR_PAT` have to be available to the repository (FOG-02).

### VerneMQ and senergy-platform-connector (`lib/handler/process`)

- [x] **Task (operations):** The replicas of the engine connect to `SYNC_MQTT_BROKER` as an admin client: they subscribe to `$share/automation-engine/processes/+/state/engine/v1/#` and publish to `processes/{nid}/cmd/engine/v1/...` of every network. The webhook allows wildcards and `$share` only for admins. Every replica needs a client id of its own (default `automation-engine-{hostname}`).
- [ ] **Question:** Does the VerneMQ in use support shared subscriptions with QoS 1 so that a message is delivered to exactly one replica? Double delivery would be harmless (the protocol detects it), the gateway resends lost ones.

### mgw-device-cloud-connector

- [x] Upstream with QoS 0 and a buffer in memory only: the sync protocol of the engine acknowledges and resends by itself (M6); the connector stays an unchanged MQTT relay for `processes/...`.

### mgw-module-repository (`process/Modfile.yaml`)

- [x] **Task:** Switch the process module `main/process` (today v1.5.4 with seven containers: Camunda and Postgres, mgw-process-sync-client, mgw-external-task-worker, event-worker, process-io-worker and its Postgres) over to one container of the engine: `MODE=fog`, `MQTT_BROKER=tcp://{broker}:1881`, `DEVICE_REPOSITORY_URL=http://{device-repo-mirror}:8080`, `LAST_VALUE_URL=http://{mgw-last-value}:8080`, `NOTIFIER_URL=http://{gateway}/notifications-v2` (the engine appends `/notifications`; corrected 2026-10-20, FOG-08), `MQTT_CLIENT_ID` unique per gateway, a volume for `SQLITE_PATH`, optionally `STORAGE_BUDGET`. Dependencies stay mirror, cloud proxy, broker and mgw-last-value (M6). On the update to the engine, keep the Postgres of process-io-worker reachable for the first start and set `LEGACY_IO_POSTGRES` and `LEGACY_IO_OWNER` (owner of the network), so that the IO values are taken over; afterwards Camunda, its Postgres and that of process-io can go (MIG-06).
- [ ] **Note:** Local topics use the `LocalId` from device-repository unchanged. If mgw-device-cloud-connector sets `LDH_ID_PREFIX`, they do not match the topics of the connectors; that applies to mgw-external-task-worker and the event-worker today as well.
- [ ] **Question:** The cloud proxy authenticates with the certificate of the network. The engine sets the `userId` of the owner of the instance in notifications; does notifier reject a `userId` that is not the user of the certificate? Warnings about the storage budget go without `userId` and reach the user of the network.
