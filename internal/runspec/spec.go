// Package runspec is what a worker and a runner agree on across images:
// the job document a worker hands a runner, the credentials delivered
// beside it, and the names a runner gives the gateway and its own
// variables.
package runspec

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/gitfetch"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/textcut"
	"github.com/home-operations/kritika/internal/tuning"
)

// Version is the only job document version a runner of this build
// understands. A worker and runner on different images must agree on it,
// so a runner refuses any other version instead of guessing at its
// meaning.
const Version = 46

// IndexFormat is the format of an embedding index: how the runner chunks a
// tree (internal/indexer) and the text that the worker embeds for each
// chunk. Raise it with any change to either that alters what is stored for
// an unchanged tree. A generation of another format is then rebuilt, a few
// at a time, once the leader runs the new build. Raise Version with it when
// the runner's chunks change, so a runner of the other build refuses the job
// rather than stage chunks of a format that the worker does not record.
const IndexFormat = 3

// Kind is what a run does.
type Kind string

// Kinds of run.
const (
	// KindReview fetches head and merge-base, diffs them and writes a
	// context pack.
	KindReview Kind = "review"
	// KindIndex chunks a tree into the index staging table.
	KindIndex Kind = "index"
	// KindFollowUp fetches head and merge-base, as a review does, and
	// answers a comment in a pull request thread.
	KindFollowUp Kind = "followup"
)

// Valid reports whether k is a kind of run the runner implements.
func (k Kind) Valid() bool { return k == KindReview || k == KindIndex || k == KindFollowUp }

// agentic reports whether a run of kind k runs an agent: a review's or a
// follow-up's.
func (k Kind) agentic() bool { return k == KindReview || k == KindFollowUp }

// ModelEndpoint is where an agent's model calls go: the worker's gateway,
// which holds the provider key, picks the provider model and its fallbacks,
// and counts what the run spends. The run's token for it reaches the pod as
// a job-scoped secret.
type ModelEndpoint struct {
	// Model is the name the gateway knows the run's model by.
	Model string `json:"model"`
	// Granted is the provider/model reference the gateway answers a
	// review's run with, which its runner records with the conversation it
	// keeps. The runner calls the model only by Model.
	Granted string `json:"granted,omitempty"`
	// RequestTimeoutSeconds bounds the runner's request to the gateway for
	// one step: the gateway's budget for a step on the run's model, or on
	// the model of any of its reviewers, whichever is the longest, and the
	// time the gateway then takes to record the answer
	// (model.GatewayRequestTimeout). Zero takes the budget of two default
	// timeouts.
	RequestTimeoutSeconds int `json:"requestTimeoutSeconds,omitempty"`
}

// AgentLimits bound a review's or a follow-up's agent. A zero limit takes the agent loop's
// default. A zero timeout leaves the tool loop to the Job deadline.
type AgentLimits struct {
	MaxSteps           int   `json:"maxSteps"`
	MaxToolOutputBytes int   `json:"maxToolOutputBytes"`
	MaxTokens          int64 `json:"maxTokens"`
	// MaxPromptTokens bounds the agent's opening prompt, the diff and
	// context it starts from. Zero takes tuning's Review.DefaultBudgetTokens.
	MaxPromptTokens int `json:"maxPromptTokens,omitempty"`
	// Parts is the most parts the runner can split a review into, which
	// the run's grant and deadline cover. Under two, it never splits.
	// Slots is the capacity the worker holds as the run starts, by slot
	// pool: how many parts run at once in each. A pool is a model's slots.
	// Pools names each reviewer's pool, the default pass's under
	// review.DefaultReviewer; reviewers on one model share a pool. A split
	// review observes later grants through runner_runs.part_slots.
	// TimeoutSeconds bounds each part.
	Parts          int               `json:"parts,omitempty"`
	Slots          map[string]int    `json:"slots,omitempty"`
	Pools          map[string]string `json:"pools,omitempty"`
	TimeoutSeconds int               `json:"timeoutSeconds,omitempty"`
	// CommandTimeoutSeconds bounds one command the run tool executes.
	// Zero takes tuning's ConfigFile.DefaultCommandTimeout.
	CommandTimeoutSeconds int `json:"commandTimeoutSeconds,omitempty"`
	// Fetches bounds fetch_repo's fetches for the run, a split review's
	// parts between them. Zero takes tuning's ConfigFile.DefaultFetches.
	Fetches int `json:"fetches,omitempty"`
	// Hosts name what the gateway lets the commands and fetch_repo reach,
	// as configfile.EgressHosts lists them, for the tools' descriptions.
	// Empty leaves them unnamed.
	Hosts []string `json:"hosts,omitempty"`
	// Registries are the registries that the gateway signs the run's reads
	// in to, as configfile.Registries lists them. fetch_oci reads one over
	// plain http://, so the gateway can sign the read in.
	Registries []string `json:"registries,omitempty"`
	// CacheLocked says the gateway keeps downloads, as configfile.GatewayCaches
	// reports. So a repository's tool is installed through the cache. The run
	// makes sure that the tool's download matches a checksum fetched apart from
	// it, and the install names that checksum in DigestHeader.
	CacheLocked bool `json:"cacheLocked,omitempty"`
	// Env names the variables of the runner's own environment that the
	// run tool's commands get, the admin's.
	Env []CommandEnvVar `json:"env,omitempty"`
}

