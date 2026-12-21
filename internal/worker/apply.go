package worker

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/store"
)

// fixesHeadline begins the subject of kritika's commits of suggested fixes,
// by which a review knows a head that is one, whatever the database
// recorded. fixesSubject is the whole subject, which names the head that the
// commit was made onto.
const fixesHeadline = "fix: apply suggested fixes from kritika's review"

// fixesSubject is the subject of kritika's commit of fixes onto head.
func fixesSubject(head string) string { return fixesHeadline + " of " + review.ShortSHA(head) }

// approveAfterFixes approves the head or withdraws kritika's approval (see
// approve), once applied says whether the review's fixes moved the head on,
// and note what became of them. A merged or closed pull request's head merges
// no more, so it is neither approved nor its approval withdrawn. Nor is a head
// that the fixes moved on from.
func (p *publishPhase) approveAfterFixes(ctx context.Context, applied bool, note string, counts review.Counts) *review.Approval {
	switch {
	case !p.settings.Review.Approve:
		return nil
	case applied:
		return &review.Approval{Reason: note}
	case p.pr.closed != "":
		return nil
	}
	if err := p.w.reloadApplied(ctx, p.account.ID(), p.pr); err != nil {
		p.logger.Warn("approval left as it stands: the applied fixes could not be read", "error", err)
		return nil
	}
	scope := judgeApproval(ctx, p.w.Store, p.account.ID(), p.pr.id, p.trigger, p.settings.Review, p.logger)
	return p.approve(ctx, counts, p.headCurrent(ctx), scope)
}

// applyFixes commits the review's exact suggestions to the pull request's
// branch, where review.apply asks for it, as one commit on the head that it
// reviewed. It applies them on GitHub alone. It applies none on a fork's
// branch or on one that another open pull request shares, none to a file
// that configures kritika, and none on a head that is kritika's own commit
// of fixes, so that it never fixes its own fixes. It reads the pull request as it stands, under
// the publication lock, and applies none where it closed or its head moved.
// applied says that the head moved on to the fixes, or may have. note says
// what it did or why it applied nothing.
func (p *publishPhase) applyFixes(ctx context.Context, findings []review.Finding) (applied bool, note string) {
	p.settleFixes(ctx)
	if !p.settings.Review.Apply || p.pr.closed != "" {
		return false, ""
	}
	own := p.ownPaths
	if own == nil {
		own = ownPaths(p.settings)
	}
	byPath := applicableFixes(findings, func(path string) bool { return underOwn(own, path) })
	switch {
	case len(byPath) == 0:
		return false, ""
	case p.pr.fork:
		return false, "suggested fixes are not applied to a pull request from a fork"
	case p.pr.headRef == "":
		return false, "suggested fixes were not applied: the pull request's branch is not known"
	case p.account.Forge != configfile.ForgeGitHub:
		return false, "suggested fixes are not applied on this forge"
	}
	var state store.ApplyState
	if err := p.w.Store.WithAccount(ctx, p.account.ID(), func(tx pgx.Tx) error {
		var err error
		state, err = store.ReadApplyState(ctx, tx, p.pr.id)
		return err
	}); err != nil {
		p.logger.Warn("suggested fixes not applied: the pull request could not be read", "error", err)
		return false, "suggested fixes were not applied: the pull request could not be read"
	}
	p.pr.applied = state.Applied
	// A head that moved gets a review of its own, which applies its fixes.
	if !state.Open || state.Head != p.pr.headSHA {
		return false, ""
	}
	// A delivery that recorded this head before is made again. Its commit
	// can have landed and moved the pull request on, which the stored head
	// does not show yet: one at the branch's tip is recorded first.
	recorded := slices.Contains(p.pr.applied.Onto, p.pr.headSHA)
	if recorded {
		if sha := p.landedFixes(ctx); sha != "" {
			p.recordCommit(ctx, sha)
			return true, "kritika applied suggested fixes in " + review.ShortSHA(sha)
		}
	}
	// The forge's word on the pull request is newer than the stored one: it
	// can have closed with no event read yet.
	owner, repo := p.pr.ownerRepo()
	live, err := p.client.PullRequest(ctx, owner, repo, p.pr.number)
	switch {
	case err != nil:
		p.problem(store.ProblemFixes, "suggested fixes not applied: the pull request could not be read from the forge", err)
		return false, "suggested fixes were not applied: the pull request could not be read"
	case live.State != "open" || live.Fork || live.HeadSHA != p.pr.headSHA || live.HeadRef != p.pr.headRef:
		return false, ""
	}
	// Another open pull request from the branch would move with the commit,
	// and none of its records would know of it.
	from, err := p.client.OpenPullRequestsFrom(ctx, owner, repo, p.pr.headRef)
	switch {
	case err != nil:
		p.problem(store.ProblemFixes, "suggested fixes not applied: the branch's pull requests could not be read", err)
		return false, "suggested fixes were not applied: the branch's pull requests could not be read"
	case slices.ContainsFunc(from, func(n int) bool { return n != p.pr.number }):
		return false, "suggested fixes are not applied: another open pull request has the same branch"
	}
	subject, err := p.rawHeadSubject(ctx)
	switch {
	case err != nil:
		p.problem(store.ProblemFixes, "suggested fixes not applied: the head could not be read", err)
		return false, "suggested fixes were not applied: the head could not be read"
	case strings.HasPrefix(subject, fixesHeadline):
		return false, "no suggested fixes were applied: the head is kritika's own commit of suggested fixes"
	}
	files, fixed := p.fixedFiles(ctx, byPath)
	if len(files) == 0 {
		return false, ""
	}
	// Otherwise it commits again, onto the head that the branch must still
	// point at.
	sha, applied, note := p.commitFixes(ctx, fixed, files, !recorded)
	if applied && sha != "" {
		p.logger.Info("suggested fixes applied", "commit", sha, "fixes", len(fixed))
		note = appliedNote(len(fixed), sha)
	}
	return applied, note
}

