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

package modules

import (
	"fmt"
	"testing"
	"time"

	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// Replicas check on their own clocks: a resource seen gone by one replica and moments later by
// the other is no confirmation; the check of the next cycle is, as is the second check of tests
// that run it on call (DEP-14).
func TestAResourceIsConfirmedGoneOnlyHalfACycleLater(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC).Unix()
	seen := map[string]bool{model.ChangedFlow + "|f": true, model.ChangedFlow + "|there": false}
	for _, c := range []struct {
		firstSeen time.Duration
		cycle     time.Duration
		confirmed bool
	}{
		{10 * time.Second, time.Hour, false},
		{29 * time.Minute, time.Hour, false},
		{30 * time.Minute, time.Hour, true},
		{time.Hour, time.Hour, true},
		{0, 0, true},
	} {
		t.Run(fmt.Sprint(c.firstSeen, " ", c.cycle), func(t *testing.T) {
			previous := map[string]model.ChangedResource{model.ChangedFlow + "|f": {Kind: model.ChangedFlow, Id: "f", Reason: reasonGone, At: now - int64(c.firstSeen.Seconds())}}
			gone, present := confirmedGone(seen, previous, now, c.cycle)
			if (len(gone) == 1) != c.confirmed {
				t.Fatalf("confirmed: %+v", gone)
			}
			if len(present) != 1 || present[0].Id != "there" {
				t.Fatalf("present: %+v", present)
			}
		})
	}
	if gone, _ := confirmedGone(seen, map[string]model.ChangedResource{}, now, 0); len(gone) != 0 {
		t.Fatalf("a first observation confirms nothing: %+v", gone)
	}
}
