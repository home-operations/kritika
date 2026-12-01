// Package runner is what a runner pod does. It fetches the head and
// merge-base (and the last reviewed head when there is one), diffs them, and
// computes the patch id. It decides what the review builds on and whether it
// is skipped. It reports a context pack and runs the review's agent over it. A
// follow-up's run answers a comment with the same agent and tools, and an index
// run chunks a tree.
//
// It works from one versioned job document (Spec). Its credentials arrive
// apart from it (Secrets): a git token for one repository, a token for the
// worker's gateway and a token to report with. It holds no database credential:
// the gateway writes what it reports, to its own run alone.
package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/go-git/go-git/v6/plumbing/object"

	"github.com/home-operations/kritika/internal/agent"
	"github.com/home-operations/kritika/internal/chunk"
	"github.com/home-operations/kritika/internal/contextpack"
	"github.com/home-operations/kritika/internal/gitfetch"
	"github.com/home-operations/kritika/internal/indexer"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/runspec"
	"github.com/home-operations/kritika/internal/textcut"
	"github.com/home-operations/kritika/internal/tuning"
)

// Run executes one run and reports success or failure in the run row,
// stamping a heartbeat while it works.
func Run(ctx context.Context, spec runspec.Spec, secrets runspec.Secrets, logger *slog.Logger) error {
	if err := spec.Validate(); err != nil {
		return err
	}
	// Every copy of the secrets taken from here on shares the redactions
	// the run tool adds as it is built.
	secrets.Redacted = &runspec.Redactions{}
	report := newReporter(spec, secrets)
	// The first thing any kind does is talk to the gateway, which a runner
	// started with the service can reach before its Service does.
	if err := waitForGateway(ctx, logger); err != nil {
		return err
	}
	if err := report.authorize(ctx); err != nil {
		return fmt.Errorf("runner: the gateway does not take this run's reports: %w", err)
	}
	hctx, stop := context.WithCancel(ctx)
	beating := make(chan struct{})
	go func() {
		defer close(beating)
		heartbeat(hctx, tuning.Get().RunSpec.HeartbeatInterval, report.heartbeat, logger)
	}()
	defer func() {
		stop()
		<-beating
	}()
	run := runReview
	switch spec.Kind {
	case runspec.KindIndex:
		run = runIndex
	case runspec.KindFollowUp:
		run = runFollowUp
	}
	err := run(ctx, report, spec, secrets, logger)
	if err != nil {
		// The worker still sees the Job fail. The row only loses why.
		if ferr := fail(ctx, report, secrets, err); ferr != nil {
			logger.Warn("run failure not recorded", "error", ferr)
		}
	}
	return err
}

// priorDelta is the prior head the fetch brought, and the paths of the delta
// since it less the ignored ones. The prior head is nil when none was asked
// for or the fetch failed to get it. That tells the worker the delta is
// unknown, not empty.
func priorDelta(res *gitfetch.Result, p runspec.Spec, logger *slog.Logger) (*string, []string) {
	deltaPaths := []string{}
	switch {
	case res.Prior != nil:
		deltaPaths = notIgnored(res.DeltaChanged, p.Ignore)
		logger.Info("fetched prior head", "prior", p.PriorHead[:7], "delta_paths", len(deltaPaths), "delta_bytes", len(res.DeltaDiff))
		if res.PriorBaseErr != nil {
			logger.Warn("prior merge base not fetched; what the base gained in the change's files stays in the delta",
				"prior_base", p.PriorBase[:7], "error", res.PriorBaseErr)
		}
		return &p.PriorHead, deltaPaths
	case p.PriorHead != "":
		// Best effort: the review goes on in full. A force-push is the
		// expected cause. The error tells it apart from auth or network.
		logger.Warn("prior head not fetched", "prior", p.PriorHead[:7], "error", res.PriorErr)
	}
	return nil, deltaPaths
}

