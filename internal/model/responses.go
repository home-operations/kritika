package model

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/packages/param"
	"github.com/openai/openai-go/v4/responses"
	"github.com/openai/openai-go/v4/shared"
)

// reasoningItem is the output item that carries the model's reasoning.
const reasoningItem = "reasoning"

// messageItem is the output item that carries the model's text.
const messageItem = "message"

// functionCallItem is the output item that carries one of its calls.
const functionCallItem = "function_call"

const encryptedContentCode = "invalid_encrypted_content"

var errEncryptedContent = errors.New("model: replayed reasoning refused")

func responseFailed(e responses.ResponseError) error {
	switch e.Code {
	case responses.ResponseErrorCodeServerError, responses.ResponseErrorCodeRateLimitExceeded:
		return fmt.Errorf("%w: %s: %s", ErrUnavailable, e.Code, e.Message)
	case encryptedContentCode:
		return fmt.Errorf("%w: %s", errEncryptedContent, e.Message)
	default:
		return fmt.Errorf("response failed: %s: %s", e.Code, e.Message)
	}
}

// responseParams configures stateless Responses requests. A final step has no
// reasoning for a later step to read back.
func responseParams(req StepRequest) responses.ResponseNewParams {
	p := responses.ResponseNewParams{Store: openai.Bool(false)}
	if !req.Once {
		p.Include = []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent}
	}
	if req.System != "" {
		p.Instructions = openai.String(req.System)
	}
	if req.Session != "" {
		p.PromptCacheKey = openai.String(req.Session)
	}
	if req.Effort != "" {
		p.Reasoning = shared.ReasoningParam{Effort: shared.ReasoningEffort(req.Effort)}
	}
	return p
}

func responseInput(messages []Message, provider, namespace string) (responses.ResponseNewParamsInputUnion, bool) {
	items := make(responses.ResponseInputParam, 0, len(messages))
	replayed := false
	for _, m := range messages {
		if replayable(m, provider, namespace) {
			replayed = true
			for _, item := range m.ProviderOutput.Items {
				items = append(items, param.Override[responses.ResponseInputItemUnionParam](item))
			}
			continue
		}
		items = append(items, responseInputItems(m, namespace)...)
	}
	return responses.ResponseNewParamsInputUnion{OfInputItemList: items}, replayed
}

func responseToolChoice(tool ToolChoice) responses.ResponseNewParamsToolChoiceUnion {
	var choice responses.ResponseNewParamsToolChoiceUnion
	switch tool.Mode {
	case ToolChoiceRequired:
		choice.OfToolChoiceMode = openai.Opt(responses.ToolChoiceOptionsRequired)
	case ToolChoiceTool:
		choice.OfFunctionTool = &responses.ToolChoiceFunctionParam{Name: tool.Name}
	default:
		choice.OfToolChoiceMode = openai.Opt(responses.ToolChoiceOptionsAuto)
	}
	return choice
}

func responseOutput(items []responses.ResponseOutputItemUnion, u responses.ResponseUsage, modelID, provider string) StepResponse {
	out := StepResponse{Stop: StopEndTurn, Model: modelID}
	if len(items) > 0 {
		out.ProviderOutput = &ProviderOutput{Provider: provider}
	}
	for _, item := range items {
		out.ProviderOutput.Items = append(out.ProviderOutput.Items, json.RawMessage(item.RawJSON()))
		switch item.Type {
		case messageItem:
			for _, part := range item.AsMessage().Content {
				out.Text += part.Text + part.Refusal
			}
		case functionCallItem:
			call := item.AsFunctionCall()
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: call.CallID, Name: call.Name, Input: json.RawMessage(cmp.Or(call.Arguments, "{}"))})
		}
	}
	if len(out.ToolCalls) > 0 {
		out.Stop = StopToolUse
	}
	cached, written := u.InputTokensDetails.CachedTokens, u.InputTokensDetails.CacheWriteTokens
	out.Usage = Usage{Input: max(u.InputTokens-cached-written, 0), CacheRead: cached, CacheWrite: written, Output: u.OutputTokens}
	return out
}

// responseItem is what replayable reads of an output item.
type responseItem struct {
	Type             string `json:"type"`
	Role             string `json:"role"`
	CallID           string `json:"call_id"`
	Namespace        string `json:"namespace"`
	EncryptedContent string `json:"encrypted_content"`
	Content          []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
	Summary []struct {
		Type string `json:"type"`
	} `json:"summary"`
}

// replayable reports whether m's output can go back to provider as it came,
// rather than as m's text and calls. The route refuses reasoning that it
// cannot read, which is any reasoning without its encrypted content or from
// another account. It also refuses reasoning that leads to no item. The items
// that it forwards are only the kinds that a turn returns, with text alone,
// since a runner sends them. They must add up to m's text and calls, which
// the loop can change in the meantime.
func replayable(m Message, provider, namespace string) bool {
	items := m.outputOf(provider)
	if len(items) == 0 {
		return false
	}
	var text strings.Builder
	var calls []string
	var last string
	for _, raw := range items {
		var item responseItem
		if err := json.Unmarshal(raw, &item); err != nil {
			return false
		}
		switch item.Type {
		case reasoningItem:
			if item.EncryptedContent == "" {
				return false
			}
			for _, part := range item.Summary {
				if part.Type != "summary_text" {
					return false
				}
			}
			for _, part := range item.Content {
				if part.Type != "reasoning_text" {
					return false
				}
			}
		case messageItem:
			if item.Role != string(RoleAssistant) {
				return false
			}
			for _, part := range item.Content {
				if part.Type != "output_text" && part.Type != "refusal" {
					return false
				}
				text.WriteString(part.Text + part.Refusal)
			}
		case functionCallItem:
			if item.Namespace != "" && item.Namespace != namespace {
				return false
			}
			calls = append(calls, item.CallID)
		default:
			return false
		}
		last = item.Type
	}
	return last != reasoningItem && m.holds(text.String(), calls)
}

// responseInputItems maps one message to input items: tool results first, as
// function call outputs, then the text, then an assistant's calls, in the
// namespace they were made in. A tool error is marked in the output's
// text, as chat completions marks it.
func responseInputItems(m Message, namespace string) []responses.ResponseInputItemUnionParam {
	items := make([]responses.ResponseInputItemUnionParam, 0, 1+len(m.ToolCalls)+len(m.ToolResults))
	for _, r := range m.ToolResults {
		content := r.Content
		if r.IsError {
			content = toolErrorPrefix + content
		}
		item := responses.ResponseInputItemParamOfFunctionCallOutput(content)
		item.OfFunctionCallOutput.CallID = openai.String(r.CallID)
		if namespace != "" {
			item.OfFunctionCallOutput.Namespace = openai.String(namespace)
		}
		items = append(items, item)
	}
	if m.Text != "" || (m.Role == RoleUser && len(m.ToolResults) == 0) {
		items = append(items, responses.ResponseInputItemParamOfMessage(m.Text, responses.EasyInputMessageRole(m.Role)))
	}
	for _, call := range m.ToolCalls {
		item := responses.ResponseInputItemParamOfFunctionCall(cmp.Or(string(call.Input), "{}"), call.ID, call.Name)
		if namespace != "" {
			item.OfFunctionCall.Namespace = openai.String(namespace)
		}
		items = append(items, item)
	}
	return items
}
