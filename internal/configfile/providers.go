package configfile

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"

	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/tuning"
)

// Provider is a model endpoint. Keys are references, never values, so the
// file can live in git.
type Provider struct {
	Type ProviderType `yaml:"type"`
	// API selects the inference endpoint for an openai provider. Empty uses
	// Chat Completions.
	API string `yaml:"api,omitempty"`
	// BaseURL overrides the type's default endpoint.
	BaseURL string    `yaml:"baseUrl,omitempty"`
	APIKey  SecretRef `yaml:"apiKey"`
	// Pricing, keyed by model id or floating alias, computes the cost of
	// calls that the provider does not report a cost for. Without a price, such
	// calls are recorded as unpriced, at no cost, while their tokens still
	// count against limits.
	Pricing model.Pricing `yaml:"pricing,omitempty"`
	// Retries is how many more times each of these is tried on one of the
	// provider's models: a review's or a follow-up's step, the scorer's call,
	// or a split review's summary call. It applies after an attempt failed in
	// a way that another attempt can avoid (a 5xx, a 429, a timeout, a cut
	// connection). It is at most tuning's ConfigFile.MaxProviderRetries, and
	// zero tries once. A routing proxy that picks a model per request is
	// where it earns its keep. The embedder does not use it.
	Retries int `yaml:"retries,omitempty"`
	// Concurrency is how many calls can run at once on each of the
	// provider's models: the slots of the model that a review, a follow-up,
	// the scorer, an index run or a fallback step takes one of. A provider
	// of the instance has those slots once, and every account shares them.
	// A provider that an account declares has them for that account alone.
	// Unset, it is tuning's ConfigFile.DefaultConcurrency, or
	// ConfigFile.DefaultAccountConcurrency for an account's own. A
	// self-hosted server sets it to what it serves at
	// once; a fallback with less capacity than the review model sets its
	// own, so an outage of the review model's provider cannot move every
	// slot's load onto it.
	Concurrency int `yaml:"concurrency,omitempty"`
	// Timeout bounds one request to the provider for a step, the scorer's
	// call or a split review's summary call: a request it has not answered
	// by then fails as a timeout, which its Retries cover. Unset, it is
	// tuning's Model.DefaultStepTimeout; it is at most
	// ConfigFile.MaxProviderTimeout. A self-hosted model that takes longer than that over a large prompt
	// sets what its slowest answer takes, so the step is not abandoned and
	// sent again while the model is still at work on it. A review model's
	// and its fallback's timeouts, with the waits between attempts, are the
	// time one step gets at most (model.StepBudget).
	Timeout time.Duration `yaml:"timeout,omitempty"`
	// Headers are sent with every request to the provider, by name, and
	// replace kritika's own of the same name: a gateway's routing or
	// tagging headers, or its credential, given by reference as apiKey is.
	// model.SessionPlaceholder in a value stands for the conversation a
	// step belongs to. The embedder sends none of them.
	Headers map[string]ValueOrRef `yaml:"headers,omitempty"`

	apiKey  Secret
	headers map[string]Secret
	id      string
}

// ProviderAPIResponses selects the Responses API for an openai provider.
const ProviderAPIResponses = "responses"

// APIKeyValue returns the resolved API key.
func (p Provider) APIKeyValue() Secret { return p.apiKey }

// HeaderValues returns the resolved headers.
func (p Provider) HeaderValues() map[string]string {
	out := make(map[string]string, len(p.headers))
	for k, v := range p.headers {
		out[k] = v.Value()
	}
	return out
}

// HeaderSecrets returns the resolved values of the headers given by
// reference. An inline value is not a secret.
func (p Provider) HeaderSecrets() []string {
	var out []string
	for name, h := range p.Headers {
		if !h.Ref.empty() {
			out = append(out, p.headers[name].Value())
		}
	}
	return out
}

// ID identifies this provider, assigned when the file is parsed, so accounts
// with the same provider name stay separate. A chatgpt provider's sign-in is
// stored under it, and a conversation names by it the provider whose reasoning
// it holds.
func (p Provider) ID() string { return p.id }

