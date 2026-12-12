package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/home-operations/kritika/internal/agent"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/contextpack"
	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/runspec"
	"github.com/home-operations/kritika/internal/tuning"
)

// submitReview is the tool whose input is the review contract.
const submitReview = "submit_review"

const submitDescription = "Submit the review and end it. The input is the whole review: a summary and the findings. " +
	"Call it exactly once, when you are done."

// SubmitTool is the submit_review tool as the agent is offered it: its
// input is the review contract, strict when a suggested fix is required,
// with a summary diagram when diagram is set. The bench sends it too, so
// it measures what a review sends.
func SubmitTool(strict, diagram bool) model.ToolDef { return submitTool(strict, diagram, nil) }

// submitTool is SubmitTool for a reviewer that can report only
// categories, every category when none.
func submitTool(strict, diagram bool, categories []review.Category) model.ToolDef {
	return model.ToolDef{Name: submitReview, Description: submitDescription, InputSchema: review.SchemaFor(strict, diagram, categories)}
}

// packView is the context pack as the review prompt reads it.
type packView struct {
	Diff      string
	Changed   []string
	Context   []contextpack.Chunk
	DeltaDiff string
	Scope     review.Scope
	// Part is the part of a split review the prompt is for, nil when it is
	// not split.
	Part *review.PartInput
}

// Notes the runner adds to the pack about the repository's files, which
// the review's summary states.
const (
	noteRulesLeft         = "%d review rule(s) left out, past the %s of rule text or %s of rule files a review is given: %s"
	noteDiffOmitted       = "%d diff file(s) left out of the prompt to fit its budget, for the agent to read with read_diff: %s"
	noteReferencesOmitted = "%d reference file(s) left out of the prompt to fit its budget"
	noteContextOmitted    = "%d context chunk(s) left out of the prompt to fit its budget"
	noteDiffNotKept       = "%d diff file(s) too large to keep, so findings in them have no line to attach to: %s"
	noteSplit             = "Reviewed in %d parts, each by an agent of its own"
	noteSkillsUnloaded    = "%d skill(s) offered by name rather than loaded, past the %s loaded skills are given"
)

// promptInputs is what the repository's files and the configuration give the
// review prompt for this change: the rules and reference files that apply
// to its paths, the skills it is offered by name and the ones it is given
// whole. notes say what was left out.
type promptInputs struct {
	rules          []review.Rule
	skills, loaded []repoconfig.Skill
	references     []review.Reference
	notes          []string
	// role is the reviewer other than the default one the prompt is for,
	// nil for the default reviewer.
	role *review.Reviewer
}

// ruleIDs is the ids of the rules the prompt was given.
func (in promptInputs) ruleIDs() []string {
	ids := make([]string, len(in.rules))
	for i, r := range in.rules {
		ids[i] = r.ID
	}
	return ids
}

// newPromptInputs selects, for a change of the changed paths, the spec's
// rules, its skills, and its context files. The worker already judged the
// when conditions of those rules.
func newPromptInputs(p runspec.Spec, files repoconfig.Files, found []repoconfig.Skill, changed []string) promptInputs {
	var in promptInputs
	limits := tuning.Get().RepoConfig
	if sk := p.Prompt.Skills; sk != nil {
		offered := repoconfig.OfferedSkills(found, sk.Scope, sk.Off, changed)
		in.skills, in.loaded = offered.Listed, offered.Loaded
		if offered.Left > 0 {
			in.notes = append(in.notes, fmt.Sprintf(noteSkillsLeft, offered.Left, sizeNote(limits.MaxSkillListingBytes)))
		}
		if offered.Unloaded > 0 {
			in.notes = append(in.notes, fmt.Sprintf(noteSkillsUnloaded, offered.Unloaded, sizeNote(limits.MaxSkillLoadedBytes)))
		}
	}
	var left []string
	if in.rules, left = repoconfig.ActiveRules(p.Prompt.Rules, files, changed); len(left) > 0 {
		in.notes = append(in.notes, fmt.Sprintf(noteRulesLeft, len(left),
			sizeNote(limits.MaxRulesBytes), sizeNote(limits.MaxRuleFileBytes), strings.Join(left, ", ")))
	}
	for _, c := range repoconfig.ActiveContext(p.Prompt.Context, changed) {
		in.references = append(in.references, review.Reference{Path: c.Path, Description: c.Description})
	}
	return in
}