// heldForFixes is state and desc, but pending where they pass and held says
// that kritika committed fixes onto the head, or tried to (headHeld): such a
// head that passed could merge without the fixes that land on it. Every
// status of kritika's that can pass goes through it.
func heldForFixes(held bool, state forge.StatusState, desc string) (forge.StatusState, string) {
	if state == forge.StatusSuccess && held {
		return forge.StatusPending, "suggested fixes go on top of this commit (re-run the review if none appear), " + desc
	}
	return state, desc
}

// settleFixes releases, on a review someone asked for, the status hold that
// an attempt to commit fixes onto the head keeps (heldForFixes), where the
// branch still points at the head and no commit of the attempt was
// confirmed. The head stays recorded: whether a commit landed is unknown, so
// the pull request is still not approved unless review.approve.applied
// allows it. kritika's commit at the branch's tip is recorded instead. A
// head whose commit kritika confirmed keeps its hold, even on a branch reset
// to it. It settles nothing on a review that runs by itself, nor where the
// branch cannot be read.
func (p *publishPhase) settleFixes(ctx context.Context) {
	if p.trigger != jobs.TriggerManual || p.pr.headRef == "" {
		return
	}
	if err := p.w.reloadApplied(ctx, p.account.ID(), p.pr); err != nil || !slices.Contains(p.pr.applied.Onto, p.pr.headSHA) ||
		slices.Contains(p.pr.applied.Landed, p.pr.headSHA) {
		return
	}
	owner, repo := p.pr.ownerRepo()
	tip, _, err := p.client.BranchTip(ctx, owner, repo, p.pr.headRef)
	switch {
	case err != nil:
		p.logger.Warn("fixes on the head not settled: the branch could not be read", "error", err)
	case tip == p.pr.headSHA:
		if p.releaseHead(ctx) {
			p.logger.Info("status hold on the head released: no commit of fixes is confirmed")
		}
	default:
		if sha := p.landedFixes(ctx); sha != "" {
			p.recordCommit(ctx, sha)
		}
	}
}

// appliedNote says that n fixes were applied in commit sha.
func appliedNote(n int, sha string) string {
	return fmt.Sprintf("kritika applied %d suggested fix(es) in %s", n, review.ShortSHA(sha))
}

// rawHeadSubject is the subject of the head commit as the forge has it, read
// once for the summary's footer and the fixes alike.
func (p *publishPhase) rawHeadSubject(ctx context.Context) (string, error) {
	if !p.subjectRead {
		owner, repo := p.pr.ownerRepo()
		p.subject, p.subjectErr = p.client.CommitSubject(ctx, owner, repo, p.pr.headSHA)
		p.subjectRead = true
	}
	return p.subject, p.subjectErr
}

// headSubject is the head commit's subject line for the sticky comment's
// footer, cut and escaped for Markdown, "" when the forge did not say: the
// comment then names the commit by its hash.
func (p *publishPhase) headSubject(ctx context.Context) string {
	subject, err := p.rawHeadSubject(ctx)
	if err != nil {
		p.logger.Warn("head commit subject not read", "error", err)
	}
	return review.FooterSubject(subject)
}