// Provider is the model provider name refers to for account t: the account's
// own when it declares one by that name, else the instance's. t can be nil.
// A file not built by Parse gets its providers' IDs here.
func (f *File) Provider(t *Account, name string) (Provider, bool) {
	if t != nil {
		if p, ok := t.Providers[name]; ok {
			p.id = providerID(t, name)
			p.Concurrency = cmp.Or(p.Concurrency, tuning.Get().ConfigFile.DefaultAccountConcurrency)
			p.Timeout = cmp.Or(p.Timeout, tuning.Get().Model.DefaultStepTimeout)
			return p, true
		}
	}
	p, ok := f.Providers[name]
	p.id = providerID(nil, name)
	if ok {
		p.Concurrency = cmp.Or(p.Concurrency, tuning.Get().ConfigFile.DefaultConcurrency)
		p.Timeout = cmp.Or(p.Timeout, tuning.Get().Model.DefaultStepTimeout)
	}
	return p, ok
}

// Slots are the slots of a model: how many calls can run at once on it.
// Shared slots are a model's of a provider of the instance, which every
// account takes from. The others are one account's alone.
type Slots struct {
	Limit  int
	Shared bool
}

// Slots are the slots of ref for account t: as many as the concurrency of
// ref's provider, shared unless the provider is the account's own. A ref of
// a provider that t cannot reach gets tuning's
// ConfigFile.DefaultAccountConcurrency of the account's own, so a lease on
// it is still possible; the call itself fails on the missing adapter.
func (f *File) Slots(t *Account, ref ModelRef) Slots {
	p, ok := f.Provider(t, ref.Provider())
	if !ok {
		return Slots{Limit: tuning.Get().ConfigFile.DefaultAccountConcurrency}
	}
	if t != nil {
		if _, own := t.Providers[ref.Provider()]; own {
			return Slots{Limit: p.Concurrency}
		}
	}
	return Slots{Limit: p.Concurrency, Shared: true}
}

// StepBudget is what a step on ref with fallback gets at most for account t
// (model.StepBudget): a request to ref's provider and one to fallback's,
// or a second to ref's when fallback is empty or on ref's own provider. A
// provider that t cannot reach gets tuning's Model.DefaultStepTimeout; the
// call itself fails on the missing adapter.
func (f *File) StepBudget(t *Account, ref, fallback ModelRef) time.Duration {
	primary := f.stepTimeout(t, ref)
	if fallback == "" || fallback.Provider() == ref.Provider() {
		return model.StepBudget(primary, primary)
	}
	return model.StepBudget(primary, f.stepTimeout(t, fallback))
}

func (f *File) stepTimeout(t *Account, ref ModelRef) time.Duration {
	if p, ok := f.Provider(t, ref.Provider()); ok {
		return p.Timeout
	}
	return tuning.Get().Model.DefaultStepTimeout
}

// UnpricedModel is a configured model whose calls will be unpriced.
type UnpricedModel struct {
	// Setting names where the file sets it, as its errors do.
	Setting string
	Ref     ModelRef
}

// UnpricedModels lists models from the file's own configuration: the review,
// fallback, agents', and confidence models. It lists those whose provider's
// API reports no cost, as anthropic's and openai's do not. Of those, it lists
// the ones whose pricing has no price under the model as written: its id, or
// the floating alias that prices whatever model it selects. A repository's
// .kritika.yaml is read only when it is reviewed, so its models are not
// listed.
func (f *File) UnpricedModels() []UnpricedModel {
	var out []UnpricedModel
	r := &f.Defaults.Overrides
	refs := append(r.Review.Model.refs(), namedRef{keyFallback, r.Review.Fallback},
		namedRef{keyScorer, r.Confidence.Model}, namedRef{keyScorerFallback, r.Confidence.Fallback})
	for i := range r.Review.Agents {
		a := &r.Review.Agents[i]
		refs = append(refs, namedRef{fmt.Sprintf("review.agents[%d].model", i), &a.Model},
			namedRef{fmt.Sprintf("review.agents[%d].fallback", i), &a.Fallback})
	}
	for _, m := range refs {
		if m.ref == nil || *m.ref == "" {
			continue
		}
		p, ok := f.Provider(nil, m.ref.Provider())
		if !ok || (p.Type != ProviderAnthropic && p.Type != ProviderOpenAI) {
			continue
		}
		if _, priced := p.Pricing[m.ref.Model()]; !priced {
			out = append(out, UnpricedModel{Setting: m.key, Ref: *m.ref})
		}
	}
	return out
}