// agentPrompt is what the agent is sent: the system prompt, the first user
// message, and the tool it answers with. validate makes sure that the input
// of that tool is valid. fallback, when set, holds an input to be an answer
// that validate refused only for a slip.
//
// omitted names the diff files that the budget left out of the message, and
// contextOmitted counts the chunks that it left out. context is the chunks
// that the message holds. carried, when set, is the conversation the agent
// carries on. user is then its next turn, which holds no context.
type agentPrompt struct {
	system, user string
	submit       model.ToolDef
	validate     func(json.RawMessage) error
	fallback     func(json.RawMessage) bool
	// quotes holds the run's submissions to the quotes their findings
	// cite rules with. nil holds them to nothing.
	quotes            *review.QuoteGate
	omitted           []string
	contextOmitted    int
	context           []contextpack.Chunk
	referencesOmitted int
	references        []review.Reference
	carried           *agent.Conversation
}

// namePaths names the first Runner.NoteOmittedPaths of paths and counts the
// rest.
func namePaths(paths []string) string {
	if n, most := len(paths), tuning.Get().Runner.NoteOmittedPaths; n > most {
		paths = append(slices.Clone(paths[:most]), fmt.Sprintf("and %d more", n-most))
	}
	return strings.Join(paths, ", ")
}

// notes are what the summary states about the prompt's cuts.
func (a agentPrompt) notes() []string {
	var notes []string
	if n := len(a.omitted); n > 0 {
		notes = append(notes, fmt.Sprintf(noteDiffOmitted, n, namePaths(a.omitted)))
	}
	if a.contextOmitted > 0 {
		notes = append(notes, fmt.Sprintf(noteContextOmitted, a.contextOmitted))
	}
	if a.referencesOmitted > 0 {
		notes = append(notes, fmt.Sprintf(noteReferencesOmitted, a.referencesOmitted))
	}
	return notes
}

// newAgentPrompt composes the prompt from the inputs, with the role of the
// reviewer they are for. It also uses the pack, whose context includes the
// similar code the gateway found. commands are what the run tool offers,
// fetch says fetch_repo is offered, and search says search_code is offered.
func newAgentPrompt(p runspec.Spec, in promptInputs, pack packView, commands []string, fetch, search bool) agentPrompt {
	bumps := review.Bumps(pack.Diff)
	// The role is part of the system prompt before the user message is
	// budgeted from what it leaves.
	system := review.WithReviewer(review.SystemPrompt(
		in.rules, repoconfig.PromptSkills(in.skills, in.loaded), commands, fetch, search, p.Prompt.Diagram, len(bumps) > 0,
	), in.role)
	var incremental *review.IncrementalInput
	var earlier *review.EarlierInput
	switch {
	case pack.Scope == review.ScopeIncremental:
		incremental = &review.IncrementalInput{PriorHeadSHA: p.PriorHead, DeltaDiff: pack.DeltaDiff, Prior: p.Prompt.Prior,
			PriorDiagram: p.Prompt.PriorDiagram, Checked: p.Prompt.PriorChecked}
	case p.PriorHead != "" && p.PriorHead != p.Head && !p.Prompt.PullRequest.Manual():
		// A re-run at the reviewed head, or one asked for by hand, looks
		// afresh.
		earlier = &review.EarlierInput{HeadSHA: p.PriorHead, Findings: p.Prompt.Prior, Checked: p.Prompt.PriorChecked}
	}
	var answered []review.Finding
	if incremental == nil && earlier == nil {
		// A review that looks afresh still weighs what maintainers answered.
		answered = review.WithAnswers(p.Prompt.Prior)
	}
	pr := p.Prompt.PullRequest
	user, omitted, contextOmitted, referencesOmitted := review.Build(review.Input{
		Repository: p.Prompt.Repository, Number: pr.Number, Title: pr.Title, Author: pr.Author, Body: pr.Body,
		Issues: p.Prompt.Issues, BaseRef: pr.BaseRef, DefaultBranch: p.Prompt.DefaultBranch, BaseOf: p.Prompt.BaseOf,
		Below: p.Prompt.Below, Checks: p.Prompt.Checks,
		Changed: pack.Changed, Diff: pack.Diff, Bumps: bumps, Context: pack.Context,
		Focus:       p.Prompt.Focus,
		Incremental: incremental, Earlier: earlier, Answered: answered, Dismissed: p.Prompt.Dismissed, References: in.references,
		Part:         pack.Part,
		BudgetTokens: review.UserBudget(system, p.Agent.MaxPromptTokens),
	})
	// Build writes the context in order until the budget is spent, so the
	// chunks it left out are the last.
	var categories []review.Category
	if in.role != nil {
		categories = in.role.Categories
	}
	// The fallback judges a refused submission again. It must not spend
	// the gate's refusals doing so.
	quotes, check := review.NewQuoteGate(in.rules), review.CheckCategories(review.Check, categories)
	return agentPrompt{
		system: system, user: user, submit: submitTool(p.Prompt.RequireSuggestedFix, p.Prompt.Diagram, categories), quotes: quotes,
		validate: quotes.Check(check), fallback: review.Lenient(quotes.Peek(check)),
		omitted: omitted, contextOmitted: contextOmitted,
		context: pack.Context[:len(pack.Context)-contextOmitted], references: in.references, referencesOmitted: referencesOmitted,
	}
}