// fixedFiles is the files of the head with byPath's fixes applied, and the
// fixes that changed them. A file that cannot be read keeps its fixes as
// comments.
func (p *publishPhase) fixedFiles(ctx context.Context, byPath map[string][]review.Finding) ([]forge.FileChange, []review.Finding) {
	owner, repo := p.pr.ownerRepo()
	var files []forge.FileChange
	var fixed []review.Finding
	for _, path := range slices.Sorted(maps.Keys(byPath)) {
		content, err := p.client.FileAt(ctx, owner, repo, p.pr.headSHA, path)
		if err != nil {
			p.problem(store.ProblemFixes, "suggested fixes to a file not applied", err, "path", path)
			continue
		}
		spliced, done := splice(string(content), byPath[path])
		if len(done) > 0 {
			files = append(files, forge.FileChange{Path: path, Content: []byte(spliced)})
			fixed = append(fixed, done...)
		}
	}
	return files, fixed
}

// commitFixes commits files onto the head. It records the head first, so
// that no approval rests on a commit that it made but could not record;
// fresh says that no earlier attempt recorded it. It dismisses kritika's approval before
// it commits, which the fixes withdraw: their commit's own review judges the
// pull request again. It returns the commit and whether the head moved on
// to it, or may have. It takes the head back only where it recorded it and
// committed nothing for certain: a commit that it never made, or one that
// the forge refused. A head that a review someone asked for released before
// the attempt gets that release back in the same cases. note says why it
// committed nothing, or that it cannot tell.
func (p *publishPhase) commitFixes(
	ctx context.Context, fixed []review.Finding, files []forge.FileChange, fresh bool,
) (sha string, applied bool, note string) {
	const unknown = "kritika may have applied suggested fixes: the forge did not say"
	owner, repo := p.pr.ownerRepo()
	// Recording the head holds its status again, where a review someone
	// asked for released it. An attempt that commits nothing for certain
	// gives the release back.
	released := slices.Contains(p.pr.applied.Released, p.pr.headSHA)
	if err := p.holdHead(ctx); err != nil {
		p.logger.Warn("suggested fixes not applied: the head was not recorded", "error", err)
		return "", false, "suggested fixes were not applied: kritika could not record them"
	}
	takeBack := func(note string) (string, bool, string) {
		switch {
		case fresh:
			p.unrecordApplied(ctx)
		case !released || !p.releaseHead(ctx):
			return "", true, unknown
		}
		return "", false, note
	}
	// A status that passed before the head was held must not stand while
	// the fixes land.
	if err := p.client.SetStatus(ctx, owner, repo, p.pr.headSHA, forge.StatusPending, "kritika: applying suggested fixes"); err != nil {
		p.problem(store.ProblemFixes, "suggested fixes not applied: the head's status was not held", err)
		return takeBack("suggested fixes were not applied: the head's status could not be held")
	}
	if _, err := p.client.DismissApprovals(ctx, owner, repo, p.pr.number, "kritika: applying suggested fixes."); err != nil {
		p.problem(store.ProblemFixes, "suggested fixes not applied: kritika's approval was not dismissed", err)
		return takeBack("suggested fixes were not applied: kritika's approval could not be dismissed")
	}
	sha, err := p.client.CommitFiles(ctx, owner, repo, p.pr.headRef, p.pr.headSHA, fixesMessage(p.pr.headSHA, fixed), files)
	switch {
	case errors.Is(err, forge.ErrUnsupported):
		return takeBack("suggested fixes are not applied on this forge")
	case errors.Is(err, forge.ErrCommitRefused):
		p.problem(store.ProblemFixes, "the commit of suggested fixes was refused", err)
		return takeBack("suggested fixes were not applied: the forge refused the commit")
	case err != nil:
		if sha = p.landedFixes(ctx); sha == "" {
			p.problem(store.ProblemFixes, "the commit of suggested fixes failed", err)
			return "", true, unknown
		}
		p.logger.Warn("the commit of suggested fixes landed, though the forge answered with an error", "commit", sha, "error", err)
	}
	p.recordCommit(ctx, sha)
	return sha, true, ""
}

// recordCommit records sha, kritika's commit of fixes. Failing that, the head
// it was made onto, recorded before, stands for it.
func (p *publishPhase) recordCommit(ctx context.Context, sha string) {
	if err := p.w.Store.WithAccount(ctx, p.account.ID(), func(tx pgx.Tx) error {
		return store.RecordAppliedCommit(ctx, tx, p.pr.id, p.pr.headSHA, sha)
	}); err != nil {
		p.logger.Warn("the commit of suggested fixes was not recorded; the head it was made on stands for it", "commit", sha, "error", err)
		return
	}
	p.pr.applied.Commits = appendNew(p.pr.applied.Commits, sha)
	p.pr.applied.Landed = appendNew(p.pr.applied.Landed, p.pr.headSHA)
	p.pr.applied.Released = slices.DeleteFunc(p.pr.applied.Released, func(c string) bool { return c == p.pr.headSHA })
}

