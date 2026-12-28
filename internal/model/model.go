// Package model is kritika's view of a language model and an embedder. A
// Stepper performs one model turn over typed messages and tools. Completer, a
// single tool call that returns structured JSON, is built on it. Adapters
// speak to the vendors' official SDKs.
package model

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/openai/openai-go/v4"

	"github.com/home-operations/kritika/internal/retryafter"
	"github.com/home-operations/kritika/internal/tuning"
)

// ProviderType selects the adapter a provider uses.
type ProviderType string

// Provider types kritika implements. OpenRouter is the OpenAI adapter at
// OpenRouter's URL with its server-side fallback and reported cost. OpenCode
// is the OpenAI adapter at OpenCode Go's URL. It names the conversation that
// each step belongs to, as the gateway asks.
const (
	ProviderOpenRouter ProviderType = "openrouter"
	ProviderOpenAI     ProviderType = "openai"
	ProviderAnthropic  ProviderType = "anthropic"
	ProviderOpenCode   ProviderType = "opencode"
	ProviderChatGPT    ProviderType = "chatgpt"
)

// Valid reports whether p is a provider type kritika implements.
func (p ProviderType) Valid() bool {
	switch p {
	case ProviderOpenRouter, ProviderOpenAI, ProviderAnthropic, ProviderOpenCode, ProviderChatGPT:
		return true
	}
	return false
}

// Role is who authored a message. The system prompt is not a message. It
// travels in StepRequest.System.
type Role string

// Message roles.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Valid reports whether r is a message role.
func (r Role) Valid() bool { return r == RoleUser || r == RoleAssistant }

// ToolCall is the model asking for a tool to run. Input is the arguments as
// the model wrote them, which need not match the tool's schema.
type ToolCall struct {
	ID    string
	Name  string
	Input json.RawMessage
}

// ToolResult answers the ToolCall whose ID is CallID.
type ToolResult struct {
	CallID  string
	Content string
	IsError bool
}

// Message is one turn of a conversation. A user message carries Text,
// ToolResults, or both. An assistant message carries Text, ToolCalls, or
// both.
type Message struct {
	Role        Role
	Text        string
	ToolCalls   []ToolCall
	ToolResults []ToolResult
	// ProviderOutput is an assistant turn as its provider returned it, which
	// that provider gets back in place of, or beside, Text and ToolCalls.
	// Other providers ignore it.
	ProviderOutput *ProviderOutput
}

// ToolDef describes a tool that the model can call. InputSchema is a JSON
// Schema object.
type ToolDef struct {
	Name        string
	Description string
	InputSchema json.RawMessage
}

// ToolChoiceMode says whether and which tool the model must call.
type ToolChoiceMode string

// Tool choice modes. The zero value behaves as ToolChoiceAuto.
const (
	ToolChoiceAuto     ToolChoiceMode = "auto"
	ToolChoiceRequired ToolChoiceMode = "required"
	ToolChoiceTool     ToolChoiceMode = "tool"
)

// Valid reports whether m is a tool choice mode.
func (m ToolChoiceMode) Valid() bool {
	switch m {
	case ToolChoiceAuto, ToolChoiceRequired, ToolChoiceTool:
		return true
	}
	return false
}

// ToolChoice constrains tool use in a step. Name is set iff Mode is
// ToolChoiceTool.
type ToolChoice struct {
	Mode ToolChoiceMode
	Name string
}

// Effort is how hard a model reasons on a step: the reasoning effort of the
// providers' APIs. The zero value leaves it to the provider's default.
type Effort string

// Effort levels, lowest first. OpenRouter and OpenAI take them all. The
// Anthropic Messages API has no level under low, so its adapter sends
// EffortNone and EffortMinimal as EffortLow. A level that a model lacks is
// the provider's to map or refuse.
const (
	EffortNone    Effort = "none"
	EffortMinimal Effort = "minimal"
	EffortLow     Effort = "low"
	EffortMedium  Effort = "medium"
	EffortHigh    Effort = "high"
	EffortXHigh   Effort = "xhigh"
	EffortMax     Effort = "max"
)

