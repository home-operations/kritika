// Package configfile loads application policy and runtime configuration from
// YAML. Operational configuration supports environment variables. Policy and
// app declarations use the file.
//
// The file is loaded whole. The document is decoded with unknown keys
// rejected. Every secret reference is resolved, and every filter is compiled
// and smoke-tested. The loader makes sure that every invariant holds. All of
// this happens before any of the file is returned. A bad document is an
// error, and startup fails on it.
package configfile

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/home-operations/kritika/internal/agent"
	"github.com/home-operations/kritika/internal/chunk"
	"github.com/home-operations/kritika/internal/egresspolicy"
	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/tuning"
)

// ProviderType selects the model adapter a provider uses.
type ProviderType = model.ProviderType

// Provider types kritika implements. Each accepts a baseUrl, so any gateway
// compatible with the OpenAI or Anthropic API is a provider.
const (
	ProviderOpenRouter = model.ProviderOpenRouter
	ProviderOpenAI     = model.ProviderOpenAI
	ProviderAnthropic  = model.ProviderAnthropic
	ProviderOpenCode   = model.ProviderOpenCode
	ProviderChatGPT    = model.ProviderChatGPT
)

// Forge identifies which forge a connection talks to.
type Forge string

// Forges kritika serves: github.com through a GitHub App, and a Forgejo,
// GitLab or Gitea instance through a bot account.
const (
	ForgeGitHub  Forge = "github"
	ForgeForgejo Forge = "forgejo"
	ForgeGitLab  Forge = "gitlab"
	ForgeGitea   Forge = "gitea"
)

// SecretRef names the environment variable a secret value lives in. Values are resolved at load and never written back to
// disk or the database.
type SecretRef struct {
	Env string `yaml:"env,omitempty"`
}

// ValueOrRef is a setting given inline, or by a reference to where it
// lives like a secret's. It is for a value that is not secret but is often
// kept next to one.
type ValueOrRef struct {
	Value string
	Ref   SecretRef
}

// UnmarshalYAML takes a scalar as the value, or a mapping as the reference.
func (v *ValueOrRef) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		return n.Decode(&v.Value)
	}
	// Node.Decode drops the strictness Parse asked for, so Load asks again.
	return n.Load(&v.Ref, yaml.WithKnownFields())
}

// resolve is the value, read from its reference when it has one.
func (v ValueOrRef) resolve(s *secrets) (string, error) {
	if v.Ref.empty() {
		return v.Value, nil
	}
	secret, err := s.read(v.Ref)
	return secret.Value(), err
}

// Secret is a resolved secret value. Its String method redacts, so a Secret
// can be logged or formatted without leaking. Call Value to use it.
type Secret struct {
	value string
}

// Value returns the secret material.
func (s Secret) Value() string { return s.value }

// String redacts.
func (s Secret) String() string {
	if s.value == "" {
		return ""
	}
	return "<redacted>"
}

// GoString redacts in %#v output too.
func (s Secret) GoString() string { return s.String() }

// ModelRef names a model as "<provider>/<model>". The provider is a key of
// the account's or the instance's providers map, and model is whatever the
// provider accepts.
type ModelRef string

// Provider returns the provider half of the reference, or "" when the
// reference has no slash.
func (m ModelRef) Provider() string {
	p, _, ok := strings.Cut(string(m), "/")
	if !ok {
		return ""
	}
	return p
}

// Model returns the model half of the reference, or "" when the reference
// has no slash.
func (m ModelRef) Model() string {
	_, id, ok := strings.Cut(string(m), "/")
	if !ok {
		return ""
	}
	return id
}

// Models are the resolved completion roles. A role empty after resolution
// means the feature is off. The embedding model is not here: it is the
// instance's Embedding, since changing it reindexes every repository. The
// resolved types carry json tags because the dashboard's API serves them
// as they are.
type Models struct {
	Review   ModelRef `json:"review"`
	Fallback ModelRef `json:"fallback"`
	// Effort is how hard the review model, and the fallback that takes its
	// step, reasons. Empty leaves it to the provider.
	Effort model.Effort `json:"effort"`
	// Routes are the agents of review.agents that replace the default
	// pass, which Pick judges for a pull request. Review, Fallback, and
	// Effort are what a pull request that none picks gets.
	Routes []ModelRoute `json:"routes,omitempty"`
	// Route names the route Pick took for the pull request under review,
	// "" for none.
	Route string `json:"route,omitzero"`
}