// agentSkip returns why the worker will skip this review whatever the
// agent finds, or "". For a filtered review, it also returns the name of the
// exclusion that decided. This is settled before the agent runs, so a
// skipped review spends nothing. A condition that fails to evaluate skips,
// and the error is returned for the log. The conditions see the pull request
// as the spec carries it, its body cut to MaxBodyBytes.
func agentSkip(p runspec.Spec, changed []string, patchID, diff string) (reason, detail string, err error) {
	switch {
	case p.Prompt.UnchangedPatchID != "" && patchID == p.Prompt.UnchangedPatchID:
		return runspec.SkipUnchangedPatch, "", nil
	case repoconfig.AllIgnored(p.Ignore, changed):
		return string(repoconfig.SkipOnlyPaths), "", nil
	case len(p.Prompt.Filters) == 0:
		return "", "", nil
	}
	vars, err := p.Prompt.PullRequest.Vars()
	if err != nil {
		return "", "", err
	}
	d := &configfile.Diff{Lines: contextpack.ChangedLines(diff, p.Ignore), Changed: changed}
	for i := range p.Prompt.Filters {
		fs := &p.Prompt.Filters[i]
		if err := fs.Compile(); err != nil {
			return "", "", fmt.Errorf("runner: filters: %w", err)
		}
		if skip, by, err := fs.Skips(vars, d); skip {
			if by != nil {
				detail = by.Name
			}
			return string(repoconfig.SkipFiltered), detail, err
		}
	}
	return "", "", nil
}

// agentLimits are the agent loop's bounds, defaults filled in.
func agentLimits(a *runspec.AgentLimits) agent.Limits {
	return agent.Limits{MaxSteps: a.MaxSteps, MaxToolOutputBytes: a.MaxToolOutputBytes, MaxTokens: a.MaxTokens}.WithDefaults()
}