// Efforts lists the effort levels, lowest first.
var Efforts = []Effort{EffortNone, EffortMinimal, EffortLow, EffortMedium, EffortHigh, EffortXHigh, EffortMax}

// EffortLevels lists the effort levels for a message.
const EffortLevels = string(EffortNone) + ", " + string(EffortMinimal) + ", " + string(EffortLow) + ", " +
	string(EffortMedium) + ", " + string(EffortHigh) + ", " + string(EffortXHigh) + " or " + string(EffortMax)

// Valid reports whether e is an effort level.
func (e Effort) Valid() bool { return slices.Contains(Efforts, e) }

// StopReason is why the model ended its turn.
type StopReason string

// Stop reasons, normalised across providers.
const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopOther     StopReason = "other"
)

// Usage is the tokens that one or more steps spent. Input is the uncached
// part of the prompt. CacheRead and CacheWrite are the cached parts, which
// providers bill differently.
type Usage struct {
	Input      int64
	CacheRead  int64
	CacheWrite int64
	Output     int64
}

// Add returns the sum of u and v.
func (u Usage) Add(v Usage) Usage {
	return Usage{
		Input: u.Input + v.Input, CacheRead: u.CacheRead + v.CacheRead,
		CacheWrite: u.CacheWrite + v.CacheWrite, Output: u.Output + v.Output,
	}
}

// Prompt is the whole prompt, cached parts included.
func (u Usage) Prompt() int64 { return u.Input + u.CacheRead + u.CacheWrite }

// StepRequest is one model turn.
type StepRequest struct {
	// Model is the primary model id in the provider's namespace.
	Model string
	// Session names the conversation that the step belongs to. It is the same
	// for every step of that conversation: a review run's steps share one and
	// a follow-up has its own. Adapters whose provider routes or caches by
	// conversation send it. The other adapters ignore it.
	Session string
	// Fallbacks are tried, in order, if Model fails: by OpenRouter itself,
	// by the adapter for every other provider.
	Fallbacks []string
	System    string
	Messages  []Message
	Tools     []ToolDef
	// ToolChoice is ignored when Tools is empty.
	ToolChoice ToolChoice
	// MaxTokens bounds the answer. Zero means the adapter's default.
	MaxTokens int64
	// Effort is how hard the model reasons. Empty means the provider's
	// default.
	Effort Effort
	// Once says that no later step reads this one's prompt back. So adapters
	// leave it out of the provider's prompt cache, whose writes cost more
	// than an uncached prompt.
	Once bool
}

// StepResponse is the model's turn and what it cost.
type StepResponse struct {
	Text      string
	ToolCalls []ToolCall
	// ProviderOutput is the output to replay with this turn, nil for none.
	ProviderOutput *ProviderOutput
	Stop           StopReason
	Usage          Usage
	// CostUSD is the provider's reported cost, else the cost Pricing gives,
	// else zero.
	CostUSD float64
	// Unpriced means neither an upstream cost nor a configured price was
	// available. CostUSD is then zero, but the call was not known to be free.
	Unpriced bool
	// ChatGPTPlan identifies calls covered by a plan, whose per-call cost is zero.
	ChatGPTPlan bool
	// Model is the model that answered: the one OpenRouter reports after
	// its server-side fallback, else the one kritika asked for.
	Model string
	// Fallback says that one of StepRequest.Fallbacks answered, not Model.
	Fallback bool
	// Upstream is the provider that served the request, when known.
	Upstream string
}

// Stepper performs one model turn.
type Stepper interface {
	Step(ctx context.Context, req StepRequest) (StepResponse, error)
}

// StepperFunc is a Stepper made of one function.
type StepperFunc func(ctx context.Context, req StepRequest) (StepResponse, error)