// Limits bound what an account can consume, as resolved. A cap of zero is no
// cap.
type Limits struct {
	// ReviewsPerDay caps review passes per account per calendar day.
	ReviewsPerDay int `json:"reviewsPerDay"`
	// TokensPerMonth caps input plus output tokens per account per calendar
	// month.
	TokensPerMonth int64 `json:"tokensPerMonth"`
}

// LimitsSpec sets limits at the file's root or for one account. A limit that
// an account writes replaces the root's, so an explicit 0 lifts a cap the
// root set. One left out inherits it.
type LimitsSpec struct {
	ReviewsPerDay  *int   `yaml:"reviewsPerDay,omitempty"`
	TokensPerMonth *int64 `yaml:"tokensPerMonth,omitempty"`
}

// Defaults are the configuration values that the file writes at its root:
// they apply to every repository, and Limits to every account unless its
// entry sets its own.
type Defaults struct {
	Overrides `yaml:",inline"`
	Limits    LimitsSpec `yaml:"limits,omitempty"`
}

// Overrides are the repository configuration values that the admin writes
// at the file's root. A field that it writes replaces kritika's default,
// even when it is empty or zero. A field that it leaves out keeps it. Ignore
// globs are unioned instead, and rules add up by id. The keys are the ones a
// .kritika.yaml takes too, at the same level, with the admin's own beside
// them.
type Overrides struct {
	// Enabled is the default for existing repositories without a dashboard
	// choice. New forge discoveries wait for UI enablement.
	Enabled    *bool          `yaml:"enabled,omitempty"`
	Review     ReviewSpec     `yaml:"review,omitempty"`
	Confidence ConfidenceSpec `yaml:"confidence,omitempty"`
	Trigger    TriggerSpec    `yaml:"trigger,omitempty"`
	Comments   CommentsSpec   `yaml:"comments,omitempty"`
	Agent      Agent          `yaml:"agent,omitempty"`
	Rules      []Rule         `yaml:"rules,omitempty"`
	Context    []ContextFile  `yaml:"context,omitempty"`
	Skills     SkillsSpec     `yaml:"skills,omitempty"`
	// Ignore are globs of the paths kritika leaves out of a review's
	// context and of the index. A pull request that changes nothing else
	// is skipped. They add to kritika's own.
	Ignore []string `yaml:"ignore,omitempty"`
}

// ReviewSpec sets how a review is done. It sets the models. A role written
// here, even empty, replaces kritika's default. It sets how hard they reason,
// whether a finding must carry a suggested fix, whether the review commits
// its exact suggestions to the pull request, and whether and what it
// approves. It sets how many files can change since the last review before
// a re-review covers the whole pull request again. It also sets
// whether the summary draws the change's flow, and whether its footer states
// the pull request's spend.
type ReviewSpec struct {
	Model    *ReviewModel `yaml:"model,omitempty"`
	Fallback *ModelRef    `yaml:"fallback,omitempty"`
	// Effort is one of model.Efforts. Written empty, it leaves the effort
	// to the provider.
	Effort      *model.Effort `yaml:"effort,omitempty"`
	Fixes       *bool         `yaml:"fixes,omitempty"`
	Apply       *bool         `yaml:"apply,omitempty"`
	Approve     *Approve      `yaml:"approve,omitempty"`
	Incremental *int          `yaml:"incremental,omitempty"`
	Diagram     *bool         `yaml:"diagram,omitempty"`
	Cost        *bool         `yaml:"cost,omitempty"`
	// Agents are the agents that a review runs. Those with categories run
	// beside the default pass. The others replace it when their conditions
	// hold, and the first that holds does so.
	Agents []Reviewer `yaml:"agents,omitempty"`
}