// CommandEnvVar is a variable of the runner's environment its commands
// get. Secret marks one whose value is a Secret's, which is masked as the
// run's tokens are.
type CommandEnvVar struct {
	Name   string `json:"name"`
	Secret bool   `json:"secret,omitempty"`
}

// CommandEnvPrefix prefixes, on the runner container, the names of the
// admin's variables for the commands, so they configure the commands and
// never the runner itself: a GODEBUG, TMPDIR or PGHOST of theirs will
// otherwise change how the runner fetches, logs or connects.
const CommandEnvPrefix = "KRITIKA_COMMAND_ENV_"

// Prompt is what a review run needs beyond the checkout to write its
// review prompt and to tell whether the worker will skip the review: the
// pull request, the review configuration with the merge-base .kritika.yaml
// applied, and the last completed review's findings. A follow-up's prompt
// is written from the same pull request, rules, context files and
// findings.
type Prompt struct {
	Repository  string                 `json:"repository"`
	PullRequest repoconfig.PullRequest `json:"pullRequest"`
	// DefaultBranch is the repository's default branch, and BaseOf the open
	// pull request whose head the pull request's base branch is, 0 for none.
	DefaultBranch string `json:"defaultBranch,omitempty"`
	BaseOf        int    `json:"baseOf,omitempty"`
	// Below are the pull requests under the pull request in its stack on
	// the forge, lowest first, as the worker read them.
	Below []review.StackEntry `json:"below,omitempty"`
	// Issues are the issues the pull request says it closes or works on,
	// as the worker read them from the forge and from Linear.
	Issues []review.Issue `json:"issues,omitempty"`
	// Checks is a snapshot for the reviewed head, taken by the worker.
	Checks []review.CheckRun `json:"checks,omitempty"`
	// Context names the files that explain the code, which the agent is
	// pointed at to read for itself.
	Context []configfile.ContextFile `json:"context,omitempty"`
	// Rules are the configuration's rules, each applied when the change
	// matches its paths. A file rule's file is among the spec's RepoFiles.
	Rules               []configfile.Rule `json:"rules,omitempty"`
	RequireSuggestedFix bool              `json:"requireSuggestedFix,omitempty"`
	// Diagram asks the review for a Mermaid diagram of the change's flow
	// in its summary.
	Diagram bool `json:"diagram,omitempty"`
	// MaxDeltaFiles is the incremental re-review threshold.
	MaxDeltaFiles int              `json:"maxDeltaFiles"`
	Prior         []review.Finding `json:"prior,omitempty"`
	// PriorDiagram is the last completed review's summary diagram, which a
	// re-review is asked to keep or update. It is "" when Diagram is off.
	PriorDiagram string `json:"priorDiagram,omitempty"`
	// PriorChecked are the last completed review's notes on what it made sure
	// was sound, which a re-review is shown with Prior.
	PriorChecked []string `json:"priorChecked,omitempty"`
	// Dismissed are the findings maintainers dismissed on the pull
	// request, which the review is told not to raise again.
	Dismissed []review.DismissedFinding `json:"dismissed,omitempty"`
	// UnchangedPatchID, when the head's patch id equals it, means the
	// worker will skip the review, so the agent is not run.
	UnchangedPatchID string `json:"unchangedPatchId,omitempty"`
	// Skills are the directories of the merge base that the repository's skills
	// are looked for in, with the scope of those that have one. nil offers
	// none.
	Skills *Skills `json:"skills,omitempty"`
	// RuleFiles are the directories of the merge base whose markdown files
	// are discovered as rules, after Rules. nil discovers none.
	RuleFiles *RuleFiles `json:"ruleFiles,omitempty"`
	// Filters are the include and exclude lists with a condition only the
	// diff can judge, each of which the pull request must pass: the
	// admin's, which the worker leaves out for a review someone asked
	// for, and the repository's own.
	Filters []configfile.Filters `json:"filters,omitempty"`
	// Continue, when set, lets an incremental review carry on the last
	// review's conversation, which the gateway serves the run. It does so if
	// the system prompt and tools of the review match those of the
	// conversation. nil starts afresh.
	Continue *Continuation `json:"continue,omitempty"`
	// Focus is what the review someone asked for is to look hardest at,
	// in their words. It is "" for nothing in particular.
	Focus string `json:"focus,omitempty"`
	// Reviewers are the reviewers to run. The default one, when it is among
	// them, is there by its name alone. The rules, skills, and the rest of
	// the prompt are its own. Each other one is one whose when conditions the
	// worker found to hold, and the runner runs it when the change touches its
	// paths. Nil runs the default reviewer alone, as a review always does. A
	// follow-up carries the reviewer of the finding it answers about, when that
	// is not the default one.
	Reviewers []Reviewer `json:"reviewers,omitempty"`
}