func runReview(ctx context.Context, report *reporter, p runspec.Spec, secrets runspec.Secrets, logger *slog.Logger) error {
	if err := report.phase(ctx, "fetching"); err != nil {
		return err
	}
	res, err := gitfetch.Run(ctx, gitfetch.Fetch{
		CloneURL: p.CloneURL, Token: secrets.GitToken, Head: p.Head, Base: p.Base, Prior: p.PriorHead, PriorChanged: p.PriorChanged,
		PriorBase: p.PriorBase,
	})
	if err != nil {
		return err
	}
	defer func() { _ = res.Close() }()
	logger.Info("fetched", "head", p.Head[:7], "base", p.Base[:7], "changed_paths", len(res.Changed), "diff_bytes", len(res.Diff))

	if err := report.phase(ctx, "parsing"); err != nil {
		return err
	}
	headTree, err := res.Head.Tree()
	if err != nil {
		return fmt.Errorf("runner: head tree: %w", err)
	}
	baseTree, err := res.Base.Tree()
	if err != nil {
		return fmt.Errorf("runner: base tree: %w", err)
	}
	files, notes, err := repoFiles(baseTree, p.RepoFiles)
	if err != nil {
		return err
	}
	// The pack keeps the configured files alone. Discovered rule files reach
	// the prompt, which the run's rule ids record.
	p, promptFiles, ruleNotes, err := withRuleFiles(baseTree, p, files)
	if err != nil {
		return err
	}
	notes = append(notes, ruleNotes...)
	ignore := p.Ignore
	priorHead, deltaPaths := priorDelta(res, p, logger)
	// Everything the worker reads back is decided here, before the pack is
	// written: whether the review is skipped, what it builds on, and what
	// the prompt was given. A skipped review spends nothing on a model.
	scope, scopeReason := review.DecideScope(p.PriorHead != "", p.PriorHead == p.Head, p.Prompt.PullRequest.Manual(), priorHead != nil,
		len(deltaPaths), p.Prompt.MaxDeltaFiles)
	skip, skipDetail, err := agentSkip(p, res.Changed, res.PatchID, res.Diff)
	switch {
	case skip == "" && err != nil:
		return err
	case err != nil:
		logger.Warn("filter failed to evaluate; the review is skipped", "filter", skipDetail, "error", err)
	}
	var shares []partShare
	if skip == "" {
		shares, scope, scopeReason = reviewShares(p, res, scope, scopeReason, deltaPaths)
	}
	reportPartCount(ctx, report, p, shares, logger)
	chunks, err := wholeContext(ctx, headTree, baseTree, res, ignore, skip, shares != nil, logger)
	if err != nil {
		return err
	}
	var found []repoconfig.Skill
	if sk := p.Prompt.Skills; sk != nil {
		var skillNotes []string
		if found, skillNotes, err = discoverSkills(baseTree, sk.Paths); err != nil {
			return err
		}
		notes = append(notes, skillNotes...)
	}
	in := newPromptInputs(p, promptFiles, found, res.Changed)
	notes = append(notes, in.notes...)
	var tools agentTools
	var prompt agentPrompt
	var parts []reviewPart
	locks := newPartLocks()
	ruleIDs := in.ruleIDs()
	if skip == "" {
		tools.diff = newReadDiffTool(res.Diff, agentLimits(p.Agent).MaxToolOutputBytes)
		if skills := slices.Concat(in.skills, in.loaded); len(skills) > 0 {
			tools.skills = &skillTool{
				base: baseTree, skills: skills, maxBytes: agentLimits(p.Agent).MaxToolOutputBytes, opened: skillNames(in.loaded),
			}
		}
		var commandNotes []string
		var cleanup func()
		tools.run, tools.fetch, commandNotes, cleanup = commandTool(ctx, p, agent.NewTree(headTree, ignore), locks.head, secrets,
			agentLimits(p.Agent).MaxToolOutputBytes, logger)
		defer cleanup()
		if tools.fetch != nil {
			tools.oci = newFetchOCITool(p)
		}
		notes = append(notes, commandNotes...)
		if shares == nil {
			prompt, chunks = wholePrompt(ctx, p, secrets, headTree, ignore, res, in, scope, chunks, &tools, logger)
			notes = append(notes, prompt.notes()...)
		} else if parts, chunks, ruleIDs, err = partPrompts(
			ctx, p, secrets, headTree, baseTree, res, promptFiles, found, shares, &tools, locks.head, logger,
		); err != nil {
			return err
		} else {
			notes = append(notes, splitNotes(parts, shares)...)
		}
	}
	if chunks == nil {
		chunks = []contextpack.Chunk{}
	}
	stagesJSON, err := json.Marshal(chunks)
	if err != nil {
		return fmt.Errorf("runner: encode context: %w", err)
	}
	filesJSON, err := json.Marshal(files)
	if err != nil {
		return fmt.Errorf("runner: encode repository files: %w", err)
	}
	if notes == nil {
		notes = []string{}
	}

	if err := report.phase(ctx, "writing"); err != nil {
		return err
	}
	phase := "reviewing"
	if skip != "" {
		phase = "done"
	}
	err = sendContext(ctx, report, runspec.ContextPack{
		Head: p.Head, Base: p.Base, PatchID: res.PatchID, ChangedPaths: res.Changed, RenamedFrom: res.RenamedFrom,
		Stages: stagesJSON, Files: filesJSON, Notes: notes, PriorHead: priorHead,
		DeltaPaths: deltaPaths, Scope: string(scope), ScopeReason: scopeReason, SkipReason: skip, RuleIDs: ruleIDs, SkipDetail: skipDetail,
	}, phase, res.Diff, res.DeltaDiff, logger)
	if err != nil {
		return err
	}
	logger.Info("context pack written", "run", p.RunID, "patch_id", res.PatchID[:12], "scope", scope, "skip", skip)
	if skip != "" {
		logger.Info("agent not run", "reason", skip)
		return nil
	}
	if parts != nil {
		return runParts(ctx, report, p, secrets, headTree, ignore, tools, locks, parts, logger)
	}
	return runAgentic(ctx, report, p, secrets, headTree, ignore, tools, prompt, scope, logger)
}