// ConfidenceSpec sets how a review is judged. It sets the model that scores
// the reviewed pull request and the one that takes its call when it fails. A
// model written here, even empty, replaces kritika's default. It sets how
// hard they reason, the score that the pull request must reach, and whether
// the commit status fails under it. It also sets the admin's guidance to the
// scorer on rating risk and the least risk that a change to some paths is
// rated.
type ConfidenceSpec struct {
	Model        *ModelRef     `yaml:"model,omitempty"`
	Fallback     *ModelRef     `yaml:"fallback,omitempty"`
	Effort       *model.Effort `yaml:"effort,omitempty"`
	Threshold    *int          `yaml:"threshold,omitempty"`
	Gate         *Switch       `yaml:"gate,omitempty"`
	Instructions *string       `yaml:"instructions,omitempty"`
	Floors       RiskFloors    `yaml:"floors,omitempty"`
	// When are the conditions one of which a pull request must hold for to
	// be scored, as a rule's. None, or an empty list, scores every pull
	// request.
	When []When `yaml:"when,omitempty"`
}

// RiskFloors is the least risk a change is rated when it touches a path
// matching one of the level's globs, whatever the scorer says.
type RiskFloors map[review.Risk][]string

// Check makes sure that each of f's keys is a risk level and each of its
// globs is one that a setting can take.
func (f RiskFloors) Check() error {
	for _, level := range slices.Sorted(maps.Keys(f)) {
		if !level.Valid() {
			return fmt.Errorf("%s keys must be %s, got %q", keyFloors, review.RiskLevels, level)
		}
		for gi, g := range f[level] {
			if !ValidGlob(g) {
				return fmt.Errorf("%s.%s[%d] %q is not a valid glob", keyFloors, level, gi, g)
			}
		}
	}
	return nil
}

// Floor is the highest level in f that a path of changed matches, or
// review.RiskLow when none does, and the first such path in order. So the
// path named is the same for the same change however changed is listed.
func (f RiskFloors) Floor(changed []string) (review.Risk, string) {
	floor, at := review.RiskLow, ""
	changed = slices.Sorted(slices.Values(changed))
	for level, globs := range f {
		if level.Within(floor) {
			continue
		}
		if i := slices.IndexFunc(changed, func(p string) bool { return chunk.Matches(globs, p) }); i >= 0 {
			floor, at = level, changed[i]
		}
	}
	return floor, at
}

// Confidence is how a repository's reviews are judged, as resolved. With no
// Model nothing is scored.
type Confidence struct {
	Model ModelRef `json:"model"`
	// Fallback takes the scorer's call when Model fails, as Models.Fallback
	// takes a review's step.
	Fallback ModelRef `json:"fallback"`
	// Effort is how hard the model, and the fallback that takes its call,
	// reasons, as Models.Effort.
	Effort model.Effort `json:"effort"`
	// Threshold is the score, out of MaxConfidence, a pull request must
	// reach to be approved and, with Gate, for its commit status to pass.
	Threshold int `json:"threshold"`
	// Gate is true to fail the commit status under Threshold, so it can be
	// a required check. Off unless set: a score never blocks a merge
	// nobody asked it to, and the status only reports it. GateWhen are
	// confidence.gate's conditions, one of which a pull request must hold
	// for to be gated, none for every one. One they do not hold for shows
	// its score and passes.
	Gate     bool   `json:"gate"`
	GateWhen []When `json:"gateWhen,omitempty"`
	// Instructions are the admin's guidance to the scorer on rating risk.
	// A repository's own file cannot set them: a pull request must not be
	// able to talk its risk down.
	Instructions string `json:"instructions"`
	// Floors is the least risk a change to a path is rated, by level,
	// held in code whatever the scorer says. A repository's own file can
	// add to them, since a floor only raises a rating.
	Floors RiskFloors `json:"floors,omitempty"`
	// When are confidence.when's conditions, one of which a pull request
	// must hold for to be scored, none for every one. One they hold for no
	// longer is reviewed as if no model were set. WhenInRepo are a
	// repository file's own, one of which must hold as well.
	When       []When `json:"when,omitempty"`
	WhenInRepo []When `json:"whenInRepo,omitempty"`
	// RepoUnscored is a pull request WhenInRepo left unscored where the
	// admin asks for a score, so it is not approved: a repository's file
	// can narrow scoring, never lift the admin's risk policy by it.
	RepoUnscored bool `json:"repoUnscored,omitzero"`
}