// offeredTools are every tool the agent is offered: the read-only ones over
// head, then extra. With fetch_repo, or a run tool that keeps cut outputs,
// among extra, read_file reads what they write too.
func offeredTools(p runspec.Spec, head *object.Tree, ignore []string, extra []agent.Tool) []agent.Tool {
	limit := agentLimits(p.Agent).MaxToolOutputBytes
	tree := agent.NewTree(head, ignore)
	issues := make(map[string]string, len(p.Prompt.Issues))
	for _, is := range p.Prompt.Issues {
		issues[is.ID] = is.Body
	}
	read := agent.ReadFileTool(tree, limit)
	var written string
	for _, t := range extra {
		switch t := t.(type) {
		case *fetchRepoTool:
			written = t.dir
		case *agent.RunTool:
			if k := t.Kept(); k != nil {
				written = k.Dir
			}
		}
	}
	if written != "" {
		read = fetchedReadFile{Tool: read, dir: written, maxBytes: limit}
	}
	return append([]agent.Tool{
		read,
		agent.GrepTool(tree, limit),
		agent.ListFilesTool(tree, limit),
		agent.ReadDescriptionTool(p.Prompt.PullRequest.Body, issues, limit),
	}, extra...)
}

// agentLoop runs the tool loop with tools until the agent answers with
// prompt's submit tool. A positive timeout bounds it. Running out of time
// ends it as canceled with the timeout in Err.
func agentLoop(
	ctx context.Context, stepper model.Stepper, p runspec.Spec, tools []agent.Tool, prompt agentPrompt, timeout time.Duration,
	logger *slog.Logger,
) (agent.Result, []runspec.TimelineStep) {
	actx, cancel := ctx, context.CancelFunc(func() {})
	if timeout > 0 {
		actx, cancel = context.WithTimeout(ctx, timeout)
	}
	defer cancel()
	timeline := []runspec.TimelineStep{}
	limits := agentLimits(p.Agent)
	// A review of one step reads nothing: its findings come from the prompt
	// alone, and are not held to a file it cannot read. Its submission is still
	// cleared of any unread that the model wrote.
	var ledger *readLedger
	var evidence func(json.RawMessage) error
	switch {
	case p.Kind != runspec.KindReview:
	case limits.MaxSteps > 1:
		ledger = newReadLedger(prompt.carried)
		tools, evidence, stepper = ledger.wrap(tools), ledger.check, ledger.settling(stepper)
	default:
		ledger = exemptLedger()
	}
	res := agent.Run{
		Stepper: stepper, Model: p.Model.Model, System: prompt.system, User: prompt.user, Carried: prompt.carried,
		Tools:    tools,
		Submit:   prompt.submit,
		Validate: prompt.validate,
		Fallback: prompt.fallback,
		Evidence: evidence,
		Limits:   limits,
		OnStep: func(e agent.StepEvent) {
			tools, outputBytes := make([]string, len(e.Calls)), 0
			for i, c := range e.Calls {
				tools[i], outputBytes = c.Name, outputBytes+c.OutputBytes
			}
			timeline = append(timeline, runspec.TimelineStep{
				Index: e.Index, Tools: tools, DurationMS: e.Duration.Milliseconds(), OutputBytes: outputBytes,
				InputTokens: e.Usage.Prompt(), OutputTokens: e.Usage.Output,
			})
			attrs := []any{"step", e.Index, "calls", e.Calls, "duration", e.Duration.Round(time.Millisecond),
				"output_bytes", outputBytes, "input_tokens", e.Usage.Prompt(), "output_tokens", e.Usage.Output}
			if e.Items != nil {
				attrs = append(attrs, "items", e.Items)
			}
			logger.Info("agent step", attrs...)
		},
	}.Do(actx)
	if res.Stop == agent.StopCanceled && ctx.Err() == nil && errors.Is(actx.Err(), context.DeadlineExceeded) {
		res.Err = fmt.Sprintf("agent timeout (%s) reached", timeout)
	}
	if res.Refused != "" {
		logger.Warn("agent ended without a valid submission; taking its last refused one", "refusal", res.Refused)
	}
	if res.Stop == agent.StopSubmitted {
		dropped, why, err := prompt.quotes.Drop(res.Submitted)
		switch {
		case err != nil:
			logger.Warn("misquoted findings not dropped", "error", err)
		case len(why) > 0:
			res.Submitted = dropped
			logger.Info("findings citing a rule they do not quote dropped", "findings", why)
		}
	}
	if ledger != nil && res.Stop == agent.StopSubmitted {
		marked, unread, err := ledger.mark(res.Submitted)
		if err != nil {
			logger.Warn("findings on files never read not marked", "error", err)
		} else {
			res.Submitted = marked
		}
		if len(unread) > 0 {
			logger.Info("findings on files the agent never read withheld", "findings", unread)
		}
	}
	return res, timeline
}