// Step implements Stepper.
func (f StepperFunc) Step(ctx context.Context, req StepRequest) (StepResponse, error) {
	return f(ctx, req)
}

// CompletionRequest is one structured-output call.
type CompletionRequest struct {
	System string
	User   string
	// Model is the primary model id in the provider's namespace.
	Model string
	// Session is the conversation the call is, as StepRequest.Session.
	Session string
	// Fallbacks are tried, in order, if Model fails.
	Fallbacks []string
	// Schema is the JSON Schema that the answer must satisfy. The response
	// carries the raw JSON.
	Schema     json.RawMessage
	SchemaName string
	// Check, when set, reads the raw answer. An answer that it refuses is
	// ErrNoAnswer.
	Check     func(raw string) error `json:"-"`
	MaxTokens int64
	// Effort is how hard the model reasons, as StepRequest.Effort.
	Effort Effort
}

// CompletionResponse is the answer plus what it cost.
type CompletionResponse struct {
	// Raw is the JSON the model produced.
	Raw string
	// Model is the model that answered, as StepResponse.Model.
	Model string
	// Upstream is the provider that served the request, when known.
	Upstream string
	// InputTokens is the whole prompt, cached part included. CachedTokens is
	// the part that the provider served from its prompt cache, which it bills
	// at a discount.
	InputTokens  int64
	CachedTokens int64
	OutputTokens int64
	// CostUSD is the reported or computed cost, zero when neither is known.
	CostUSD float64
	// Unpriced is StepResponse.Unpriced.
	Unpriced bool
}

// Embedder turns texts into vectors and reports the tokens it spent.
type Embedder interface {
	Embed(ctx context.Context, inputs []string) (vectors [][]float32, tokens int64, err error)
}

// StepBudget bounds what the gateway spends on one step: its provider's
// attempts, their backoff, and the fallback's, all together. primary bounds
// a request to the step's provider and fallback one to its fallback's; a
// step with no fallback on another provider gives fallback as primary. The
// budget is one request to each and the waits between them. The step's
// provider gets at most its share of it before the fallback takes over
// (adapter.Call.Share). The waits are tuning's Model.StepBudgetWaits.
func StepBudget(primary, fallback time.Duration) time.Duration {
	return primary + fallback + tuning.Get().Model.StepBudgetWaits
}

// GatewayRequestTimeout bounds the runner's request to the gateway for a
// step of budget. It covers the budget, then the time that the gateway can
// take to charge and record an answered step before it writes the answer,
// tuning's Model.GatewaySettle. The charge and the record are each bounded
// within it on a context of their own. So the gateway gives up on, retries, or replaces a provider that
// stalls, and the runner never cuts that provider off first. And the gateway
// never abandons an answered step while it settles that step.
func GatewayRequestTimeout(budget time.Duration) time.Duration {
	return budget + tuning.Get().Model.GatewaySettle
}

// StepBudgetWithin is the budget a step gets when its runner waits
// requestTimeout for the answer, GatewayRequestTimeout the other way: what
// the gateway keeps under a runner that an older configuration, with
// shorter timeouts, sized. Zero or less when the runner waits no longer
// than the gateway settles a step.
func StepBudgetWithin(requestTimeout time.Duration) time.Duration {
	return requestTimeout - tuning.Get().Model.GatewaySettle
}