// MaxConfidence is the highest score, and DefaultConfidenceThreshold the
// threshold no scope sets: a pull request passes only when nothing stands
// against it.
const (
	MaxConfidence              = review.MaxConfidence
	DefaultConfidenceThreshold = MaxConfidence
)

// TriggerSpec sets which pull requests get a review, and when.
type TriggerSpec struct {
	Filters `yaml:",inline"`
	// Limit pauses a pull request's automatic reviews once that many
	// complete, until someone resumes them. Zero never pauses.
	Limit *int `yaml:"limit,omitempty"`
	// Settle is how long the review of a push waits to start. A burst of
	// pushes then gets one review, of the head that settles, rather than one
	// of each head started and replaced in turn. Zero starts it at once.
	Settle *time.Duration `yaml:"settle,omitempty"`
}

// DefaultIgnore is always skipped by chunking and the caller search, on top
// of whatever the admin's file and the in-repo file add. Vendored and
// generated trees otherwise dominate both, and lockfiles have nothing a
// review can act on. Build output directories like dist/ and build/ are
// left in: real source lives under those names often enough.
var DefaultIgnore = []string{
	"**/vendor/**",
	"**/node_modules/**",
	"**/*.lock",
	"**/package-lock.json",
	"**/pnpm-lock.yaml",
	"**/bun.lockb",
	"**/.terraform.lock.hcl",
	"**/go.sum",
	"**/go.work.sum",
	"**/zz_generated*.go",
	"**/*.pb.go",
	"**/*.pb.gw.go",
	"**/*.generated.*",
	"**/*.min.js",
	"**/*.min.css",
	"**/*.map",
	"**/generated/**",
	"**/__generated__/**",
	"**/*.log",
}

// GitHubApp is a GitHub App credential owned by a connection. The client
// id is not secret, but admins often keep it next to the key, so it can
// be given inline or by reference.
type GitHubApp struct {
	ClientID      ValueOrRef `yaml:"clientId"`
	PrivateKey    SecretRef  `yaml:"privateKey"`
	WebhookSecret SecretRef  `yaml:"webhookSecret"`

	clientID      string
	privateKey    Secret
	webhookSecret Secret
}

// ClientIDValue returns the client id, inline or resolved.
func (a GitHubApp) ClientIDValue() string { return a.clientID }

// PrivateKeyValue returns the resolved private key PEM.
func (a GitHubApp) PrivateKeyValue() Secret { return a.privateKey }

// Connection is one GitHub App or Forgejo bot that serves the accounts it
// lists. It is an entry of the configuration's apps or forgejo maps, which
// are keyed by name. The name is the hook path, /hooks/{name}.
type Connection struct {
	// Name is the entry's key under apps or forgejo.
	Name string `yaml:"-"`
	// Forge is the map the entry came from. The file does not name it.
	Forge Forge `yaml:"-"`
	// Accounts are the users and organizations the connection serves: a
	// webhook for any other account is ignored, and a repository belongs to
	// the connection serving its owner. A public GitHub App installed on
	// several organizations lists each one kritika reviews for. Nothing is
	// served that is not listed.
	Accounts []string `yaml:"accounts"`

	// App is the credential of a ForgeGitHub connection, Forgejo of a
	// ForgeForgejo one, GitLab of a ForgeGitLab one, Gitea of a
	// ForgeGitea one.
	App     GitHubApp          `yaml:",inline"`
	Forgejo ForgejoIntegration `yaml:"-"`
	GitLab  GitLabBot          `yaml:"-"`
	Gitea   GiteaBot           `yaml:"-"`
}

// RepoTraits is what kritika knows of a repository beyond its name. It has
// what the forge says of it: that an archived repository is read-only and a
// fork a copy of another one. It also has who can read it and its dashboard
// enablement. Newly discovered repositories start turned off. nil uses the
// configuration's default.
type RepoTraits struct {
	Archived, Fork bool
	// Visibility is public, private or internal as GitHub reports it, ""
	// until it has: a webhook or listing without one leaves the known value.
	Visibility string
	TurnedOn   *bool
}

