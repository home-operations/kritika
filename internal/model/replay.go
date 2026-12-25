package model

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
)

// ProviderOutput is a turn as its provider returned it, in the provider's
// own JSON, for the parts that Message has no field for: the model's
// reasoning above all. Provider names the provider that produced it, since no
// other can read it back.
//
// A chatgpt provider's items are the turn's Responses output items, and an
// anthropic one's are its content blocks, each in the order they came. Any
// other provider's one item holds the fields of the turn's reasoning
// (reasoningOf).
type ProviderOutput struct {
	Provider string            `json:"provider"`
	Items    []json.RawMessage `json:"items"`
}

// Kinds is the type of each item, in order, or nil for no output. An item
// without a type is "". Kinds says what a turn with neither text nor a call
// held.
func (o *ProviderOutput) Kinds() []string {
	if o == nil || len(o.Items) == 0 {
		return nil
	}
	kinds := make([]string, len(o.Items))
	for i, raw := range o.Items {
		var item struct {
			Type string `json:"type"`
		}
		// A malformed item is reported as "": the kinds are diagnostic.
		_ = json.Unmarshal(raw, &item)
		kinds[i] = item.Type
	}
	return kinds
}

// outputOf is the items of m's turn that provider produced, nil when it
// produced none or provider is "".
func (m Message) outputOf(provider string) []json.RawMessage {
	if out := m.ProviderOutput; m.Role == RoleAssistant && out != nil && provider != "" && out.Provider == provider {
		return out.Items
	}
	return nil
}

// holds reports whether m's text is text and its calls are those of callIDs.
func (m Message) holds(text string, callIDs []string) bool {
	return text == m.Text && slices.EqualFunc(callIDs, m.ToolCalls, func(id string, c ToolCall) bool { return id == c.ID })
}

// resend is the answer to a step that replayed earlier turns' output. When
// the provider refused the request, other sends the step again without that
// output. Providers have no error code of their own for output they cannot
// read, so any refusal of the request counts. A refusal of the other request
// too says that the output was not the cause, and the first refusal stands.
func resend(resp StepResponse, err error, other func() (StepResponse, error)) (StepResponse, error) {
	if !requestRefused(err) {
		return resp, err
	}
	again, otherErr := other()
	if requestRefused(otherErr) {
		return resp, err
	}
	return again, otherErr
}

// requestRefused reports whether err is a provider's refusal of what a
// request says.
func requestRefused(err error) bool {
	status, _ := providerResponse(err)
	return status == http.StatusBadRequest || status == http.StatusUnprocessableEntity
}

// reasoningContent is the field of DeepSeek's API.
const reasoningContent = "reasoning_content"

// wantsReasoning reports whether err is DeepSeek's refusal of a request whose
// assistant messages lack reasoning_content. A refusal of a request that sent
// it, by its fields, says that the server does not know it.
func wantsReasoning(err error, sent []map[string]any) bool {
	return requestRefused(err) && strings.Contains(err.Error(), reasoningContent) &&
		!slices.ContainsFunc(sent, func(fields map[string]any) bool { return fields[reasoningContent] != nil })
}

// reasoningFields are the fields of an assistant message in which servers of
// the chat completions API return a model's reasoning and take it back:
// DeepSeek's, then OpenRouter's two.
var reasoningFields = []string{reasoningContent, "reasoning", "reasoning_details"}

// reasoningOf is the reasoning in an assistant message, or in the item that
// reasoningOutput made of one, by field. It is as the server wrote it, since a
// signed or encrypted part counts only unchanged. An empty field counts too:
// DeepSeek wants reasoning_content back from a turn without reasoning.
func reasoningOf(raw []byte) map[string]any {
	var message map[string]json.RawMessage
	// Unmarshal fails on a runner's malformed item, which holds no reasoning.
	_ = json.Unmarshal(raw, &message)
	reasoning := map[string]any{}
	for _, name := range reasoningFields {
		if value := message[name]; len(value) > 0 && string(value) != "null" {
			reasoning[name] = value
		}
	}
	return reasoning
}

// reasoningOutput is the output to keep of provider's assistant message raw,
// nil when it came without reasoning.
func reasoningOutput(provider string, raw string) *ProviderOutput {
	item := reasoningOf([]byte(raw))
	if provider == "" || len(item) == 0 {
		return nil
	}
	item["type"] = reasoningItem
	// Raw JSON values and a string always encode.
	b, _ := json.Marshal(item)
	return &ProviderOutput{Provider: provider, Items: []json.RawMessage{b}}
}

// replayedReasoning is, for each of messages, the reasoning fields to send
// back to provider with it, and whether there are any. DeepSeek refuses a
// request in which some assistant messages lack reasoning_content, so when one
// has it, or with fill, the others have it empty: a turn can come without
// reasoning, or from another provider.
func replayedReasoning(messages []Message, provider string, fill bool) (fields []map[string]any, replayed bool) {
	fields = make([]map[string]any, len(messages))
	for i, m := range messages {
		for _, item := range m.outputOf(provider) {
			fields[i] = reasoningOf(item)
			replayed = replayed || len(fields[i]) > 0
			fill = fill || fields[i][reasoningContent] != nil
		}
	}
	for i, m := range messages {
		if !fill || m.Role != RoleAssistant || fields[i][reasoningContent] != nil {
			continue
		}
		if fields[i] == nil {
			fields[i] = map[string]any{}
		}
		fields[i][reasoningContent] = ""
	}
	return fields, replayed
}