// NewStepper builds the adapter for a provider. An empty baseURL means the
// provider's default endpoint. provider identifies it: a turn's output goes
// back only to the provider that produced it, and "" keeps and replays none.
// headers and client can be nil. timeout bounds one request, tuning's
// Model.DefaultStepTimeout when zero. The adapter sends each request once, and
// once more without the replayed output when the provider refuses it: the
// gateway and the workers retry a step with the provider's retries
// (adapter.Step).
func NewStepper(
	t ProviderType, provider, baseURL, apiKey string, headers map[string]string, pricing Pricing, timeout time.Duration, client *http.Client,
) (Stepper, error) {
	switch t {
	case ProviderOpenRouter:
		baseURL = cmp.Or(baseURL, OpenRouterBaseURL)
		return NewOpenAI(OpenAIConfig{Provider: provider, BaseURL: baseURL, APIKey: apiKey, Headers: headers,
			HTTPClient: client, OpenRouter: true, Pricing: pricing, RequestTimeout: timeout})
	case ProviderOpenAI:
		// Set, so the client never falls back to OPENAI_BASE_URL.
		baseURL = cmp.Or(baseURL, OpenAIBaseURL)
		return NewOpenAI(OpenAIConfig{Provider: provider, BaseURL: baseURL, APIKey: apiKey, Headers: headers,
			HTTPClient: client, Pricing: pricing, RequestTimeout: timeout})
	case ProviderAnthropic:
		return NewAnthropic(AnthropicConfig{Provider: provider, BaseURL: baseURL, APIKey: apiKey, Headers: headers,
			HTTPClient: client, Pricing: pricing, RequestTimeout: timeout})
	case ProviderOpenCode:
		baseURL = cmp.Or(baseURL, OpenCodeBaseURL)
		return NewOpenAI(OpenAIConfig{Provider: provider, BaseURL: baseURL, APIKey: apiKey, Headers: headers,
			HTTPClient: client, OpenCode: true, Pricing: pricing, RequestTimeout: timeout})
	case ProviderChatGPT:
		return nil, errors.New("model: a chatgpt provider takes a token source, not a key")
	default:
		return nil, fmt.Errorf("model: provider type %q has no adapter", t)
	}
}

// SessionPlaceholder, in the value of a header a provider is configured
// with, stands for the step's Session. Such a header is sent with each step
// that names a session, and with no other request.
const SessionPlaceholder = "{session}"

// splitHeaders parts configured headers into those every request carries
// and those that carry a step's session.
func splitHeaders(h map[string]string) (static, session map[string]string) {
	static, session = map[string]string{}, map[string]string{}
	for k, v := range h {
		if strings.Contains(v, SessionPlaceholder) {
			session[k] = v
		} else {
			static[k] = v
		}
	}
	return static, session
}

// Where an openrouter, openai or opencode provider without a baseUrl goes.
// OpenCode Zen, the same gateway, is an opencode provider with its own
// baseUrl.
const (
	OpenRouterBaseURL = "https://openrouter.ai/api/v1"
	OpenAIBaseURL     = tuning.OpenAIBaseURL
	OpenCodeBaseURL   = "https://opencode.ai/zen/go/v1"
)

// checkRequest rejects a request that no provider can serve.
func checkRequest(req StepRequest) error {
	if req.Model == "" {
		return errors.New("model: request names no model")
	}
	for i, m := range req.Messages {
		if !m.Role.Valid() {
			return fmt.Errorf("model: messages[%d] has role %q", i, m.Role)
		}
	}
	switch c := req.ToolChoice; {
	case c.Mode == "":
	case !c.Mode.Valid():
		return fmt.Errorf("model: tool choice mode %q", c.Mode)
	case (c.Mode == ToolChoiceTool) != (c.Name != ""):
		return fmt.Errorf("model: tool choice %s must name a tool exactly when the mode is %s", c.Mode, ToolChoiceTool)
	}
	if req.Effort != "" && !req.Effort.Valid() {
		return fmt.Errorf("model: effort must be %s, got %q", EffortLevels, req.Effort)
	}
	return nil
}

