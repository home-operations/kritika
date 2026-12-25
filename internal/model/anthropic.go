package model

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/home-operations/kritika/internal/tuning"
)

// AnthropicConfig configures an Anthropic Messages adapter.
type AnthropicConfig struct {
	// Provider is as OpenAIConfig.Provider.
	Provider string
	// BaseURL is the API root, without "/v1". Empty means the SDK's default.
	BaseURL string
	APIKey  string
	// Headers are as OpenAIConfig.Headers.
	Headers map[string]string
	// HTTPClient can be nil.
	HTTPClient *http.Client
	Pricing    Pricing
	// RequestTimeout is as OpenAIConfig.RequestTimeout.
	RequestTimeout time.Duration
}

// Anthropic is a Stepper over the Anthropic Messages API.
type Anthropic struct {
	client         anthropic.Client
	provider       string
	sessionHeaders map[string]string
	pricing        Pricing
	now            func() time.Time
	catalogCache   modelCatalog[anthropic.ModelInfo]
}

// NewAnthropic builds the adapter. It ignores the SDK's environment and
// profile credentials so that only the configured key is ever sent.
func NewAnthropic(cfg AnthropicConfig) (*Anthropic, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("model: anthropic: an API key is required")
	}
	opts := []option.RequestOption{
		option.WithoutEnvironmentDefaults(), option.WithAPIKey(cfg.APIKey), option.WithHeader("User-Agent", userAgent()),
		// The gateway owns retrying. The SDK's own retries will otherwise
		// multiply its attempts.
		option.WithMaxRetries(0), option.WithRequestTimeout(cmp.Or(cfg.RequestTimeout, tuning.Get().Model.DefaultStepTimeout)),
	}
	if cfg.BaseURL != "" {
		if err := checkBaseURL(cfg.BaseURL); err != nil {
			return nil, fmt.Errorf("model: anthropic: %w", err)
		}
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	if cfg.HTTPClient != nil {
		opts = append(opts, option.WithHTTPClient(cfg.HTTPClient))
	}
	static, session := splitHeaders(cfg.Headers)
	for k, v := range static {
		opts = append(opts, option.WithHeader(k, v))
	}
	return &Anthropic{client: anthropic.NewClient(opts...), provider: cfg.Provider, sessionHeaders: session, pricing: cfg.Pricing,
		now: time.Now}, nil
}

// Step implements Stepper.
func (a *Anthropic) Step(ctx context.Context, req StepRequest) (StepResponse, error) {
	if err := checkRequest(req); err != nil {
		return StepResponse{}, err
	}
	params, replayed, err := anthropicParams(req, a.provider)
	if err != nil {
		return StepResponse{}, err
	}
	var opts []option.RequestOption
	if req.Session != "" {
		for k, v := range a.sessionHeaders {
			opts = append(opts, option.WithHeader(k, strings.ReplaceAll(v, SessionPlaceholder, req.Session)))
		}
	}
	return eachModel(ctx, req, func(id string) (StepResponse, error) {
		id, alias, err := resolve(id, func(family string) (string, error) { return a.resolveLatest(ctx, family, req.Effort) })
		if err != nil {
			return StepResponse{}, err
		}
		resp, err := a.step(ctx, params, id, alias, opts...)
		if replayed {
			resp, err = resend(resp, err, func() (StepResponse, error) {
				plain, _, err := anthropicParams(req, "")
				if err != nil {
					return StepResponse{}, err
				}
				return a.step(ctx, plain, id, alias, opts...)
			})
		}
		if req.Once {
			resp.ProviderOutput = nil
		}
		return resp, err
	})
}

