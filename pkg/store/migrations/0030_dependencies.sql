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

-- what a deployment version depends on (SNRGY-5235): the selection of each element, the model and
-- the resources module tasks name literally. An entry without parent_id is direct; the devices of
-- a device group are entries under the entry of the group. defect names why a direct entry is not
-- usable, empty while it is; the entries go with their version.
CREATE TABLE dependencies (
    id            TEXT    NOT NULL PRIMARY KEY,
    deployment_id TEXT    NOT NULL,
    version       INTEGER NOT NULL,
    parent_id     TEXT    NOT NULL DEFAULT '',
    kind          TEXT    NOT NULL,
    resource_id   TEXT    NOT NULL,
    name          TEXT    NOT NULL DEFAULT '',
    element_ids   TEXT    NOT NULL DEFAULT '[]',
    source        TEXT    NOT NULL,
    defect        TEXT    NOT NULL DEFAULT '',
    defect_since  BIGINT  NOT NULL DEFAULT 0,
    updated_at    BIGINT  NOT NULL,
    -- the last successful read of the device group of the entry, 0 for none yet: a defect found
    -- by the first read ends no instance
    observed_at   BIGINT  NOT NULL DEFAULT 0,
    -- 1 while a defect that a change caused waits for a second read to confirm it before it ends
    -- the running instances
    unconfirmed   INTEGER NOT NULL DEFAULT 0,
    FOREIGN KEY (deployment_id, version) REFERENCES deployment_versions (deployment_id, version) ON DELETE CASCADE
);
CREATE INDEX dependencies_resource ON dependencies (kind, resource_id);
CREATE INDEX dependencies_version ON dependencies (deployment_id, version);

-- device groups and devices whose entries are read again (SNRGY-5235): the handlers of the
-- Kafka messages only enqueue, a loop claims what is due (claimed_until) and reads it. generation
-- grows with every enqueue, so that a read that a newer message overtook is not written. quiet is
-- 1 when no message asked for the read, e.g. at the first list of a version in use. A 404 is
-- only a suspicion (missing_since) until a read at least the recheck interval later still has it
-- or a DELETE message comes; deleted_at confirms it. A row without due read and without state
-- is removed.
CREATE TABLE dependency_refreshes (
    kind          TEXT    NOT NULL,
    resource_id   TEXT    NOT NULL,
    due_at        BIGINT,
    claimed_until BIGINT  NOT NULL DEFAULT 0,
    generation    BIGINT  NOT NULL DEFAULT 0,
    attempts      INTEGER NOT NULL DEFAULT 0,
    quiet         INTEGER NOT NULL DEFAULT 1,
    missing_since BIGINT  NOT NULL DEFAULT 0,
    deleted_at    BIGINT  NOT NULL DEFAULT 0,
    PRIMARY KEY (kind, resource_id)
);
CREATE INDEX dependency_refreshes_due ON dependency_refreshes (due_at);

-- when the last periodic read of defective entries was queued, so that the replicas queue it once
-- per interval together
INSERT INTO counters (name, value) VALUES ('dependency_recheck', 0);

-- since when the current version of the deployment has a defective direct entry, 0 for none; the
-- start filters read this column, and engines without it keep inserting valid rows
ALTER TABLE deployments ADD COLUMN defective_since BIGINT NOT NULL DEFAULT 0;