// releaseHead releases the status hold on the head (store.ReleaseAppliedOnto)
// and reports whether it did. The head stays recorded, so approval stays
// guarded.
func (p *publishPhase) releaseHead(ctx context.Context) bool {
	if err := p.w.Store.WithAccount(ctx, p.account.ID(), func(tx pgx.Tx) error {
		return store.ReleaseAppliedOnto(ctx, tx, p.pr.id, p.pr.headSHA)
	}); err != nil {
		p.logger.Warn("the status hold on the head stays", "error", err)
		return false
	}
	p.pr.applied.Released = appendNew(p.pr.applied.Released, p.pr.headSHA)
	return true
}

// holdHead records the head among those that kritika commits fixes onto,
// which holds its status (store.RecordAppliedOnto).
func (p *publishPhase) holdHead(ctx context.Context) error {
	if err := p.w.Store.WithAccount(ctx, p.account.ID(), func(tx pgx.Tx) error {
		return store.RecordAppliedOnto(ctx, tx, p.pr.id, p.pr.headSHA)
	}); err != nil {
		return err
	}
	p.pr.applied.Onto = appendNew(p.pr.applied.Onto, p.pr.headSHA)
	p.pr.applied.Released = slices.DeleteFunc(p.pr.applied.Released, func(c string) bool { return c == p.pr.headSHA })
	return nil
}

// appendNew is list with sha added where it lacks it.
func appendNew(list []string, sha string) []string {
	if slices.Contains(list, sha) {
		return list
	}
	return append(list, sha)
}

// landedFixes is kritika's commit of fixes onto the head that the branch
// points at, "" when the branch cannot be read or points at another commit.
// The commit is kritika's where its subject names the head, its one parent
// is the head, and kritika's bot authored it. A commit whose answer was lost
// can still land after the branch is read, so "" does not say that none did.
func (p *publishPhase) landedFixes(ctx context.Context) string {
	owner, repo := p.pr.ownerRepo()
	tip, _, err := p.client.BranchTip(ctx, owner, repo, p.pr.headRef)
	if err != nil || tip == p.pr.headSHA {
		return ""
	}
	info, err := p.client.Commit(ctx, owner, repo, tip)
	if err != nil || info.Subject != fixesSubject(p.pr.headSHA) || !slices.Equal(info.Parents, []string{p.pr.headSHA}) {
		return ""
	}
	if login, err := p.client.BotLogin(ctx); err != nil || !strings.EqualFold(info.Author, login) {
		return ""
	}
	return tip
}

// unrecordApplied takes back the head that a commit which was refused, or
// never made, was recorded on. Failing that, the head stays: the pull
// request is then not approved, which is the safe way to be wrong.
func (p *publishPhase) unrecordApplied(ctx context.Context) {
	if err := p.w.Store.WithAccount(ctx, p.account.ID(), func(tx pgx.Tx) error {
		return store.UnrecordAppliedOnto(ctx, tx, p.pr.id, p.pr.headSHA)
	}); err != nil {
		p.logger.Warn("the head of fixes that did not land stays recorded", "error", err)
		return
	}
	p.pr.applied.Onto = slices.DeleteFunc(p.pr.applied.Onto, func(c string) bool { return c == p.pr.headSHA })
}

// applicableFixes is the findings whose exact suggestion can be committed,
// by path and in line order. A finding carried from an earlier review is
// left out: its lines are that review's head. So is one on a path that own
// says configures kritika. Where two overlap, the first applies.
func applicableFixes(findings []review.Finding, own func(path string) bool) map[string][]review.Finding {
	byPath := map[string][]review.Finding{}
	for _, f := range findings {
		if f.Replacement == "" || f.CarriedFrom != "" || f.Line < 1 || own(f.Path) {
			continue
		}
		byPath[f.Path] = append(byPath[f.Path], f)
	}
	for path, fixes := range byPath {
		slices.SortStableFunc(fixes, func(a, b review.Finding) int { return cmp.Compare(a.Line, b.Line) })
		kept, last := fixes[:0], 0
		for _, f := range fixes {
			if f.Line > last {
				kept = append(kept, f)
				last = max(f.Line, f.EndLine)
			}
		}
		byPath[path] = kept
	}
	return byPath
}

