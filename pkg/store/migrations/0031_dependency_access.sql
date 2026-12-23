--
-- Copyright 2026 InfAI (CC SES)
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.
-- You may obtain a copy of the License at
--
--    http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing, software
-- distributed under the License is distributed on an "AS IS" BASIS,
-- WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
-- See the License for the specific language governing permissions and
-- limitations under the License.

-- the last occurrence of the schedule of the read of every device and device group of the
-- dependency lists with the rights of the owners that a replica ran (SNRGY-3936), so that exactly
-- one replica runs each occurrence
INSERT INTO counters (name, value) VALUES ('dependency_access_check', 0);


-- dependency_refreshes queues, besides the reads of device groups and devices, the notification
-- of an owner about the defective deployments (kind 'owners', resource_id the user id): it is due
-- a short time after the first change, so that the changes until then become one notification
-- listing what is defective when it is built (SNRGY-3936). No change of the schema is needed.

-- running instances a defect ended, for the next notification of their owner (SNRGY-3936, DEP-17):
-- the instances of an older version in use end as well, while the current version, and with it
-- the list of defective deployments, may be usable. Taken when the notification is built.
CREATE TABLE defect_endings (
    id            TEXT    NOT NULL PRIMARY KEY,
    owner         TEXT    NOT NULL,
    deployment_id TEXT    NOT NULL,
    name          TEXT    NOT NULL,
    namespace     TEXT    NOT NULL,
    version       INTEGER NOT NULL,
    kind          TEXT    NOT NULL,
    resource_id   TEXT    NOT NULL,
    resource_name TEXT    NOT NULL DEFAULT '',
    reason        TEXT    NOT NULL,
    instances     INTEGER NOT NULL,
    ended_at      BIGINT  NOT NULL
);
CREATE INDEX defect_endings_owner ON defect_endings (owner);

-- event descriptions derived again after a change are read outside a transaction, also by two
-- replicas for the same version at once (SNRGY-3936). Each derivation takes a ticket before it
-- reads; a version keeps the ticket of the derivation it stores, and one with an older ticket,
-- whose read began before, is not stored over it. 0 for descriptions written at the deploy.
INSERT INTO counters (name, value) VALUES ('describe_tickets', 0);
ALTER TABLE deployment_versions ADD COLUMN described_ticket BIGINT NOT NULL DEFAULT 0;