// step sends modelID, priced under alias when it has no price of its own.
func (a *Anthropic) step(
	ctx context.Context, params anthropic.MessageNewParams, modelID, alias string, opts ...option.RequestOption,
) (StepResponse, error) {
	params.Model = modelID
	msg, err := a.client.Messages.New(ctx, params, opts...)
	if err != nil {
		return StepResponse{}, err
	}
	out := StepResponse{Stop: anthropicStop(msg.StopReason), Model: modelID}
	blocks := make([]json.RawMessage, len(msg.Content))
	thought := false
	for i, b := range msg.Content {
		blocks[i] = json.RawMessage(b.RawJSON())
		switch b.Type {
		case textBlock:
			out.Text += b.Text
		case "tool_use":
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: b.ID, Name: b.Name, Input: b.Input})
		case thinkingBlock, redactedThinkingBlock:
			thought = true
		}
	}
	if thought && a.provider != "" {
		out.ProviderOutput = &ProviderOutput{Provider: a.provider, Items: blocks}
	}
	u := msg.Usage
	out.Usage = Usage{Input: u.InputTokens, CacheRead: u.CacheReadInputTokens, CacheWrite: u.CacheCreationInputTokens, Output: u.OutputTokens}
	out.CostUSD, out.Unpriced = a.pricing.cost(modelID, alias, out.Usage)
	return out, nil
}

// The content blocks that a turn is made of, besides its tool calls.
const (
	textBlock             = "text"
	thinkingBlock         = "thinking"
	redactedThinkingBlock = "redacted_thinking"
)

func anthropicStop(s anthropic.StopReason) StopReason {
	switch s {
	case anthropic.StopReasonEndTurn:
		return StopEndTurn
	case anthropic.StopReasonToolUse:
		return StopToolUse
	case anthropic.StopReasonMaxTokens:
		return StopMaxTokens
	default:
		return StopOther
	}
}

// anthropicParams maps everything but the model, which each attempt sets. It
// replays the turns that provider produced, and reports whether it replayed
// any. The system prompt and the last block of the last message are cache
// breakpoints: the first caches the instructions, the second everything so
// far, which the next step of a tool loop reads back. A step no other reads
// back has none.
func anthropicParams(req StepRequest, provider string) (anthropic.MessageNewParams, bool, error) {
	p := anthropic.MessageNewParams{MaxTokens: req.MaxTokens}
	if p.MaxTokens <= 0 {
		p.MaxTokens = tuning.Get().Model.AnthropicMaxTokens
	}
	if req.Effort != "" {
		p.OutputConfig = anthropic.OutputConfigParam{Effort: anthropicEffort(req.Effort)}
	}
	if req.System != "" {
		p.System = []anthropic.TextBlockParam{{Text: req.System}}
		if !req.Once {
			p.System[0].CacheControl = anthropic.NewCacheControlEphemeralParam()
		}
	}
	replayed := false
	var last []anthropic.ContentBlockParamUnion
	for _, m := range req.Messages {
		blocks := anthropicReplay(m, provider)
		if len(blocks) > 0 {
			replayed = true
		} else {
			blocks = anthropicBlocks(m)
		}
		if len(blocks) == 0 {
			continue
		}
		if m.Role == RoleAssistant {
			p.Messages = append(p.Messages, anthropic.NewAssistantMessage(blocks...))
		} else {
			p.Messages = append(p.Messages, anthropic.NewUserMessage(blocks...))
		}
		last = blocks
	}
	if len(last) > 0 && !req.Once {
		if cc := last[len(last)-1].GetCacheControl(); cc != nil {
			*cc = anthropic.NewCacheControlEphemeralParam()
		}
	}
	if len(req.Tools) == 0 {
		return p, replayed, nil
	}
	for _, t := range req.Tools {
		schema, err := anthropicSchema(t.InputSchema)
		if err != nil {
			return p, false, fmt.Errorf("model: tool %s: input schema: %w", t.Name, err)
		}
		tool := anthropic.ToolParam{Name: t.Name, InputSchema: schema}
		if t.Description != "" {
			tool.Description = anthropic.String(t.Description)
		}
		p.Tools = append(p.Tools, anthropic.ToolUnionParam{OfTool: &tool})
	}
	switch req.ToolChoice.Mode {
	case ToolChoiceRequired:
		p.ToolChoice = anthropic.ToolChoiceUnionParam{OfAny: &anthropic.ToolChoiceAnyParam{}}
	case ToolChoiceTool:
		p.ToolChoice = anthropic.ToolChoiceParamOfTool(req.ToolChoice.Name)
	default:
		p.ToolChoice = anthropic.ToolChoiceUnionParam{OfAuto: &anthropic.ToolChoiceAutoParam{}}
	}
	return p, replayed, nil
}