// Agent bounds a review's agent. A field left unset takes its default from
// DefaultAgent. One that is set must be positive.
type Agent struct {
	Steps *int `yaml:"steps,omitempty"`
	// Output bounds one tool result, in bytes.
	Output *int `yaml:"output,omitempty"`
	// Tokens bounds the prompt plus output tokens one review, or each part
	// of a split one, can spend across all its steps.
	Tokens *int64 `yaml:"tokens,omitempty"`
	// Prompt bounds, in tokens, the opening prompt of a review and a
	// follow-up: how much of the diff and context they start from before
	// tools read the rest. The confidence score, with no tools, gets up to
	// twice it.
	Prompt *int `yaml:"prompt,omitempty"`
	// Parts is the most parts that a review whose diff is over tuning's
	// Review.PartBytes is split into. An agent with these bounds of its own
	// reads each part. A value of 1 never splits.
	Parts   *int           `yaml:"parts,omitempty"`
	Timeout *time.Duration `yaml:"timeout,omitempty"`
	// CommandTimeout bounds one command the run tool executes.
	CommandTimeout *time.Duration `yaml:"commandTimeout,omitempty"`
	// Fetches bounds the repositories fetch_repo fetches for a review, a
	// split one's parts between them.
	Fetches *int `yaml:"fetches,omitempty"`
}

// AgentSettings are the resolved agent bounds.
type AgentSettings struct {
	MaxSteps           int
	MaxToolOutputBytes int
	MaxTokens          int64
	MaxPromptTokens    int
	MaxParts           int
	Timeout            time.Duration
	CommandTimeout     time.Duration
	MaxFetches         int
}

// MarshalJSON is the API's form of the bounds: the durations in whole
// seconds, as the dashboard shows them.
func (a AgentSettings) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		MaxSteps              int   `json:"maxSteps"`
		MaxToolOutputBytes    int   `json:"maxToolOutputBytes"`
		MaxTokens             int64 `json:"maxTokens"`
		MaxPromptTokens       int   `json:"maxPromptTokens"`
		MaxParts              int   `json:"maxParts"`
		TimeoutSeconds        int64 `json:"timeoutSeconds"`
		CommandTimeoutSeconds int64 `json:"commandTimeoutSeconds"`
		MaxFetches            int   `json:"maxFetches"`
	}{
		MaxSteps: a.MaxSteps, MaxToolOutputBytes: a.MaxToolOutputBytes, MaxTokens: a.MaxTokens,
		MaxPromptTokens: a.MaxPromptTokens, MaxParts: a.MaxParts, TimeoutSeconds: int64(a.Timeout.Seconds()),
		CommandTimeoutSeconds: int64(a.CommandTimeout.Seconds()), MaxFetches: a.MaxFetches,
	})
}

// DefaultAgent applies to every agent bound a repository leaves unset. Its
// steps, tool output and tokens are the agent loop's own defaults.
func DefaultAgent() AgentSettings {
	limits := agent.DefaultLimits()
	t := tuning.Get()
	return AgentSettings{
		MaxSteps:           limits.MaxSteps,
		MaxToolOutputBytes: limits.MaxToolOutputBytes,
		MaxTokens:          limits.MaxTokens,
		MaxPromptTokens:    t.Review.DefaultBudgetTokens,
		MaxParts:           t.ConfigFile.DefaultParts,
		Timeout:            t.ConfigFile.DefaultAgentTimeout,
		CommandTimeout:     t.ConfigFile.DefaultCommandTimeout,
		MaxFetches:         t.ConfigFile.DefaultFetches,
	}
}

// IncrementalSettings are the resolved incremental configuration values.
type IncrementalSettings struct {
	MaxDeltaFiles int
}

// ReviewTemplates name repository files, read from the merge base, that
// replace the built-in comment templates.
type ReviewTemplates struct {
	Summary string `json:"summary"`
	Inline  string `json:"inline"`
}