// agentTools is what the agent gets beside the read-only tools over head:
// read_diff over the pull request's diff, and the run tool when commands are
// offered. It also gets fetch_repo and fetch_oci when one of the commands
// reaches the network, and search_code when the repository has an index.
type agentTools struct {
	diff   *readDiffTool
	run    *agent.RunTool
	fetch  *fetchRepoTool
	oci    *fetchOCITool
	search *searchTool
	skills *skillTool
	// notes say what of the run tool was not offered and why. A run with
	// no summary to state them, a follow-up, records them with the
	// command errors, which its reply carries.
	notes []string
}

// extra lists the tools to offer.
func (t agentTools) extra() []agent.Tool {
	var out []agent.Tool
	if t.diff != nil {
		out = append(out, t.diff)
	}
	if t.run != nil {
		out = append(out, t.run)
	}
	if t.fetch != nil {
		out = append(out, t.fetch)
	}
	if t.oci != nil {
		out = append(out, t.oci)
	}
	if t.search != nil {
		out = append(out, t.search)
	}
	if t.skills != nil {
		out = append(out, t.skills)
	}
	return out
}

// commands names the run tool's commands, none without it.
func (t agentTools) commands() []string {
	if t.run == nil {
		return nil
	}
	return t.run.Names()
}

// runAgentic runs the agent over the fetched head with the prompt already
// composed. It writes its agent_runs row, with a review's conversation for
// the next re-review, and marks the run done.
func runAgentic(
	ctx context.Context, report *reporter, p runspec.Spec, secrets runspec.Secrets, head *object.Tree, ignore []string, tools agentTools,
	prompt agentPrompt, scope review.Scope, logger *slog.Logger,
) error {
	stepper, err := gatewayStepper(p, secrets, 0, followUpReviewer(p))
	if err != nil {
		return err
	}
	logger.Info("agent started", "model", p.Model.Model, "scope", scope, "prompt_chars", len(prompt.system)+len(prompt.user),
		"commands", tools.commands(), "search", tools.search != nil)
	res, timeline := agentLoop(ctx, stepper, p, offeredTools(p, head, ignore, tools.extra()), prompt,
		time.Duration(p.Agent.TimeoutSeconds)*time.Second, logger)
	sources := toolSources(tools)
	var continued string
	if prompt.carried != nil {
		continued = p.Prompt.Continue.RunID
	}
	if cerr := ctx.Err(); cerr != nil {
		// The run was canceled, deleted, or ran out of Job time. What the
		// agent spent so far is still spent. So the row is written on a
		// context of its own, short enough for the pod's termination grace.
		res.Stop = agent.StopCanceled
		if res.Err == "" {
			res.Err = context.Cause(ctx).Error()
		}
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tuning.Get().Runner.CancelWriteTimeout)
		defer cancel()
		rec, err := newAgentRecord(res, timeline, sources, secrets)
		rec.useTools(tools)
		rec.continued = continued
		if err == nil {
			err = writeAgentRun(wctx, report, rec, "failed")
		}
		logger.Warn("agent canceled", "steps", res.Steps, "input_tokens", res.Usage.Prompt(), "output_tokens", res.Usage.Output,
			"cost_usd", res.CostUSD, "error", err)
		return errors.Join(fmt.Errorf("runner: agent: %w", cerr), err)
	}
	rec, err := newAgentRecord(res, timeline, sources, secrets)
	if err != nil {
		return err
	}
	rec.useTools(tools)
	rec.continued = continued
	if p.Kind == runspec.KindReview && res.Conversation != nil {
		// The gateway names a run's steps by the run, unless its token
		// names the session of a conversation it can carry on.
		rec.conversation, rec.tokens, rec.granted = keptConversation(res.Conversation, secrets, logger), res.Conversation.Tokens, p.Model.Granted
		rec.session = p.RunID
		if c := p.Prompt.Continue; c != nil {
			rec.session = c.Session
		}
	}
	logger.Info("agent stopped", "stop", res.Stop, "steps", res.Steps, "tool_calls", res.ToolCalls, "commands", rec.commandsRun,
		"sources", len(sources),
		"input_tokens", res.Usage.Prompt(), "output_tokens", res.Usage.Output, "cost_usd", res.CostUSD, "error", rec.err)
	return writeAgentRun(ctx, report, rec, "done")
}