// anthropicEffort is e as the Messages API spells it, whose levels run from
// low to max: the levels under low are sent as low.
func anthropicEffort(e Effort) anthropic.OutputConfigEffort {
	if e == EffortNone || e == EffortMinimal {
		return anthropic.OutputConfigEffortLow
	}
	return anthropic.OutputConfigEffort(e)
}

// anthropicBlocks maps one message. Tool results lead a user message, as the
// API requires. Empty text is dropped because the API rejects it.
func anthropicBlocks(m Message) []anthropic.ContentBlockParamUnion {
	blocks := make([]anthropic.ContentBlockParamUnion, 0, 1+len(m.ToolCalls)+len(m.ToolResults))
	for _, r := range m.ToolResults {
		res := anthropic.ToolResultBlockParam{ToolUseID: r.CallID, IsError: anthropic.Bool(r.IsError)}
		if r.Content != "" {
			res.Content = []anthropic.ToolResultBlockParamContentUnion{{OfText: &anthropic.TextBlockParam{Text: r.Content}}}
		}
		blocks = append(blocks, anthropic.ContentBlockParamUnion{OfToolResult: &res})
	}
	if m.Text != "" {
		blocks = append(blocks, anthropic.NewTextBlock(m.Text))
	}
	for _, c := range m.ToolCalls {
		input := c.Input
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		blocks = append(blocks, anthropic.NewToolUseBlock(c.ID, input, c.Name))
	}
	return blocks
}

// anthropicReplay is m's turn as provider returned it, block by block, or nil
// when it goes as m's text and calls instead. The API refuses thinking that is
// edited or out of its place, and on the newest models thinking whose earlier
// messages changed, so the turn goes back whole. The blocks that it forwards
// are only the kinds that a turn returns, since a runner sends them. They must
// add up to m's text and calls, which the loop can change in the meantime. A
// turn of thinking alone adds up to nothing, and m's text only stands in for
// it. The API takes such a turn when a user message follows. Empty text is
// dropped as anthropicBlocks drops it.
func anthropicReplay(m Message, provider string) []anthropic.ContentBlockParamUnion {
	var blocks []anthropic.ContentBlockParamUnion
	var text strings.Builder
	var calls []string
	for _, raw := range m.outputOf(provider) {
		var b anthropic.ContentBlockUnion
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil
		}
		switch b.Type {
		case thinkingBlock, redactedThinkingBlock:
		case textBlock:
			if b.Text == "" {
				continue
			}
			text.WriteString(b.Text)
		case "tool_use":
			calls = append(calls, b.ID)
		default:
			return nil
		}
		blocks = append(blocks, b.ToParam())
	}
	thinkingAlone := text.Len() == 0 && len(calls) == 0 && len(m.ToolCalls) == 0
	if !thinkingAlone && !m.holds(text.String(), calls) {
		return nil
	}
	return blocks
}

// anthropicSchema splits a JSON Schema object into the SDK's typed fields
// and passes every other keyword through unchanged.
func anthropicSchema(raw json.RawMessage) (anthropic.ToolInputSchemaParam, error) {
	var s anthropic.ToolInputSchemaParam
	if len(raw) == 0 {
		return s, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return s, err
	}
	s.Properties = m["properties"]
	if req, ok := m["required"].([]any); ok {
		for _, r := range req {
			name, ok := r.(string)
			if !ok {
				return s, fmt.Errorf("required holds %v, not a property name", r)
			}
			s.Required = append(s.Required, name)
		}
	}
	delete(m, "type")
	delete(m, "properties")
	delete(m, "required")
	if len(m) > 0 {
		s.ExtraFields = m
	}
	return s, nil
}