// SkipUnchangedPatch is the skip reason the runner decides beyond
// repoconfig's: a bot's pull request whose patch id equals its last
// prepared review's.
const SkipUnchangedPatch = "unchanged_patch"

// Reviewer is one reviewer a review runs, as its job document carries it
// (see configfile.Reviewer). It holds its instructions, or the merge-base
// file among the spec's RepoFiles that they are read from. It holds the
// categories that it can report, and the changed paths that it reviews, every
// one when none. It holds its rules, whose when conditions the worker judged,
// and its skills, as Prompt's. It also holds its agent's bounds where they
// are lower than the run's. Full says the last review did not run it, so it
// reviews the whole change rather than what changed since.
type Reviewer struct {
	Name         string            `json:"name"`
	Instructions string            `json:"instructions,omitempty"`
	File         string            `json:"file,omitempty"`
	Categories   []review.Category `json:"categories,omitempty"`
	Paths        []string          `json:"paths,omitempty"`
	Rules        []configfile.Rule `json:"rules,omitempty"`
	Skills       *Skills           `json:"skills,omitempty"`
	Limits       *ReviewerLimits   `json:"limits,omitempty"`
	Full         bool              `json:"full,omitempty"`
}

// ReviewerLimits are a reviewer's agent's bounds where they are lower than
// the run's AgentLimits. A zero bound is the run's.
type ReviewerLimits struct {
	MaxSteps       int   `json:"maxSteps,omitempty"`
	MaxTokens      int64 `json:"maxTokens,omitempty"`
	TimeoutSeconds int   `json:"timeoutSeconds,omitempty"`
}

// Continuation is the last review's conversation that a review can carry on.
type Continuation struct {
	// RunID is the run that kept it, and Session the conversation its
	// steps were sent as, which the gateway sends this run's as too.
	RunID   string `json:"runId"`
	Session string `json:"session"`
}

// Skills is where a review's skills are looked for and which of them it is
// offered: Scope's paths are judged against the changed paths here, and
// Off names the skills whose conditions the worker found not to hold.
type Skills struct {
	Paths []string                         `json:"paths"`
	Scope map[string]configfile.SkillScope `json:"scope,omitempty"`
	Off   []string                         `json:"off,omitempty"`
}