// gatewayStepper is the run's client of the gateway. It names part, the part
// of a split review that its steps are for, or none when part is 0. It names
// reviewer, the reviewer other than the default one that the steps are for,
// or none when reviewer is "" or the default one.
func gatewayStepper(p runspec.Spec, secrets runspec.Secrets, part int, reviewer string) (model.Stepper, error) {
	if reviewer == review.DefaultReviewer {
		reviewer = ""
	}
	timeout := time.Duration(p.Model.RequestTimeoutSeconds) * time.Second
	if timeout <= 0 {
		step := tuning.Get().Model.DefaultStepTimeout
		timeout = model.GatewayRequestTimeout(model.StepBudget(step, step))
	}
	s, err := model.NewOpenAI(model.OpenAIConfig{
		BaseURL: strings.TrimSuffix(p.GatewayURL, "/") + "/v1", APIKey: secrets.GatewayToken, ReportsModel: true, Gateway: true,
		Retries: tuning.Get().Runner.GatewayRetries, RequestTimeout: timeout, Part: part, Reviewer: reviewer,
	})
	if err != nil {
		return nil, fmt.Errorf("runner: %w", err)
	}
	return s, nil
}

// toolSources are what the run tool's commands, fetch_repo and fetch_oci
// read from outside the repository, never nil.
func toolSources(tools agentTools) []string {
	sources := []string{}
	if tools.run != nil {
		sources = tools.run.Sources()
	}
	if tools.fetch != nil {
		sources = append(sources, tools.fetch.Sources()...)
	}
	if tools.oci != nil {
		sources = append(sources, tools.oci.Sources()...)
	}
	return sources
}

// useTools records on rec the repository's skills and the run tool's
// commands the agent was offered, and those it used.
func (rec *agentRecord) useTools(tools agentTools) {
	rec.skillsOffered, rec.skillsOpened = []string{}, []string{}
	if tools.skills != nil {
		rec.skillsOffered, rec.skillsOpened = tools.skills.names(), tools.skills.Opened()
	}
	rec.commandsOffered, rec.commandsRun = []string{}, []string{}
	rec.commandCounts = map[string]int{}
	rec.commandErrors = append([]string{}, tools.notes...)
	if tools.run != nil {
		rec.commandsOffered, rec.commandsRun = tools.commands(), tools.run.Ran()
		rec.commandCounts = tools.run.Executions()
		rec.commandErrors = append(rec.commandErrors, tools.run.Errors()...)
	}
}

// agentRecord is an agent_runs row.
type agentRecord struct {
	stop                         agent.StopReason
	result                       json.RawMessage
	steps                        int
	toolCalls, timeline, sources []byte
	usage                        model.Usage
	costUSD                      float64
	unpricedSteps                int
	// skillsOffered are the skills the agent can load, and skillsOpened
	// the ones it did. commandsOffered and commandsRun are the same for the
	// run tool's commands.
	skillsOffered, skillsOpened  []string
	commandsOffered, commandsRun []string
	commandErrors                []string
	commandCounts                map[string]int
	// model answered the run's last step. It is empty when no step was
	// answered, and the worker then names the model the run was granted.
	model string
	err   string
	// conversation is the agent's exchange, encoded, which the pull request's
	// next re-review can carry on. It is nil when none is kept. tokens is its
	// size in tokens. session is the conversation its steps were sent as, and
	// granted is the model reference the run was granted.
	conversation     []byte
	tokens           int64
	session, granted string
	// continued is the run whose conversation the agent carried on, "" for
	// none.
	continued string
	// parts are how a split review's parts ended, encoded, nil for a
	// review that was not split.
	parts []byte
	// forcedBy is the limit that made the loop tell the agent to submit, ""
	// when it never did. A split review's parts each record their own.
	forcedBy agent.ForcedBy
}

