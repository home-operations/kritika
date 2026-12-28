package model

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/openai/openai-go/v4"
	"github.com/openai/openai-go/v4/option"
	"github.com/openai/openai-go/v4/responses"

	"github.com/home-operations/kritika/internal/chatgpt"
	"github.com/home-operations/kritika/internal/tuning"
)

// TokenSource is where the ChatGPT adapter gets the bearer token each
// request carries. A plan's access token lasts an hour and the source
// renews it, where a provider's API key is fixed for the process.
type TokenSource interface {
	// Token is the token to send now, kept current by the leader.
	Token(ctx context.Context) (string, error)
	// Expire marks the token spent after the provider refused it, so the
	// leader renews it before its scheduled expiry.
	Expire(ctx context.Context, token string) error
}

// ErrPlanLimit is a step that the ChatGPT plan refused because its usage
// limit is reached. The adapter then sends nothing on the plan for tuning's
// Model.PlanPause, as OpenAI asks. It fails every step the same way, and the
// fallback takes those steps. The plan's owner sees the limit under
// ChatGPT's usage settings.
var ErrPlanLimit = errors.New("model: chatgpt: the plan's usage limit is reached")

// ErrUnavailable is a provider that failed to serve a request for a passing
// reason of its own. It is the ChatGPT route that failed to read the plan's
// usage. It is also a Responses API result that failed on a server error or
// a rate limit. Transient.
var ErrUnavailable = errors.New("model: provider unavailable")

// Error codes of the ChatGPT plan route.
const (
	planLimitCode           = "subscription_sharing_usage_limit_exceeded"
	planUnavailableCode     = "subscription_sharing_usage_unavailable"
	planUserUnavailableCode = "subscription_sharing_user_unavailable"
)

// toolNamespace groups kritika's tools: the route takes function tools
// in a namespace, not at the top level.
const toolNamespace = "kritika"

// ChatGPTConfig configures a ChatGPT plan adapter.
type ChatGPTConfig struct {
	// BaseURL is the API root, ".../v1". Empty means OpenAI's.
	BaseURL string
	// Provider names the provider the adapter serves. Its output is
	// replayed only to the same provider.
	Provider string
	Tokens   TokenSource
	// HTTPClient can be nil.
	HTTPClient *http.Client
	// ObserveAllowances receives quota data when the upstream supplies it.
	ObserveAllowances func(context.Context, []chatgpt.Allowance)
	// RequestTimeout is as OpenAIConfig.RequestTimeout.
	RequestTimeout time.Duration
}

// ChatGPT is a Stepper over the Responses API on a ChatGPT Plus or Pro plan,
// signed in through Sign in with ChatGPT (internal/chatgpt). The route takes
// streamed, unstored requests with the conversation sent whole each step, as
// kritika sends it, and refuses max_output_tokens, so MaxTokens is not sent.
// Every request is sent once. The gateway owns retrying.
type ChatGPT struct {
	client            openai.Client
	httpClient        *http.Client
	baseURL           string
	provider          string
	tokens            TokenSource
	now               func() time.Time
	observeAllowances func(context.Context, []chatgpt.Allowance)
	catalogCache      modelCatalog[string]

	mu          sync.Mutex
	pausedUntil time.Time
}

// NewChatGPT builds the adapter.
func NewChatGPT(cfg ChatGPTConfig) (*ChatGPT, error) {
	if cfg.Tokens == nil {
		return nil, errors.New("model: chatgpt: a token source is required")
	}
	baseURL := cmp.Or(cfg.BaseURL, OpenAIBaseURL)
	if err := checkBaseURL(baseURL); err != nil {
		return nil, fmt.Errorf("model: chatgpt: %w", err)
	}
	opts := append(withoutEnvironment(),
		option.WithBaseURL(withoutUserinfo(baseURL)), option.WithHeader("User-Agent", userAgent()),
		option.WithMaxRetries(0), option.WithRequestTimeout(cmp.Or(cfg.RequestTimeout, tuning.Get().Model.DefaultStepTimeout)),
	)
	return &ChatGPT{client: openai.NewClient(opts...), httpClient: cfg.HTTPClient, baseURL: baseURL, provider: cfg.Provider,
		tokens: cfg.Tokens, now: time.Now, observeAllowances: cfg.ObserveAllowances}, nil
}

// withToken sends one request with the plan's token.
func (c *ChatGPT) withToken(token string) option.RequestOption {
	return option.WithHTTPClient(bearerClient(c.httpClient, c.baseURL, token))
}

// Step implements Stepper. Every call on the plan, failed or not, is
// marked as the plan's.
func (c *ChatGPT) Step(ctx context.Context, req StepRequest) (StepResponse, error) {
	resp, err := c.send(ctx, req)
	resp.ChatGPTPlan = true
	return resp, err
}

