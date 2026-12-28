package model

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/responses"
)

// stepResponses does not ask for encrypted reasoning. OpenAI returns it by
// default with an unstored response, and refuses a request that includes it
// for a model that does not reason.
func (o *OpenAI) stepResponses(ctx context.Context, req StepRequest, opts []option.RequestOption) (StepResponse, error) {
	p := responseParams(req)
	var replayed bool
	p.Input, replayed = responseInput(req.Messages, o.provider, "")
	if req.MaxTokens > 0 {
		p.MaxOutputTokens = openai.Int(req.MaxTokens)
	}
	for _, t := range req.Tools {
		// Responses can normalize schemas to strict mode. Kritika's tools
		// use optional properties and validate their own inputs.
		fn := responses.FunctionToolParam{Name: t.Name, Strict: openai.Bool(false)}
		if t.Description != "" {
			fn.Description = openai.String(t.Description)
		}
		if len(t.InputSchema) > 0 {
			if err := json.Unmarshal(t.InputSchema, &fn.Parameters); err != nil {
				return StepResponse{}, fmt.Errorf("model: tool %s: input schema: %w", t.Name, err)
			}
		}
		p.Tools = append(p.Tools, responses.ToolUnionParam{OfFunction: &fn})
	}
	if len(p.Tools) > 0 {
		p.ToolChoice = responseToolChoice(req.ToolChoice)
	}

	return o.eachModel(ctx, req, func(id, alias string) (StepResponse, error) {
		p.Model = id
		resp, err := o.sendResponse(ctx, p, alias, opts)
		if replayed && errors.Is(err, errEncryptedContent) {
			// The provider cannot read earlier reasoning, for example if the
			// API key changed projects. Preserve the turns as text and calls.
			plain := p
			plain.Input, _ = responseInput(req.Messages, "", "")
			resp, err = o.sendResponse(ctx, plain, alias, opts)
		}
		if req.Once || o.provider == "" {
			resp.ProviderOutput = nil
		}
		return resp, err
	})
}

func (o *OpenAI) sendResponse(
	ctx context.Context, p responses.ResponseNewParams, alias string, opts []option.RequestOption,
) (StepResponse, error) {
	r, err := o.client.Responses.New(ctx, p, opts...)
	if err != nil {
		if apiErr, ok := errors.AsType[*openai.Error](err); ok && apiErr.Code == encryptedContentCode {
			return StepResponse{}, fmt.Errorf("%w: %w", errEncryptedContent, openAIError(err))
		}
		return StepResponse{}, openAIError(err)
	}
	switch r.Status {
	case responses.ResponseStatusCompleted:
	case responses.ResponseStatusFailed:
		return StepResponse{}, responseFailed(r.Error)
	case responses.ResponseStatusIncomplete:
		if reason := r.IncompleteDetails.Reason; reason != "max_output_tokens" {
			return StepResponse{}, fmt.Errorf("response incomplete: %s", cmp.Or(reason, "no reason given"))
		}
	default:
		return StepResponse{}, fmt.Errorf("unexpected response status %q", r.Status)
	}

	resp := responseOutput(r.Output, r.Usage, p.Model, o.provider)
	if r.Status == responses.ResponseStatusIncomplete {
		resp.Stop = StopMaxTokens
	}
	var extra openAIUsageReport
	if raw := r.RawJSON(); raw != "" {
		if err := json.Unmarshal([]byte(raw), &extra); err != nil {
			return StepResponse{}, fmt.Errorf("decode response: %w", err)
		}
	}
	resp.Upstream = extra.Provider
	if cost, ok := reportedCost(extra.Usage.Cost); ok {
		resp.CostUSD = cost
	} else {
		resp.CostUSD, resp.Unpriced = o.price(resp.Model, p.Model, alias, nil, resp.Usage)
	}
	return resp, nil
}