// reviewShares is how a review that is not skipped runs, as planReviewers
// plans it. It returns its shares, nil to run it whole. It also returns its
// scope, with the reason. The scope is full for the default reviewer alone
// when the last review did not run it.
func reviewShares(
	p runspec.Spec, res *gitfetch.Result, scope review.Scope, reason string, deltaPaths []string,
) ([]partShare, review.Scope, string) {
	plan := planReviewers(p, res, scope, deltaPaths)
	if plan.shares != nil {
		return plan.shares, scope, reason
	}
	if plan.full && scope == review.ScopeIncremental {
		scope, reason = review.ScopeFull, "the last review did not run the default reviewer"
	}
	if split := splitReview(p, res, scope); split != nil {
		return splitShares(split, scope), scope, reason
	}
	return nil, scope, reason
}

// wholeContext is the context stages over the whole diff. It is none for a
// skipped review, which has no prompt, or for a review in parts, whose parts
// build theirs from their own diffs.
func wholeContext(
	ctx context.Context, head, base *object.Tree, res *gitfetch.Result, ignore []string, skip string, inParts bool,
	logger *slog.Logger,
) ([]contextpack.Chunk, error) {
	if skip != "" || inParts {
		return []contextpack.Chunk{}, nil
	}
	chunks, stats, err := stages(ctx, head, base, res, ignore)
	if err != nil {
		return nil, err
	}
	logger.Info("context built", "overlay", stats.Overlay, "definitions", stats.Definitions, "callers", stats.Callers,
		"identifiers", stats.Identifiers, "files_scanned", stats.FilesScanned, "files_parsed", stats.FilesParsed,
		"scan_truncated", stats.ScanTruncated, "workers", chunk.ParseWorkers(), "elapsed", stats.Elapsed.Round(time.Millisecond))
	return chunks, nil
}

// wholePrompt writes the prompt of a review that is not split. It writes from
// the whole diff and its context, with the similar code that tools'
// search_code is offered over. It carries on the last review's conversation
// where it can. It returns the context the prompt was given.
func wholePrompt(
	ctx context.Context, p runspec.Spec, secrets runspec.Secrets, head *object.Tree, ignore []string, res *gitfetch.Result, in promptInputs,
	scope review.Scope, chunks []contextpack.Chunk, tools *agentTools, logger *slog.Logger,
) (agentPrompt, []contextpack.Chunk) {
	promptSpec := *p.Prompt
	promptSpec.Prior = slices.DeleteFunc(slices.Clone(promptSpec.Prior), func(f review.Finding) bool {
		return !f.RaisedBy(review.DefaultReviewer)
	})
	p.Prompt = &promptSpec
	var similar []contextpack.Chunk
	similar, tools.search = similarContext(ctx, p, secrets, head, res, chunks, logger)
	chunks = append(chunks, similar...)
	prompt := newAgentPrompt(p, in, packView{
		Diff: res.Diff, Changed: res.Changed, Context: chunks, DeltaDiff: res.DeltaDiff, Scope: scope,
	}, tools.commands(), tools.fetch != nil, tools.search != nil)
	if p.Prompt.Continue != nil && scope == review.ScopeIncremental {
		prompt = carryOn(ctx, p, secrets, prompt, offeredTools(p, head, ignore, tools.extra()), res.Diff, res.DeltaDiff, logger)
	}
	return prompt, prompt.context
}

