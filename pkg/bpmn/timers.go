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

package bpmn

import (
	"github.com/SENERGY-Platform/automation-engine/pkg/timer"
	"github.com/beevik/etree"
)

var timerTags = map[timer.Kind]string{timer.KindDuration: "timeDuration", timer.KindDate: "timeDate", timer.KindCycle: "timeCycle"}

// FillEmptyTimers gives every timer without definition, as the old designer leaves them, the
// kind and value that value returns for the id of its element; a timer without value stays
// empty. The ids of the timers found empty are returned. The deploy dialog of process-deployment
// wrote its time into such a timer (SNRGY-5063), an update to a new model version carries that
// time over (SNRGY-5180).
func FillEmptyTimers(xml string, value func(elementId string) (timer.Kind, string)) (string, []string, error) {
	doc := etree.NewDocument()
	if err := doc.ReadFromString(xml); err != nil {
		return xml, nil, err
	}
	var empty []string
	for _, definition := range doc.FindElements("//timerEventDefinition") {
		if len(definition.ChildElements()) > 0 || definition.Parent() == nil {
			continue
		}
		id := definition.Parent().SelectAttrValue("id", "")
		empty = append(empty, id)
		kind, text := value(id)
		tag, known := timerTags[kind]
		if text == "" || !known {
			continue
		}
		child := definition.CreateElement(tag)
		child.Space = definition.Space
		child.SetText(text)
	}
	if len(empty) == 0 {
		return xml, nil, nil
	}
	result, err := doc.WriteToString()
	return result, empty, err
}