func (c *ChatGPT) send(ctx context.Context, req StepRequest) (StepResponse, error) {
	if err := checkRequest(req); err != nil {
		return StepResponse{}, err
	}
	params, replayed, err := chatGPTParams(req, c.provider)
	if err != nil {
		return StepResponse{}, err
	}
	token, err := c.tokens.Token(ctx)
	if err != nil {
		return StepResponse{}, fmt.Errorf("model: chatgpt: %w", err)
	}
	resp, err := eachModel(ctx, req, func(id string) (StepResponse, error) {
		resp, err := c.step(ctx, params, id, token)
		if replayed && errors.Is(err, errEncryptedContent) {
			// The route refuses reasoning that it can no longer read, for
			// example after its keys rotate. The step goes again with every
			// turn as its text and calls.
			plain := params
			plain.Input, _ = responseInput(req.Messages, "", toolNamespace)
			return c.step(ctx, plain, id, token)
		}
		return resp, err
	})
	if req.Once {
		resp.ProviderOutput = nil
	}
	// A provider can echo its bearer token in an error or response. Dynamic
	// credentials are absent from the configuration's transcript mask.
	mask := func(s string) string { return strings.ReplaceAll(s, token, "***") }
	resp.Text = mask(resp.Text)
	for i := range resp.ToolCalls {
		resp.ToolCalls[i].Input = json.RawMessage(mask(string(resp.ToolCalls[i].Input)))
	}
	if out := resp.ProviderOutput; out != nil {
		for i := range out.Items {
			out.Items[i] = json.RawMessage(mask(string(out.Items[i])))
		}
	}
	if err != nil {
		err = &chatGPTError{err: err, text: mask(err.Error())}
	}
	return resp, err
}

type chatGPTError struct {
	err  error
	text string
}

func (e *chatGPTError) Error() string { return e.text }
func (e *chatGPTError) Unwrap() error { return e.err }

// step sends one request and reads its stream to the end. The step succeeds
// only on response.completed. A stream that ends before it is a cut
// connection, which is transient.
func (c *ChatGPT) step(ctx context.Context, params responses.ResponseNewParams, modelID, token string) (StepResponse, error) {
	if err := c.pausedError(); err != nil {
		return StepResponse{}, err
	}
	modelID, _, err := resolve(modelID, func(family string) (string, error) { return c.resolveLatest(ctx, token, family) })
	if err != nil {
		return StepResponse{}, err
	}
	params.Model = modelID
	var raw *http.Response
	stream := c.client.Responses.NewStreaming(ctx, params, c.withToken(token), option.WithResponseInto(&raw))
	defer func() { _ = stream.Close() }()
	var allowances []chatgpt.Allowance
	if raw != nil {
		allowances = chatgpt.AllowancesFromHeaders(raw.Header, c.now())
	}
	defer func() {
		if c.observeAllowances != nil && len(allowances) > 0 {
			for i := range allowances {
				allowances[i].LimitID = strings.ReplaceAll(allowances[i].LimitID, token, "***")
			}
			c.observeAllowances(ctx, allowances)
		}
	}()
	var completed *responses.Response
	var done []responses.ResponseOutputItemUnion
	for stream.Next() {
		ev := stream.Current()
		switch ev.Type {
		case "codex.rate_limits":
			if a, ok := chatgpt.AllowanceFromEvent(ev.RawJSON(), c.now()); ok {
				allowances = append(allowances, a)
			}
		case "response.completed":
			completed = &ev.Response
		case "response.output_item.done":
			done = append(done, ev.Item)
		case "response.failed":
			return StepResponse{}, c.failed(ev.Response.Error)
		case "response.incomplete":
			// The route takes no max_output_tokens, but the model's own cap
			// still cuts answers off. What it said goes back the way that the
			// other adapters return a cut-off answer.
			if ev.Response.IncompleteDetails.Reason == "max_output_tokens" {
				resp := c.response(ev.Response, modelID, done)
				resp.Stop = StopMaxTokens
				return resp, nil
			}
			return StepResponse{}, fmt.Errorf("response incomplete: %s", cmp.Or(ev.Response.IncompleteDetails.Reason, "no reason given"))
		case "error":
			return StepResponse{}, c.failed(responses.ResponseError{Code: responses.ResponseErrorCode(ev.Code), Message: ev.Message})
		}
	}
	if err := stream.Err(); err != nil {
		return StepResponse{}, c.refused(ctx, token, err)
	}
	if completed == nil {
		return StepResponse{}, fmt.Errorf("stream ended before response.completed: %w", io.ErrUnexpectedEOF)
	}
	return c.response(*completed, modelID, done), nil
}