// ChatGPTProviders returns the chatgpt providers account t can use, the
// instance's and its own, by name. t can be nil.
func (f *File) ChatGPTProviders(t *Account) map[string]Provider {
	out := map[string]Provider{}
	names := slices.Collect(maps.Keys(f.Providers))
	if t != nil {
		names = slices.AppendSeq(names, maps.Keys(t.Providers))
	}
	for _, name := range names {
		if p, _ := f.Provider(t, name); p.Type == ProviderChatGPT {
			out[name] = p
		}
	}
	return out
}

// providerID keeps accounts' providers of one name
// apart from each other and from the instance's.
func providerID(t *Account, name string) string {
	if t == nil {
		return name
	}
	return t.Key() + "/" + name
}

func (p *Provider) resolve(where, id string, s *secrets) error {
	p.id = id
	if p.Type == ProviderChatGPT {
		if !p.APIKey.empty() {
			return fmt.Errorf("configfile: %s.apiKey: a chatgpt provider uses a stored sign-in", where)
		}
		return nil
	}
	v, err := s.read(p.APIKey)
	if err != nil {
		return fmt.Errorf("configfile: %s.apiKey: %w", where, err)
	}
	p.apiKey = v
	p.headers = make(map[string]Secret, len(p.Headers))
	for _, name := range slices.Sorted(maps.Keys(p.Headers)) {
		h, err := p.Headers[name].resolve(s)
		if err != nil {
			return fmt.Errorf("configfile: %s.headers.%s: %w", where, name, err)
		}
		p.headers[name] = Secret{value: h}
	}
	return nil
}

// reservedHeaders are the headers of a provider request that apiKey, the
// SDKs, or Go's HTTP client set. They also include X-Api-Key, which will
// otherwise send a second key. All are canonicalized.
var reservedHeaders = []string{
	"Authorization", "X-Api-Key", "Host", "Content-Type", "Content-Length", "Content-Encoding",
	"Transfer-Encoding", "Connection", "Accept", "Accept-Encoding",
}

// placeholderRe matches what reads as a placeholder in a header's value,
// and not a JSON object, which has quotes or colons.
var placeholderRe = regexp.MustCompile(`\{[^{}\s"':,]+\}`)

// validateHeaders makes sure that the names and resolved values of a
// provider's headers are valid. Errors never quote a value, which can be a
// secret.
func (p Provider) validateHeaders(where string) error {
	if p.Type == ProviderChatGPT && len(p.Headers) > 0 {
		return fmt.Errorf("configfile: %s.headers: a chatgpt provider takes none", where)
	}
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(p.headers)) {
		hwhere := where + ".headers." + name
		canonical := http.CanonicalHeaderKey(name)
		v := p.headers[name].Value()
		switch {
		case !httpguts.ValidHeaderFieldName(name):
			return fmt.Errorf("configfile: %s: not a valid header name", hwhere)
		case slices.Contains(reservedHeaders, canonical),
			p.Type == ProviderOpenCode && canonical == http.CanonicalHeaderKey(model.OpenCodeSessionHeader):
			return fmt.Errorf("configfile: %s: kritika sets this header itself", hwhere)
		case seen[canonical]:
			return fmt.Errorf("configfile: %s: another header differs from it only in case", hwhere)
		case v == "":
			return fmt.Errorf("configfile: %s resolved to an empty value", hwhere)
		case !httpguts.ValidHeaderFieldValue(v):
			return fmt.Errorf("configfile: %s: the value has a character a header cannot carry", hwhere)
		case placeholderRe.MatchString(strings.ReplaceAll(v, model.SessionPlaceholder, "")):
			return fmt.Errorf("configfile: %s: %s is the only placeholder a value takes", hwhere, model.SessionPlaceholder)
		case !p.Headers[name].Ref.empty() && strings.Contains(v, model.SessionPlaceholder):
			// Masking knows a secret as it is configured, not as a step
			// fills it in.
			return fmt.Errorf("configfile: %s: %s goes in an inline value, not a secret", hwhere, model.SessionPlaceholder)
		}
		seen[canonical] = true
	}
	return nil
}