// similarContext is context stage 4, best effort: the code elsewhere in
// the repository that resembles the diff's hunks, and the search_code tool
// over the same index. Each chunk is shown as head has it (atHead), and
// none that others, the other stages' chunks, already show. An instance
// without an embedder, a repository without a completed index, or a refused
// or failed request leaves both out and the run goes on.
func similarContext(
	ctx context.Context, p runspec.Spec, secrets runspec.Secrets, head *object.Tree, res *gitfetch.Result, others []contextpack.Chunk,
	logger *slog.Logger,
) ([]contextpack.Chunk, *searchTool) {
	if !excludeFromSimilar(ctx, p, secrets, res, logger) {
		return nil, nil
	}
	out, ok := similarCodeFor(ctx, p, secrets, res.Diff, indexer.Indexable(head, res.Changed), logger)
	if !ok {
		return nil, nil
	}
	return similarShown(ctx, head, p.Ignore, out.Chunks, others, logger), newSearchTool(p, secrets, head, nil)
}

// excludeFromSimilar readies the run's similar-code searches. It asks the
// gateway, with no queries, whether the repository has an index, which embeds
// nothing. When it has one, it reports the paths the searches leave out:
// every changed path, and the old name of each rename, whose copy in the
// index otherwise matches its renamed self best of all. It reports false when
// there is no index or either request failed within
// Runner.SimilarReportWindow, and the run must then not search.
func excludeFromSimilar(ctx context.Context, p runspec.Spec, secrets runspec.Secrets, res *gitfetch.Result, logger *slog.Logger) bool {
	ctx, cancel := context.WithTimeout(ctx, tuning.Get().Runner.SimilarReportWindow)
	defer cancel()
	out, err := similarCode(ctx, p.GatewayURL, secrets.GatewayToken, contextpack.SimilarRequest{Kind: contextpack.SimilarKindDiff})
	if err != nil {
		logger.Warn("similar-code retrieval skipped: whether there is an index is unknown", "error", err)
		return false
	}
	if !out.Indexed {
		logger.Info("similar-code retrieval skipped: the repository has no index")
		return false
	}
	paths := slices.Compact(slices.Sorted(slices.Values(slices.Concat(res.Changed, res.RenamedFrom))))
	if err := newReporter(p, secrets).similarExclude(ctx, paths); err != nil {
		logger.Warn("similar-code retrieval skipped: its exclusions were not reported", "error", err)
		return false
	}
	return true
}

// similarCodeFor is the code elsewhere in the repository that resembles
// diff's hunks, best effort: false when the request failed. It is asked once
// excludeFromSimilar has found an index, so a diff with nothing to search for
// asks nothing. indexable is HunkQueries', such as indexer.Indexable, which
// reads the sizes of the blobs that take a turn. Each query carries its
// file's language, which the gateway splits its names by.
func similarCodeFor(
	ctx context.Context, p runspec.Spec, secrets runspec.Secrets, diff string, indexable func(string) bool, logger *slog.Logger,
) (contextpack.SimilarResponse, bool) {
	queries, paths := indexer.HunkQueries(diff, p.Ignore, indexable)
	if len(queries) == 0 {
		return contextpack.SimilarResponse{Indexed: true}, true
	}
	languages := make([]string, len(paths))
	for i, path := range paths {
		languages[i], _ = chunk.Language(path)
	}
	started := time.Now()
	out, err := similarCode(ctx, p.GatewayURL, secrets.GatewayToken, contextpack.SimilarRequest{
		Queries: queries, Kind: contextpack.SimilarKindDiff, Limit: tuning.Get().ContextPack.SimilarLimit, Languages: languages,
	})
	logger.Info("similar-code request ended", "queries", len(queries), "indexed", out.Indexed, "ok", err == nil,
		"elapsed", time.Since(started))
	if err != nil {
		logger.Warn("similar-code retrieval skipped", "error", err)
		return contextpack.SimilarResponse{}, false
	}
	return out, out.Indexed
}

// newSearchTool is search_code over the repository's index. It leaves out
// the paths that excludeFromSimilar reported, which the prompt shows, and
// those that the run's ignore globs match. It
// reads head holding headLock, nil for a review that is not split.
func newSearchTool(p runspec.Spec, secrets runspec.Secrets, head *object.Tree, headLock chan struct{}) *searchTool {
	return &searchTool{
		gatewayURL: p.GatewayURL, token: secrets.GatewayToken, head: head, headLock: headLock, ignore: p.Ignore,
		maxBytes: agentLimits(p.Agent).MaxToolOutputBytes,
	}
}

// notIgnored returns the paths no ignore glob matches, never nil.
func notIgnored(paths, ignore []string) []string {
	out := []string{}
	for _, p := range paths {
		if !chunk.Matches(ignore, p) {
			out = append(out, p)
		}
	}
	return out
}