// Transient reports whether a step failed in a way that another attempt can
// avoid. That is the case when the provider answered 408, 429, or a 5xx, or a
// 402 with a Retry-After header. It is also the case when the connection
// failed, timed out, or was cut. A provider's refusal of the request itself,
// any other 4xx, and a spent budget fail the same way again.
//
// OpenRouter answers 402 with a Retry-After when the account's in-flight
// requests exceed its balance, and says to retry after they settle. Its 402
// for an empty balance carries no Retry-After.
func Transient(err error) bool {
	if err == nil || errors.Is(err, ErrBudget) {
		return false
	}
	if e, ok := errors.AsType[*modelErrors](err); ok {
		// Another attempt starts over with the first model.
		return slices.ContainsFunc(e.errs, Transient)
	}
	if errors.Is(err, ErrUnavailable) {
		return true
	}
	status, resp := providerResponse(err)
	if status == http.StatusPaymentRequired {
		return resp != nil && resp.Header.Get(retryafter.Header) != ""
	}
	if status != 0 {
		return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
	}
	_, isNet := errors.AsType[net.Error](err)
	return isNet || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) ||
		errors.Is(err, context.DeadlineExceeded)
}

// RetryAfter is how long the provider that failed a step asked to wait
// before the next request, read as openai-go and anthropic-sdk-go read it:
// Retry-After-Ms in milliseconds, else Retry-After in seconds, fractions
// allowed, or as an HTTP date, and at most tuning's Model.RetryWaitCeiling.
// Zero when it asked nothing usable.
func RetryAfter(err error) time.Duration {
	_, resp := providerResponse(err)
	if resp == nil {
		return 0
	}
	return min(retryafter.ParseFractional(resp.Header, time.Now()), tuning.Get().Model.RetryWaitCeiling)
}

// ShouldRetry reports what the provider's answer in err says of retrying
// the step, in its x-should-retry header, and whether it says anything.
func ShouldRetry(err error) (retry, set bool) {
	_, resp := providerResponse(err)
	if resp == nil {
		return false, false
	}
	switch resp.Header.Get("X-Should-Retry") {
	case "true":
		return true, true
	case "false":
		return false, true
	}
	return false, false
}

// modelErrors is a step that failed on every model it was tried on, with each
// model's failure in order.
type modelErrors struct{ errs []error }

func (e *modelErrors) Error() string { return errors.Join(e.errs...).Error() }

func (e *modelErrors) Unwrap() []error { return e.errs }

// deciding is the failure in err whose headers say whether and when to try
// the step again. One that is worth another attempt goes before those that
// are not, and one that the provider answered before a failed connection,
// which has no headers. Then comes a transient failure that its provider says
// not to retry, whose header must not be lost behind another model's refusal.
func deciding(err error) error {
	e, ok := errors.AsType[*modelErrors](err)
	if !ok {
		return err
	}
	retryable := func(failure error) bool {
		if retry, set := ShouldRetry(failure); set {
			return retry
		}
		return Transient(failure)
	}
	answered := func(failure error) bool {
		status, _ := providerResponse(failure)
		return status != 0 && retryable(failure)
	}
	for _, decides := range []func(error) bool{answered, retryable, Transient} {
		if i := slices.IndexFunc(e.errs, decides); i >= 0 {
			return e.errs[i]
		}
	}
	return err
}

// providerResponse is the status and the response of the provider's error
// that decides in err, zero and nil when it holds none.
func providerResponse(err error) (int, *http.Response) {
	err = deciding(err)
	if e, ok := errors.AsType[*openai.Error](err); ok {
		return e.StatusCode, e.Response
	}
	if e, ok := errors.AsType[*anthropic.Error](err); ok {
		return e.StatusCode, e.Response
	}
	return 0, nil
}

// eachModel calls step with Model, then each fallback in turn until one
// succeeds, for providers without server-side fallback. It stops early when
// ctx is done, since every further attempt fails the same way.
func eachModel(ctx context.Context, req StepRequest, step func(modelID string) (StepResponse, error)) (StepResponse, error) {
	var errs []error
	for i, id := range append([]string{req.Model}, req.Fallbacks...) {
		resp, err := step(id)
		if err == nil {
			resp.Fallback = i > 0
			return resp, nil
		}
		errs = append(errs, fmt.Errorf("model: %s: %w", id, err))
		if ctx.Err() != nil {
			break
		}
	}
	return StepResponse{}, &modelErrors{errs: errs}
}