// response reads the response's output. It reads the message's text and
// refusal, and the function calls, whose call ids the tool results answer. It
// also reads every item as it came, for the next step to replay. The route
// sends each finished item as response.output_item.done. It can leave the
// final response's output empty or partial. So those items, in the order they
// came, are the output whenever any came, as Codex reads them. The final
// response's output is the output only when none came.
func (c *ChatGPT) response(r responses.Response, modelID string, done []responses.ResponseOutputItemUnion) StepResponse {
	if len(done) > 0 {
		r.Output = done
	}
	return responseOutput(r.Output, r.Usage, modelID, c.provider)
}

// failed classifies a response.failed, which the route can send after the
// stream opened, by its code.
func (c *ChatGPT) failed(e responses.ResponseError) error {
	switch code := string(e.Code); code {
	case planLimitCode:
		c.pause()
		return fmt.Errorf("%w: %s", ErrPlanLimit, e.Message)
	case planUnavailableCode, planUserUnavailableCode:
		return fmt.Errorf("%w: %s: %s", ErrUnavailable, code, e.Message)
	default:
		return responseFailed(e)
	}
}

// refused classifies a request that the server refused before the stream
// opened. A plan at its limit pauses the adapter. A token that the server
// rejected is renewed before the next step. Everything else keeps the SDK's
// error, whose status Transient reads.
func (c *ChatGPT) refused(ctx context.Context, token string, err error) error {
	apiErr, ok := errors.AsType[*openai.Error](err)
	if !ok {
		return err
	}
	switch {
	case apiErr.Code == planLimitCode:
		c.pause()
		return fmt.Errorf("%w: %s", ErrPlanLimit, apiErr.Message)
	case apiErr.StatusCode == http.StatusUnauthorized:
		if expireErr := c.tokens.Expire(ctx, token); expireErr != nil {
			return fmt.Errorf("model: chatgpt: mark rejected token: %w", errors.Join(err, expireErr))
		}
	case apiErr.Code == encryptedContentCode:
		return fmt.Errorf("%w: %w", errEncryptedContent, openAIError(err))
	}
	if apiErr.RawJSON() == "" && apiErr.Response != nil && apiErr.Response.Body != nil {
		// A refusal before the Responses layer, admission or routing, comes
		// as {"detail": "..."} rather than the API's error object, which
		// the SDK keeps only as the response's body.
		limit := int64(tuning.Get().Model.PlanErrorBodyBytes)
		if body, rerr := io.ReadAll(io.LimitReader(apiErr.Response.Body, limit)); rerr == nil && len(body) > 0 {
			return fmt.Errorf("%w %s", err, strings.TrimSpace(string(body)))
		}
	}
	return openAIError(err)
}

func (c *ChatGPT) pause() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pausedUntil = c.now().Add(tuning.Get().Model.PlanPause)
}

func (c *ChatGPT) paused() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pausedUntil, c.now().Before(c.pausedUntil)
}

func (c *ChatGPT) pausedError() error {
	if until, paused := c.paused(); paused {
		return fmt.Errorf("%w; nothing is sent on the plan until %s", ErrPlanLimit, until.UTC().Format(time.TimeOnly))
	}
	return nil
}

// chatGPTParams maps everything but the model, which each attempt sets. It
// replays the output that provider produced, and reports whether it replayed
// any. The system prompt goes as instructions, since the route rejects system
// messages, and the tools go in one namespace. The session keys the prompt
// cache, since every step resends the whole conversation unstored. A step
// that no later step reads back has no reasoning to carry.
func chatGPTParams(req StepRequest, provider string) (responses.ResponseNewParams, bool, error) {
	p := responseParams(req)
	if !req.Once {
		p.Include = []responses.ResponseIncludable{responses.ResponseIncludableReasoningEncryptedContent}
	}
	var replayed bool
	p.Input, replayed = responseInput(req.Messages, provider, toolNamespace)
	if len(req.Tools) == 0 {
		return p, replayed, nil
	}
	ns := responses.NamespaceToolParam{Name: toolNamespace, Description: "The tools of kritika, the code reviewer running this conversation."}
	for _, t := range req.Tools {
		fn := responses.NamespaceToolToolFunctionParam{Name: t.Name}
		if t.Description != "" {
			fn.Description = openai.String(t.Description)
		}
		if len(t.InputSchema) > 0 {
			var schema map[string]any
			if err := json.Unmarshal(t.InputSchema, &schema); err != nil {
				return p, false, fmt.Errorf("model: tool %s: input schema: %w", t.Name, err)
			}
			fn.Parameters = schema
		}
		ns.Tools = append(ns.Tools, responses.NamespaceToolToolUnionParam{OfFunction: &fn})
	}
	p.Tools = []responses.ToolUnionParam{{OfNamespace: &ns}}
	p.ToolChoice = responseToolChoice(req.ToolChoice)
	return p, replayed, nil
}