// stages runs context stages 1 to 3 over the fetched trees. The chunk list
// is never nil so the column holds a JSON array even for an empty pack.
func stages(
	ctx context.Context, headTree, baseTree *object.Tree, res *gitfetch.Result, ignore []string,
) ([]contextpack.Chunk, contextpack.Stats, error) {
	chunks, stats, err := contextpack.Build(ctx, contextpack.Input{
		Head: headTree, Base: baseTree, Diff: res.Diff, Changed: res.Changed, Ignore: ignore,
	}, contextpack.DefaultOptions())
	if err != nil {
		return nil, stats, fmt.Errorf("runner: context stages: %w", err)
	}
	if chunks == nil {
		chunks = []contextpack.Chunk{}
	}
	return chunks, stats, nil
}

// heartbeat calls beat now and then every interval until ctx ends. A failed
// beat is logged and retried on the next tick: one lost write must not end
// a run that the worker otherwise sees recover.
func heartbeat(ctx context.Context, interval time.Duration, beat func(context.Context) error, logger *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := beat(ctx); err != nil && ctx.Err() == nil {
			logger.Warn("heartbeat failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// fail records cause as the run's error, with its secrets masked: a git or
// provider error can carry a credential.
func fail(ctx context.Context, report *reporter, secrets runspec.Secrets, cause error) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), tuning.Get().Runner.FailureTimeout)
	defer cancel()
	if err := report.failure(fctx, secrets.Mask(cause.Error())); err != nil {
		return fmt.Errorf("runner: record failure: %w", err)
	}
	return nil
}

// legacyReportBody is the fixed limit on a report of a gateway from before
// tuning.
const legacyReportBody = 64 << 20

// sendContext reports the context pack base, with diff and delta in it as
// fitPackDiffs fits them, and phase, the run's next. The replicas of a
// rollout can take reports of different sizes, so a replica that refuses the
// report as too large, naming a smaller limit than Gateway.MaxReportBody,
// gets it again, fitted to that limit. A replica that names none predates
// the header, and so has legacyReportBody.
func sendContext(
	ctx context.Context, report *reporter, base runspec.ContextPack, phase, diff, delta string, logger *slog.Logger,
) error {
	limit := int64(tuning.Get().Gateway.MaxReportBody)
	for {
		pack, encoded, cut, err := fitPackDiffs(base, phase, diff, delta, limit)
		if err != nil {
			return fmt.Errorf("runner: encode context: %w", err)
		}
		if len(cut) > 0 {
			logger.Warn("diff too large to keep whole", "diff_bytes", len(diff), "kept_bytes", len(pack.Diff), "files_cut", len(cut))
		}
		err = report.context(ctx, encoded)
		tooLarge, ok := errors.AsType[*tooLargeError](err)
		if !ok {
			return err
		}
		next := cmp.Or(tooLarge.limit, legacyReportBody)
		if next >= int64(len(encoded)) || next >= limit {
			return err
		}
		logger.Warn("context report refused as too large: fitting it to the replica's limit", "bytes", len(encoded), "limit", next)
		limit = next
	}
}

// fitPackDiffs is pack with diff and delta, the pull request's diff and its
// delta diff, in it, its context report with phase as JSON encodes it, and
// the paths of diff's files that it leaves out, which its notes name. The
// service reads the pack whole on every publish and follow-up, so each diff
// keeps at most Runner.MaxPackDiffBytes, whole files in order. JSON's
// escaping can make a diff six times as long, so more whole files are left
// out until the report fits limit too.
func fitPackDiffs(pack runspec.ContextPack, phase, diff, delta string, limit int64) (runspec.ContextPack, []byte, []string, error) {
	notes := slices.Clip(pack.Notes)
	room := int(tuning.Get().Runner.MaxPackDiffBytes)
	for {
		var cut []string
		pack.Diff, cut = review.FitDiff(diff, room)
		pack.DeltaDiff, _ = review.FitDiff(delta, room)
		pack.Notes = notes
		if len(cut) > 0 {
			pack.Notes = append(notes, fmt.Sprintf(noteDiffNotKept, len(cut), namePaths(cut)))
		}
		encoded, err := json.Marshal(runspec.ContextReport{Pack: pack, Phase: phase})
		if err != nil {
			return pack, nil, cut, err
		}
		over := int64(len(encoded)) - limit
		kept := max(len(pack.Diff), len(pack.DeltaDiff))
		if over <= 0 || kept == 0 {
			return pack, encoded, cut, nil
		}
		room = textcut.EscapedRoom(kept, int(over))
	}
}