// RuleFiles is where a review's rule files are discovered. IDs and Files
// are the ids and files of every rule the configuration has, its when
// conditions holding or not: a discovered file that one of them names, or
// whose id one of them has, is left to that rule.
type RuleFiles struct {
	Paths []string `json:"paths"`
	IDs   []string `json:"ids,omitempty"`
	Files []string `json:"files,omitempty"`
}

// Spec is the job document a worker hands a runner: everything the run
// needs except its secrets.
type Spec struct {
	Version int    `json:"version"`
	Kind    Kind   `json:"kind"`
	RunID   string `json:"runId"`
	// CheckpointScope binds part reuse to the configuration and granted model policy.
	CheckpointScope string `json:"checkpointScope,omitempty"`
	// CloneURL is fetched with Secrets.GitToken.
	CloneURL string `json:"cloneUrl"`
	// GatewayURL is the gateway's address, http://host:port. A run reports to
	// it, and calls its model through it.
	GatewayURL string `json:"gatewayUrl"`
	// Forge is the repository's forge, github, forgejo, gitlab or gitea.
	// Empty is github. Secrets.GitToken is a GitHub token only on GitHub,
	// where gh and the repository tools' lookups in the GitHub API are given
	// it.
	Forge string `json:"forge,omitempty"`
	// Head is the commit under review or to index. Base is the merge-base
	// for a review and the previously indexed commit for an incremental
	// index. PriorHead is the head of the last completed review,
	// PriorChanged the paths the change touched there, and PriorBase the
	// merge base it was reviewed against. So under a merge or a rebase, the
	// delta since is kept to the change's own paths, less what the base
	// gained in them.
	Head         string   `json:"head"`
	Base         string   `json:"base,omitempty"`
	PriorHead    string   `json:"priorHead,omitempty"`
	PriorChanged []string `json:"priorChanged,omitempty"`
	PriorBase    string   `json:"priorBase,omitempty"`
	// Ignore globs, the admin's and .kritika.yaml's, are skipped by the
	// context stages, and a review whose every changed path matches one is
	// skipped.
	Ignore []string `json:"ignore,omitempty"`
	// RepoFiles are repository paths read from the merge base: the files the
	// review configuration names, and .kritika.yaml itself when there is one.
	RepoFiles []string `json:"repoFiles,omitempty"`
	// Tools are the repository's tools that the merge-base .kritika.yaml
	// declares, each at its version. None offers the image's commands
	// alone.
	Tools  repoconfig.Tools `json:"tools,omitempty"`
	Agent  *AgentLimits     `json:"agent,omitempty"`
	Model  *ModelEndpoint   `json:"model,omitempty"`
	Prompt *Prompt          `json:"prompt,omitempty"`
	// Thread is the comments a follow-up answers, oldest first, the last
	// of them the one to answer.
	Thread []review.Message `json:"thread,omitempty"`
	// Reply says the last of them replied in the thread of one of
	// kritika's findings without addressing it: the agent answers only if
	// the reviewer is needed, and can concede the finding.
	Reply bool `json:"reply,omitempty"`
}