// Review is the admin's resolved presentation and strictness for a
// repository. Paths name files in the repository's merge-base tree.
type Review struct {
	RequireSuggestedFix bool            `json:"requireSuggestedFix"`
	Templates           ReviewTemplates `json:"templates"`
	// InlineComments is false to post the summary alone.
	InlineComments bool `json:"inlineComments"`
	// Dashboard is false to keep the dashboard's URL out of the comments,
	// which anyone can read on a public repository: the summary then has
	// no re-run badge, and each severity is its label in text rather than
	// an image the dashboard serves.
	Dashboard bool `json:"dashboard"`
	// Approve is true to approve a pull request whose review leaves no
	// finding open above ApproveFindings. Where a confidence score is asked
	// for, the score must reach the threshold and the risk stay within
	// ApproveRisk as well. True also dismisses that approval when a later
	// review's do not allow it. Off unless set.
	Approve bool `json:"approve"`
	// ApproveWhen are review.approve's conditions, one of which a pull
	// request must hold for to be approved, none for every one. An
	// approval of one they stop holding for is dismissed.
	// ApproveWhenInRepo are a repository file's own, one of which must
	// hold as well, so the file never approves what the admin's keep out.
	ApproveWhen       []When `json:"approveWhen,omitempty"`
	ApproveWhenInRepo []When `json:"approveWhenInRepo,omitempty"`
	// ApproveFindings is the most severe finding that a review can leave
	// open and still be approved: p2 unless set, or none. P2s take nothing
	// off a confidence score, so none holds with or without one.
	ApproveFindings review.Severity `json:"approveFindings"`
	// ApproveRisk is the highest risk that a change can be rated and still
	// be approved, low unless set. Only a confidence score rates a risk.
	ApproveRisk review.Risk `json:"approveRisk"`
	// ApproveApplied is true to approve a pull request that kritika
	// committed suggested fixes to, where a confidence score passes as
	// well. Off unless set: with auto-merge, such a pull request merges with
	// no human reviewing the fixes.
	ApproveApplied bool `json:"approveApplied"`
	// Apply is true to commit the review's exact suggestions to the pull
	// request's branch, on GitHub and for a branch of the repository's own.
	// Off unless set: the suggestions stay comments.
	Apply bool `json:"apply"`
	// Diagram is true to have the summary draw the flow the change adds
	// or alters as a Mermaid diagram. Off unless set: it costs output
	// tokens on every review.
	Diagram bool `json:"diagram"`
	// Cost is true to have the summary's footer state what the pull
	// request's reviews have cost together. Off unless set: the comment
	// is public, and the figure is the instance's spend.
	Cost    bool          `json:"cost"`
	Context []ContextFile `json:"context"`
	// Rules are the checks the configuration writes. The API serves them
	// from the rules routes, with what each enforced, not with the
	// configuration.
	Rules []Rule `json:"-"`
}

// ContextFile is a repository file that explains the code, named to the
// reviewer with what it is, which the agent reads with its tools. With
// Paths it applies only when a changed path matches one of them.
type ContextFile struct {
	Path        string   `yaml:"path" json:"path"`
	Description string   `yaml:"description" json:"description"`
	Paths       []string `yaml:"paths,omitempty" json:"paths,omitempty"`
}

// CommentsSpec sets how a review comments: whether findings go inline, and
// the repository files that replace the built-in summary and finding
// templates, where an empty path restores the built-in one. It also sets
// whether the comments carry the dashboard's URL, which only the admin
// decides.
type CommentsSpec struct {
	Inline    *bool   `yaml:"inline,omitempty"`
	Summary   *string `yaml:"summary,omitempty"`
	Finding   *string `yaml:"finding,omitempty"`
	Dashboard *bool   `yaml:"dashboard,omitempty"`
}