// splice is content with the lines of each of fixes replaced by its
// replacement, and the fixes that changed it. fixes are in line order and do
// not overlap. A fix whose lines the content lacks is left out. Replaced
// lines end as the lines they replace do (see lineEnding), and the file's
// last line keeps lacking a line break where it lacks one.
func splice(content string, fixes []review.Finding) (string, []review.Finding) {
	lines := strings.SplitAfter(content, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	var done []review.Finding
	for _, f := range slices.Backward(fixes) {
		end := max(f.Line, f.EndLine)
		if end > len(lines) {
			continue
		}
		eol := lineEnding(lines[:end])
		repl := strings.Split(strings.TrimSuffix(f.Replacement, "\n"), "\n")
		replaced := lines[f.Line-1 : end]
		out := make([]string, len(repl))
		for j, l := range repl {
			// A replacement of as many lines keeps each line's own ending.
			if len(repl) == len(replaced) {
				out[j] = strings.TrimSuffix(l, "\r") + cmp.Or(ending(replaced[j]), eol)
				continue
			}
			out[j] = strings.TrimSuffix(l, "\r") + eol
		}
		if !strings.HasSuffix(lines[end-1], "\n") {
			out[len(out)-1] = strings.TrimSuffix(out[len(out)-1], eol)
		}
		if slices.Equal(out, replaced) {
			continue
		}
		lines = slices.Replace(lines, f.Line-1, end, out...)
		done = append(done, f)
	}
	slices.Reverse(done)
	return strings.Join(lines, ""), done
}

// ending is how l ends: "\r\n", "\n", or "" for a line without a break.
func ending(l string) string {
	switch {
	case strings.HasSuffix(l, "\r\n"):
		return "\r\n"
	case strings.HasSuffix(l, "\n"):
		return "\n"
	}
	return ""
}

// lineEnding is how the last of lines that ends at all ends, so that replaced
// lines end as the lines they replace do, or as the line before an
// unterminated last line does. It is "\n" where none ends.
func lineEnding(lines []string) string {
	for _, l := range slices.Backward(lines) {
		if strings.HasSuffix(l, "\r\n") {
			return "\r\n"
		}
		if strings.HasSuffix(l, "\n") {
			return "\n"
		}
	}
	return "\n"
}

// fixesMessage is the message of the commit that applies fixes onto head:
// what it does, then each fix by where it is and its finding's title.
func fixesMessage(head string, fixes []review.Finding) string {
	var b strings.Builder
	b.WriteString(fixesSubject(head) + "\n\n")
	for _, f := range fixes {
		fmt.Fprintf(&b, "- %s:%d %s\n", f.Path, f.Line, f.Title)
	}
	return b.String()
}

// carriedHead reads pr's head and what kritika's fixes did to it again, under the
// publication lock that a commit of fixes is made under too, for the approval
// that a skip carries. It reports whether pr's head is still the pull
// request's: one that moved, as to kritika's commit of fixes, is not the
// skip's to approve.
func (b *Base) carriedHead(ctx context.Context, accountID string, pr *pullRequest) (bool, error) {
	var head string
	var applied store.AppliedFixes
	if err := b.Store.WithAccount(ctx, accountID, func(tx pgx.Tx) error {
		var err error
		if head, err = store.PullRequestHead(ctx, tx, pr.id); err != nil {
			return err
		}
		applied, err = store.ReadAppliedFixes(ctx, tx, pr.id)
		return err
	}); err != nil {
		return false, err
	}
	pr.applied = applied
	return head == pr.headSHA, nil
}

// headHeld reports whether a status of kritika's that passes head, of
// repository repositoryID, is held (store.HeadHeld). It reads it under the
// caller's publication lock, which a commit of fixes is recorded under too.
func (b *Base) headHeld(ctx context.Context, accountID, repositoryID, head string) (bool, error) {
	var held bool
	err := b.Store.WithAccount(ctx, accountID, func(tx pgx.Tx) error {
		var err error
		held, err = store.HeadHeld(ctx, tx, repositoryID, head)
		return err
	})
	return held, err
}

// reloadApplied reads what kritika's fixes did to pr again, and leaves it as
// it was where the read fails. Under the publication lock,
// which a commit of fixes is made under too, an approval then rests on every
// commit of fixes made so far.
func (b *Base) reloadApplied(ctx context.Context, accountID string, pr *pullRequest) error {
	var applied store.AppliedFixes
	if err := b.Store.WithAccount(ctx, accountID, func(tx pgx.Tx) error {
		var err error
		applied, err = store.ReadAppliedFixes(ctx, tx, pr.id)
		return err
	}); err != nil {
		return err
	}
	pr.applied = applied
	return nil
}
