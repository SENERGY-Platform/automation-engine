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

-- the output an asynchronous task announced when it started waiting, which completes it when the
-- answer brings none, and the time it started waiting, 0 while it does not (SNRGY-5158). Engines
-- without the columns neither read nor write them; a job they insert has no output and does not
-- wait, which is what the defaults say.
ALTER TABLE jobs ADD COLUMN output TEXT NOT NULL DEFAULT '';
ALTER TABLE jobs ADD COLUMN waiting_since BIGINT NOT NULL DEFAULT 0;