// Validate makes sure that a spec is one a runner of this build can carry out.
func (s Spec) Validate() error {
	if s.Version != Version {
		return fmt.Errorf("runspec: spec version %d is not supported (want %d)", s.Version, Version)
	}
	if !s.Kind.Valid() {
		return fmt.Errorf("runspec: spec kind %q is not review, index or followup", s.Kind)
	}
	if s.RunID == "" || s.CloneURL == "" || s.GatewayURL == "" {
		return errors.New("runspec: spec needs runId, cloneUrl and gatewayUrl")
	}
	if !gitfetch.IsSHA(s.Head) {
		return fmt.Errorf("runspec: spec head %q is not a commit SHA", s.Head)
	}
	if s.Kind.agentic() && s.Base == "" {
		return fmt.Errorf("runspec: a %s spec needs a base", s.Kind)
	}
	for _, c := range []struct{ name, sha string }{{"base", s.Base}, {"priorHead", s.PriorHead}, {"priorBase", s.PriorBase}} {
		if c.sha != "" && !gitfetch.IsSHA(c.sha) {
			return fmt.Errorf("runspec: spec %s %q is not a commit SHA", c.name, c.sha)
		}
	}
	if s.Kind == KindFollowUp && len(s.Thread) == 0 {
		return errors.New("runspec: a followup spec needs the thread it answers")
	}
	if s.Prompt != nil {
		for i, r := range s.Prompt.Reviewers {
			if r.Name == "" || slices.ContainsFunc(s.Prompt.Reviewers[:i], func(o Reviewer) bool { return o.Name == r.Name }) {
				return fmt.Errorf("runspec: spec reviewer %q is unnamed or listed twice", r.Name)
			}
		}
	}
	if s.Kind.agentic() {
		if s.Agent == nil {
			return fmt.Errorf("runspec: a %s spec needs agent limits", s.Kind)
		}
		if s.Model == nil || s.Model.Model == "" {
			return fmt.Errorf("runspec: a %s spec needs a model", s.Kind)
		}
		if s.Prompt == nil {
			return fmt.Errorf("runspec: a %s spec needs a prompt", s.Kind)
		}
		if c := s.Prompt.Continue; c != nil && (c.RunID == "" || c.Session == "") {
			return fmt.Errorf("runspec: a %s spec's continuation needs a run and a session", s.Kind)
		}
	}
	return nil
}

// Trim cuts what a pull request can grow without bound to what a spec
// carries, as tuning's RunSpec bounds it: the body, at a rune boundary, the
// linked issues' bodies, and the prior findings. The findings are cut first
// to RunSpec.MaxPriorFindings, then, while the encoded prompt is still over
// RunSpec.MaxPromptBytes, its share of the spec, by half at a time. Trim
// keeps the first in the order the worker read them. A prompt that is over
// with no findings left, as JSON's escaping can make a body six times as
// long, has its longest linked issue's body shortened, at a rune boundary,
// and then the pull request's, until it fits or they are empty. The
// prompt's budget is a target: Encode refuses only a spec over
// RunSpec.MaxBytes, which is what a runner reads.
func (p *Prompt) Trim() {
	t := tuning.Get().RunSpec
	p.PullRequest.Body = textcut.Prefix(p.PullRequest.Body, int(t.MaxBodyBytes))
	for i := range p.Issues {
		p.Issues[i].Body = textcut.Prefix(p.Issues[i].Body, int(t.MaxIssueBytes))
	}
	p.Prior = p.Prior[:min(len(p.Prior), t.MaxPriorFindings)]
	p.Dismissed = p.Dismissed[:min(len(p.Dismissed), t.MaxPriorFindings)]
	for {
		b, err := json.Marshal(p)
		over := len(b) - int(t.MaxPromptBytes)
		if err != nil || over <= 0 {
			return
		}
		if len(p.Prior) > 0 || len(p.Dismissed) > 0 {
			p.Prior = p.Prior[:len(p.Prior)/2]
			p.Dismissed = p.Dismissed[:len(p.Dismissed)/2]
			continue
		}
		text := &p.PullRequest.Body
		var longest *string
		for i := range p.Issues {
			if body := &p.Issues[i].Body; *body != "" && (longest == nil || len(*body) > len(*longest)) {
				longest = body
			}
		}
		if longest != nil {
			text = longest
		}
		if *text == "" {
			return
		}
		*text = textcut.Prefix(*text, textcut.EscapedRoom(len(*text), over))
	}
}

// Encode is the job document a runner reads, refused when it is over
// tuning's RunSpec.MaxBytes, too large to deliver beside the credentials in
// the run's Secret.
func Encode(s Spec) ([]byte, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("runspec: encode spec: %w", err)
	}
	if most := int(tuning.Get().RunSpec.MaxBytes); len(b) > most {
		return nil, fmt.Errorf("runspec: encoded spec is %d bytes, over the %d byte limit", len(b), most)
	}
	return b, nil
}