// validate makes sure that a provider's type, endpoint, key, retries,
// headers, and prices are valid.
func (p Provider) validate(where string) error {
	if !p.Type.Valid() {
		return fmt.Errorf("configfile: %s.type must be %s, %s, %s, %s or %s, got %q",
			where, ProviderOpenRouter, ProviderOpenAI, ProviderAnthropic, ProviderOpenCode, ProviderChatGPT, p.Type)
	}
	if p.API != "" && (p.Type != ProviderOpenAI || p.API != ProviderAPIResponses) {
		return fmt.Errorf("configfile: %s.api accepts only %q for an openai provider, got %q with type %q",
			where, ProviderAPIResponses, p.API, p.Type)
	}
	if p.BaseURL != "" {
		if u, err := url.Parse(p.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
			return fmt.Errorf("configfile: %s.baseUrl %q must be an absolute URL", where, p.BaseURL)
		}
	}
	if p.Type != ProviderChatGPT && p.apiKey.Value() == "" {
		return fmt.Errorf("configfile: %s.apiKey resolved to an empty value", where)
	}
	if p.Type == ProviderChatGPT && len(p.Pricing) > 0 {
		return fmt.Errorf("configfile: %s.pricing: a chatgpt provider is covered by a plan", where)
	}
	t := tuning.Get().ConfigFile
	if p.Retries < 0 || p.Retries > t.MaxProviderRetries {
		return fmt.Errorf("configfile: %s.retries must be between 0 and %d, got %d", where, t.MaxProviderRetries, p.Retries)
	}
	if p.Concurrency < 0 {
		return fmt.Errorf("configfile: %s.concurrency must be positive, got %d", where, p.Concurrency)
	}
	if p.Timeout < 0 || p.Timeout > t.MaxProviderTimeout {
		return fmt.Errorf("configfile: %s.timeout must be between 0 and %s, got %s", where, t.MaxProviderTimeout, p.Timeout)
	}
	if err := p.validateHeaders(where); err != nil {
		return err
	}
	for _, id := range slices.Sorted(maps.Keys(p.Pricing)) {
		price := p.Pricing[id]
		for _, rate := range []float64{price.Input, price.Output, price.CacheRead, price.CacheWrite} {
			if rate < 0 || math.IsNaN(rate) || math.IsInf(rate, 0) {
				return fmt.Errorf("configfile: %s.pricing.%s: prices must be finite and nonnegative", where, id)
			}
		}
		if err := checkAlias(where+".pricing", p.Type, id); err != nil {
			return err
		}
	}
	return nil
}

// validateAccountProviders makes sure that an account's own providers are
// valid: names that a model reference can carry, none that the instance's
// providers already use, each valid.
func (f *File) validateAccountProviders(where string, t *Account) error {
	for _, name := range slices.Sorted(maps.Keys(t.Providers)) {
		pwhere := where + ".providers." + name
		if !nameRe.MatchString(name) {
			return fmt.Errorf("configfile: %s: a provider name must be lowercase alphanumerics and hyphens, 1 to 63 characters", pwhere)
		}
		if _, ok := f.Providers[name]; ok {
			return fmt.Errorf("configfile: %s: the instance declares a provider by that name", pwhere)
		}
		if err := t.Providers[name].validate(pwhere); err != nil {
			return err
		}
	}
	return nil
}