// keptConversation is the conversation of a review's agent, encoded, that
// its run keeps for the next re-review, nil for none: one too long to
// carry on, or one holding the run's secrets, which a conversation kept
// unmasked must not.
func keptConversation(c *agent.Conversation, secrets runspec.Secrets, logger *slog.Logger) []byte {
	if c == nil {
		return nil
	}
	if c.Tokens >= tuning.Get().Agent.ContinueTokens {
		logger.Info("conversation not kept: too long to carry on", "tokens", c.Tokens)
		return nil
	}
	b, err := json.Marshal(c)
	if err != nil {
		logger.Warn("conversation not kept", "error", err)
		return nil
	}
	if secrets.Mask(string(b)) != string(b) {
		logger.Warn("conversation not kept: it holds one of the run's secrets")
		return nil
	}
	return b
}

// newAgentRecord encodes a finished Run and the sources its commands
// fetched. The error text, the sources and the submitted review are
// masked: an error can carry a token, a steered model can write one into
// its review, and the worker shows all three.
func newAgentRecord(res agent.Result, timeline []runspec.TimelineStep, sources []string, secrets runspec.Secrets) (agentRecord, error) {
	rec := agentRecord{
		stop: res.Stop, steps: res.Steps, usage: res.Usage, costUSD: res.CostUSD, unpricedSteps: res.UnpricedSteps, model: res.Model,
		err: secrets.Mask(res.Err), forcedBy: res.ForcedBy,
	}
	masked := make([]string, len(sources))
	for i, s := range sources {
		masked[i] = secrets.Mask(s)
	}
	var err error
	if rec.sources, err = json.Marshal(masked); err != nil {
		return agentRecord{}, fmt.Errorf("runner: encode sources: %w", err)
	}
	if rec.toolCalls, err = json.Marshal(res.ToolCalls); err != nil {
		return agentRecord{}, fmt.Errorf("runner: encode tool calls: %w", err)
	}
	if rec.timeline, err = json.Marshal(timeline); err != nil {
		return agentRecord{}, fmt.Errorf("runner: encode timeline: %w", err)
	}
	if res.Stop == agent.StopSubmitted {
		rec.result = json.RawMessage(secrets.Mask(string(res.Submitted)))
	}
	return rec, nil
}

// writeAgentRun records the agent's row and moves the run to phase.
func writeAgentRun(ctx context.Context, report *reporter, rec agentRecord, phase string) error {
	return report.agent(ctx, runspec.AgentRecord{
		Stop: string(rec.stop), ForcedBy: string(rec.forcedBy), Result: rec.result, Steps: rec.steps,
		ToolCalls: rec.toolCalls, Timeline: rec.timeline, Sources: rec.sources, Usage: rec.usage,
		CostUSD: rec.costUSD, UnpricedSteps: rec.unpricedSteps, SkillsOffered: rec.skillsOffered, SkillsOpened: rec.skillsOpened,
		CommandsOffered: rec.commandsOffered, CommandsRun: rec.commandsRun, CommandErrors: rec.commandErrors,
		CommandCounts: rec.commandCounts, Model: rec.model, Error: rec.err, ContinuedFrom: rec.continued, Parts: rec.parts,
		Conversation: rec.conversation, Tokens: rec.tokens, Session: rec.session, GrantedModel: rec.granted,
	}, phase)
}

// sizeNote is b as a note says it: in MiB or KiB when it is a whole number
// of them.
func sizeNote(b tuning.ByteSize) string {
	if b%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", b>>20)
	}
	if b%1024 == 0 {
		return fmt.Sprintf("%d KiB", b>>10)
	}
	return fmt.Sprintf("%d bytes", b)
}