// Read reads and strictly decodes the job document at path.
func Read(path string) (Spec, error) {
	f, err := os.Open(path)
	if err != nil {
		return Spec{}, fmt.Errorf("runspec: read spec: %w", err)
	}
	defer func() { _ = f.Close() }()
	most := int64(tuning.Get().RunSpec.MaxBytes)
	data, err := io.ReadAll(io.LimitReader(f, most+1))
	if err != nil {
		return Spec{}, fmt.Errorf("runspec: read spec: %w", err)
	}
	if int64(len(data)) > most {
		return Spec{}, fmt.Errorf("runspec: spec at %s is over the %d byte limit", path, most)
	}
	return Decode(data)
}

// Decode parses a job document strictly: a field a runner of this build
// does not know is an error, not something to ignore.
func Decode(data []byte) (Spec, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var s Spec
	if err := dec.Decode(&s); err != nil {
		return Spec{}, fmt.Errorf("runspec: decode spec: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Spec{}, errors.New("runspec: decode spec: trailing data after the document")
	}
	if err := s.Validate(); err != nil {
		return Spec{}, err
	}
	return s, nil
}

// Secrets are a run's credentials, delivered apart from the spec: its git
// token, its gateway token, which admits it to the egress proxy and, for a
// review or follow-up, to its model, and its report token, which lets it write
// what it found. A command the run starts is handed the gateway token as its
// proxy credential and never the report token, so a command cannot forge what
// the run reports.
type Secrets struct {
	GitToken     string
	GatewayToken string
	ReportToken  string
	// Redacted are further values masked as the tokens are, the admin's
	// secret variables for the commands among them: shared by every copy
	// of the secrets, since the run tool adds them as it is built.
	Redacted *Redactions
}

// Redactions are values to mask, added to as a run goes on and read by
// every mask that holds them.
type Redactions struct {
	mu     sync.Mutex
	values []string
}

// Add adds v, once. An empty value is nothing to mask.
func (r *Redactions) Add(v string) {
	if v == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Contains(r.values, v) {
		r.values = append(r.values, v)
	}
}

// Values are the values added so far.
func (r *Redactions) Values() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.values)
}

// Mask replaces every occurrence of each non-empty secret in text with
// "***", the gateway token also as the Basic credential curl prints for
// its proxy. Longer secrets go first so one containing another is masked
// whole.
func (s Secrets) Mask(text string) string {
	values := []string{s.GitToken, s.GatewayToken, s.ReportToken}
	if s.Redacted != nil {
		values = append(values, s.Redacted.Values()...)
	}
	if s.GatewayToken != "" {
		values = append(values, base64.StdEncoding.EncodeToString([]byte(":"+s.GatewayToken)))
	}
	slices.SortFunc(values, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	for _, v := range values {
		if v != "" {
			text = strings.ReplaceAll(text, v, "***")
		}
	}
	return text
}

// DigestHeader names, on a plain HTTP request that a runner makes of the
// gateway, the digest that its body must have, as "sha256:<hex>" or
// "sha512:<hex>". That digest is the checksum that the runner fetched apart
// from a download, and the runner makes sure that the download matches it.
// The gateway's cache keeps such a download by that digest, from any host the
// rules allow, and only a body that has it. The gateway marks the request
// egress.ForDigest and sends the header no further.
//
// A command can name a digest too, and gets a cached body only if it has it.
// A request that the cache passes over, a body without the digest among them,
// gets the origin's answer as is. The caller still makes sure that the answer
// has the digest, as the runner does.
const DigestHeader = "Kritika-Digest"

// AquaRegistryPath is where a runner reads, with its run token, the aqua
// registry the gateway keeps.
const AquaRegistryPath = "/v1/aqua/registry.yaml"

// SimilarPath is where a runner searches its repository's index, with its
// run token. A gateway that serves it leaves out of every search the paths
// that the run reported (ReportSimilarExcludePath). An older replica, met
// mid-rollout, serves only /v1/similar, which takes the paths in the request
// instead and would answer this run's searches with its changed files'
// own copies: it answers this path 404, and the run goes without similar
// code rather than with those.
const SimilarPath = "/v2/similar"
