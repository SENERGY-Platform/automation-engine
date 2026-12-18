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

package events

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"

	"github.com/SENERGY-Platform/automation-engine/pkg/bpmn"
	"github.com/SENERGY-Platform/automation-engine/pkg/model"
)

// Swapped filter_ids of analytics operators (SNRGY-2174). A generic event source with filter_type
// operatorId names the output of an operator as "<pipeline id>:<operator id>", as
// event-deployment, the deploy dialog of the web-ui, analytics-serving and kafka2mqtt-manager write
// it; the pipeline request of analytics-flow-engine uses the opposite order,
// "<operator id>:<pipeline id>" in nodes[].inputs[].filterIds, so a pair taken from there arrives
// swapped. The describer reads the pipeline of every analytics selection anyway; only when it
// cannot read it, it reads the second part as pipeline, so that a correct pair costs no request
// more than before.

// swappedFilterIds is what the describer does with a swapped pair
type swappedFilterIds struct {
	// swap the pair back instead of rejecting it
	correct bool
	logger  *slog.Logger
}

// unreadablePipeline is the error of the describer for an analytics selection whose pipeline does
// not exist or the owner may not read; it reads as the validation error it wraps
type unreadablePipeline struct {
	elementId string
	err       error
}

func (this *unreadablePipeline) Error() string {
	return this.err.Error()
}

func (this *unreadablePipeline) Unwrap() error {
	return this.err
}

// WithSwappedFilterIds lets DescribeFilterIds look for swapped filter_ids (SNRGY-2174): correct
// swaps such a pair back, otherwise it is rejected. Both log a warning.
func (this *Describer) WithSwappedFilterIds(correct bool, logger *slog.Logger) *Describer {
	result := *this
	result.swapped = &swappedFilterIds{correct: correct, logger: logger}
	return &result
}

// DescribeFilterIds describes as Describe and returns the selections it described. The elements
// in filterIds took their analytics selection from filter_ids "<pipeline id>:<operator id>". When
// the pipeline of such an element cannot be read and its operator id is a pipeline with an
// operator of its pipeline id, the pair is swapped: it is rejected as bad request or, with
// correct, swapped back in the returned selections and described again. Any other failure of that
// read leaves the error of the describer. selections is not changed.
func (this *Describer) DescribeFilterIds(ctx context.Context, deployment model.Deployment, version int, process *bpmn.Process, selections map[string]model.Selection, filterIds []string) (result []model.EventDescription, groups []string, described map[string]model.Selection, err error) {
	described = selections
	// an element is swapped at most once, so that the loop ends whatever the pipelines answer
	candidates := slices.Clone(filterIds)
	for {
		result, groups, err = this.Describe(ctx, deployment, version, process, described)
		var unreadable *unreadablePipeline
		if err == nil || this.swapped == nil || !errors.As(err, &unreadable) || !slices.Contains(candidates, unreadable.elementId) {
			return result, groups, described, err
		}
		elementId := unreadable.elementId
		candidates = slices.DeleteFunc(candidates, func(id string) bool { return id == elementId })
		selection := described[elementId]
		received := selection.PipelineId + ":" + selection.OperatorId
		attrs := []any{"filter_ids", received, "deployment_id", deployment.Id, "element_id", elementId}
		swapped, probeErr := this.swappedPair(deployment.Owner, selection)
		if probeErr != nil {
			this.swapped.logger.WarnContext(ctx, "unable to check filter_ids of a generic event source for swapped parts", append(attrs, "error", probeErr)...)
			return result, groups, described, err
		}
		if !swapped {
			return result, groups, described, err
		}
		if !this.swapped.correct {
			this.swapped.logger.WarnContext(ctx, "swapped filter_ids of a generic event source", append(attrs, "handling", "reject")...)
			return nil, nil, described, model.BadRequest("filter_ids %q looks like \"<operator id>:<pipeline id>\"; a generic event source expects \"<pipeline id>:<operator id>\"", received)
		}
		selection.PipelineId, selection.OperatorId = selection.OperatorId, selection.PipelineId
		this.swapped.logger.WarnContext(ctx, "swapped filter_ids of a generic event source", append(attrs, "handling", "correct", "corrected_filter_ids", selection.PipelineId+":"+selection.OperatorId)...)
		described = maps.Clone(described)
		described[elementId] = selection
	}
}

// swappedPair reads the operator id of the selection as pipeline with the token of the owner and
// tells whether it has an operator with the pipeline id. A pipeline that does not exist or that
// the owner may not read is no swap; any other error tells nothing.
func (this *Describer) swappedPair(owner string, selection model.Selection) (bool, error) {
	token, err := this.tokens(owner)
	if err != nil {
		return false, err
	}
	pipeline, err := this.pipelines.Pipeline(token, selection.OperatorId)
	if pipelineUnreadable(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(pipeline.Operators, func(o PipelineOperator) bool { return o.Id == selection.PipelineId }), nil
}
