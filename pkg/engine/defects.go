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

package engine

import (
	"errors"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
	"github.com/SENERGY-Platform/automation-engine/pkg/store"
)

// EndWithDefect ends every running instance of a deployment version with an incident at
// elementId, because something the version depends on is not usable any more (DEP-14). The
// incident schedules no restart, so that the instances stay ended after a repair as well; its
// owner is told as the incident handling of the version says. It returns how many it ended.
func (this *Engine) EndWithDefect(tx *store.Tx, deploymentId string, version int, elementId string, message string) (int, error) {
	ids, err := tx.RunningInstancesOfVersion(deploymentId, version)
	if err != nil {
		return 0, err
	}
	ended := 0
	for _, id := range ids {
		r, err := this.lockRunning(tx, id)
		if errors.Is(err, model.ErrConflict) || errors.Is(err, model.ErrNotFound) {
			continue
		}
		if err != nil {
			return ended, err
		}
		r.noRestart = true
		if err = r.incident(elementId, message); err != nil {
			return ended, err
		}
		if err = r.finish(); err != nil {
			return ended, err
		}
		ended++
	}
	return ended, nil
}