// Referenced lists the repository paths the block names whose contents a
// review reads: the rules' files first, then the summary and inline
// templates, deduplicated. Context files are not among them: the agent is
// pointed at those and reads them with its tools.
func (r Review) Referenced() []string {
	paths := make([]string, 0, len(r.Rules)+2)
	for _, rule := range r.Rules {
		paths = append(paths, rule.File)
	}
	paths = append(paths, r.Templates.Summary, r.Templates.Inline)
	var out []string
	for _, p := range paths {
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// Account is a forge account, github/<name>, and the unit of isolation. It
// exists because a connection serves it. Its entry under the
// configuration's accounts holds what is its alone, its limits, providers
// and Linear key. An account without one inherits the defaults.
type Account struct {
	Forge Forge  `yaml:"-"`
	Name  string `yaml:"-"`
	// Limits and Providers are its accounts entry's: its caps, and its own
	// model providers, its keys for the models it pays for. A model
	// reference in its repositories' .kritika.yaml names one of them or one
	// of the instance's, and a name cannot be both.
	Limits    LimitsSpec          `yaml:"limits"`
	Providers map[string]Provider `yaml:"-"`
	// Linear is the key that the reviews of its repositories read Linear
	// issues with, nil when it has none. A repository reads only the teams
	// that its .kritika.yaml lists.
	Linear *Linear `yaml:"-"`

	// entry names its accounts entry in errors, "" for one it does not
	// have.
	entry string
}

// Linear is an account's Linear API key. A personal API key limited to the
// Read permission and to the teams that the account's repositories may read
// is enough: the key is what keeps the others out.
type Linear struct {
	APIKey SecretRef `yaml:"apiKey"`

	apiKey Secret
}

// APIKeyValue is the resolved key.
func (l *Linear) APIKeyValue() Secret { return l.apiKey }

// Egress is what runner pods can reach through the worker's gateway beyond
// the forges the connections talk to, which are always allowed. Allow and
// Deny entries are an exact host, a suffix with a leading "*.", "*" for
// every host, or an IP address or CIDR. A denied destination is refused
// however Allow matches it. A destination that is not on the public
// internet is reached only when an Allow address covers it. The gateway
// tunnels TLS to port 443 only.
//
// A credential is what the gateway signs a plain http:// request that a
// runner makes to that host in with, for the runs of the accounts that it
// lists. So the runner can use an API at a token's rate limit, or read a
// private registry, without holding the token.
type Egress struct {
	Allow       []string                    `yaml:"allow,omitempty"`
	Deny        []string                    `yaml:"deny,omitempty"`
	Credentials map[string]EgressCredential `yaml:"credentials,omitempty"`

	allow, deny egresspolicy.List
	// tokens are read by resolve. validateEgress makes credentials of them,
	// and files of the Docker config files that the others are read from.
	tokens      map[string]Secret
	credentials map[string]egresspolicy.Credential
	files       map[string]*dockerConfig
}

// File is the running configuration from the file and the operational
// configuration in the environment.
type File struct {
	Auth        Auth
	Connections []Connection
	Providers   map[string]Provider
	Defaults    Defaults
	Egress      Egress
	// Embedding is the instance's embedder, nil when indexing is off.
	Embedding *Embedding
	// Run holds the resolved runtime configuration.
	Run Run
	// Accounts are every account a running connection serves, in the order
	// the connections list them.
	Accounts []Account

	hash string
	// unserved are the account entries no connection serves.
	unserved []Account
	// secretEnv are the variables f's secrets came from, sorted.
	secretEnv []string
}

// SecretEnv is the environment variables f's secrets came from, sorted,
// which main removes from its environment once f is loaded.
func (f *File) SecretEnv() []string { return f.secretEnv }

// Hash is the hex SHA-256 of the file's bytes as parsed. The leader records
// it in the store after applying the configuration, and followers compare
// it with their own copy to report drift.
func (f *File) Hash() string { return f.hash }

// Settings are the effective configuration values of an account's
// repositories: kritika's defaults under the file's root, with the account's
// limits. A repository's .kritika.yaml is merged over them separately.
type Settings struct {
	Enabled bool
	Models  Models
	// Filters are the admin's conditions on which pull requests are
	// reviewed, compiled.
	Filters Filters
	Limits  Limits
	// Ignore is DefaultIgnore plus the repository's own globs. The in-repo
	// file's globs are unioned in by the caller that has the checkout.
	Ignore []string
	// MaxAutoReviews pauses a pull request's automatic reviews once that
	// many complete. Zero never pauses.
	MaxAutoReviews int
	// PushSettle is how long the review of a push waits to start. Zero
	// starts it at once.
	PushSettle  time.Duration
	Agent       AgentSettings
	Incremental IncrementalSettings
	Review      Review
	Confidence  Confidence
	Skills      Skills
	// Reviewers are the review's specialists, its agents with categories,
	// by name. The agents that replace the default pass are Models.Routes.
	Reviewers map[string]Reviewer
	// Providers name the model providers that the repository's account can use,
	// the instance's and its own, sorted: the ones that a .kritika.yaml can
	// choose a model of.
	Providers []string
}
