package worker

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/store"
)

// approvalForge records the approval calls a publish makes.
type approvalForge struct {
	forge.Client
	approved, dismissed string
	requested           bool
	// none is a pull request with no approval of the bot's to dismiss.
	none            bool
	err, reviewsErr error
}

func (f *approvalForge) Approve(_ context.Context, owner, repo string, number int, headSHA string) (bool, error) {
	f.approved = owner + "/" + repo + "#" + string(rune('0'+number)) + "@" + headSHA
	return f.err == nil, f.err
}

func (f *approvalForge) ChangesRequested(context.Context, string, string, int) (bool, error) {
	return f.requested, f.reviewsErr
}

func (f *approvalForge) DismissApprovals(_ context.Context, owner, repo string, number int, message string) (int, error) {
	f.dismissed = owner + "/" + repo + "#" + string(rune('0'+number)) + ": " + message
	if f.none {
		return 0, f.err
	}
	return 1, f.err
}

func TestApprove(t *testing.T) {
	t.Parallel()
	scored := configfile.Confidence{Model: "p/judge", Threshold: 4}
	const approves, withdraws = "o/r#7@abcdef1234", "o/r#7: kritika: "
	tests := []struct {
		name                string
		counts              review.Counts
		findings            review.Severity
		want                configfile.Confidence
		confidence          *review.Confidence
		unscored, requested bool
		moved               bool
		unfinished          int
		own                 []string
		// onto are heads kritika committed fixes onto, applied the commits
		// of fixes it made, and approveApplied is review.approve's applied.
		onto, applied       []string
		approveApplied      bool
		err, reviewsErr     error
		approved, dismissed string
		outcome             review.Approval
	}{
		{name: "nothing found approves", approved: approves,
			outcome: review.Approval{Approved: true, Reason: "nothing at P0 or P1 found"}},
		{name: "nits alone approve", counts: review.Counts{P2: 3}, approved: approves,
			outcome: review.Approval{Approved: true, Reason: "nothing at P0 or P1 found"}},
		{name: "nothing found approves under none", findings: review.SeverityNone, approved: approves,
			outcome: review.Approval{Approved: true, Reason: "nothing found"}},
		{name: "nits withdraw under none", counts: review.Counts{P2: 3}, findings: review.SeverityNone,
			dismissed: withdraws + "0 P0, 0 P1 and 3 P2 finding(s) at abcdef1.", outcome: review.Approval{Reason: "0 P0, 0 P1 and 3 P2 finding(s)"}},
		{name: "an important finding withdraws", counts: review.Counts{P1: 1, P2: 1},
			dismissed: withdraws + "0 P0 and 1 P1 finding(s) at abcdef1.", outcome: review.Approval{Reason: "0 P0 and 1 P1 finding(s)"}},
		{name: "a blocking finding withdraws", counts: review.Counts{P0: 2},
			dismissed: withdraws + "2 P0 and 0 P1 finding(s) at abcdef1.", outcome: review.Approval{Reason: "2 P0 and 0 P1 finding(s)"}},
		{name: "a forge error is logged, not raised, and the summary says so", err: errors.New("forbidden"),
			approved: approves, outcome: review.Approval{Reason: "the approval could not be posted"}},
		{name: "a score and a risk within bounds approve", want: scored,
			confidence: &review.Confidence{Score: 4, Threshold: 4, Risk: review.RiskMedium},
			// The confidence line states the score and the risk already.
			approved: approves, outcome: review.Approval{Approved: true}},
		{name: "a score and a risk within bounds approve nits under p2", counts: review.Counts{P2: 2}, findings: review.SeverityP2, want: scored,
			confidence: &review.Confidence{Score: 5, Threshold: 4, Risk: review.RiskLow}, approved: approves, outcome: review.Approval{Approved: true}},
		{name: "a score and a risk within bounds approve nothing found under none", findings: review.SeverityNone, want: scored,
			confidence: &review.Confidence{Score: 5, Threshold: 4, Risk: review.RiskLow}, approved: approves, outcome: review.Approval{Approved: true}},
		{name: "an important finding withdraws whatever the score", counts: review.Counts{P1: 1}, findings: review.SeverityP2,
			want: configfile.Confidence{Model: "p/judge", Threshold: 3}, confidence: &review.Confidence{Score: 3, Threshold: 3, Risk: review.RiskLow},
			dismissed: withdraws + "0 P0 and 1 P1 finding(s) at abcdef1.", outcome: review.Approval{Reason: "0 P0 and 1 P1 finding(s)"}},
		{name: "nits withdraw under none whatever the score", counts: review.Counts{P2: 1}, findings: review.SeverityNone, want: scored,
			confidence: &review.Confidence{Score: 5, Threshold: 4, Risk: review.RiskLow},
			dismissed:  withdraws + "0 P0, 0 P1 and 1 P2 finding(s) at abcdef1.", outcome: review.Approval{Reason: "0 P0, 0 P1 and 1 P2 finding(s)"}},
		{name: "a score under the threshold withdraws, whatever was found", want: scored,
			confidence: &review.Confidence{Score: 3, Threshold: 4, Risk: review.RiskLow},
			dismissed:  withdraws + "confidence 3/5 is below the threshold of 4 at abcdef1.", outcome: review.Approval{Reason: "confidence 3/5 is below the threshold of 4"}},
		{name: "a risk above the ceiling withdraws, whatever the score", want: scored,
			confidence: &review.Confidence{Score: 5, Threshold: 4, Risk: review.RiskHigh},
			dismissed:  withdraws + "high risk is above the medium this repository approves at abcdef1.",
			outcome:    review.Approval{Reason: "high risk is above the medium this repository approves"}},
		{name: "a review left unscored withdraws", want: scored, unscored: true, dismissed: withdraws + "confidence was not scored at abcdef1.",
			outcome: review.Approval{Reason: "confidence was not scored"}},
		{name: "a reviewer's request for changes withdraws", requested: true, dismissed: withdraws + "a reviewer has requested changes at abcdef1.",
			outcome: review.Approval{Reason: "a reviewer has requested changes"}},
		{name: "reviews that cannot be read approve nothing and withdraw nothing", reviewsErr: errors.New("forbidden"),
			outcome: review.Approval{Reason: "the pull request's reviews could not be read"}},
		{name: "a head that moved is not approved", moved: true, outcome: review.Approval{Reason: "the head moved during the review"}},
		{name: "a dismissal that fails is said to", counts: review.Counts{P0: 1}, err: errors.New("forbidden"),
			dismissed: withdraws + "1 P0 and 0 P1 finding(s) at abcdef1.",
			outcome:   review.Approval{Reason: "1 P0 and 0 P1 finding(s); an earlier approval, if one stands, could not be dismissed"}},
		{name: "a head that moved still loses an approval its findings forbid", moved: true, counts: review.Counts{P0: 1},
			dismissed: withdraws + "1 P0 and 0 P1 finding(s) at abcdef1.", outcome: review.Approval{Reason: "1 P0 and 0 P1 finding(s)"}},
		{name: "a pull request a repository's confidence.when left unscored withdraws", want: configfile.Confidence{RepoUnscored: true},
			dismissed: withdraws + "this repository's confidence.when leaves it unscored at abcdef1.",
			outcome:   review.Approval{Reason: "this repository's confidence.when leaves it unscored"}},
		{name: "a split review with an unfinished part withdraws", unfinished: 1,
			dismissed: withdraws + "parts of the change went unreviewed at abcdef1.", outcome: review.Approval{Reason: "parts of the change went unreviewed"}},
		{name: "fixes kritika committed withdraw", applied: []string{"c0ffee"},
			dismissed: withdraws + "kritika committed suggested fixes to this pull request at abcdef1.",
			outcome:   review.Approval{Reason: "kritika committed suggested fixes to this pull request"}},
		{name: "fixes kritika committed withdraw without a score, even where applied allows them", applied: []string{"c0ffee"},
			approveApplied: true,
			dismissed:      withdraws + "kritika committed suggested fixes to this pull request, and approving it takes a confidence score at abcdef1.",
			outcome:        review.Approval{Reason: "kritika committed suggested fixes to this pull request, and approving it takes a confidence score"}},
		{name: "a head that kritika committed fixes onto is not approved, as one that moved", onto: []string{"abcdef1234"},
			applied:        []string{"c0ffee"},
			approveApplied: true, want: scored, confidence: &review.Confidence{Score: 5, Threshold: 4, Risk: review.RiskLow},
			outcome: review.Approval{Reason: "the head moved during the review"}},
		{name: "kritika's own commit of fixes approves with a passing score where applied allows it", onto: []string{"parent"},
			applied: []string{"abcdef1234"}, approveApplied: true, want: scored, confidence: &review.Confidence{Score: 5, Threshold: 4, Risk: review.RiskLow},
			approved: approves, outcome: review.Approval{Approved: true}},
		{name: "fixes kritika committed approve with a passing score where applied allows them", applied: []string{"c0ffee"},
			approveApplied: true, want: scored, confidence: &review.Confidence{Score: 5, Threshold: 4, Risk: review.RiskLow},
			approved: approves, outcome: review.Approval{Approved: true}},
		{name: "a change to kritika's files withdraws", own: []string{".kritika.yaml"},
			dismissed: withdraws + "it changes files that configure kritika (.kritika.yaml) at abcdef1.",
			outcome:   review.Approval{Reason: "it changes files that configure kritika (.kritika.yaml)"}},
		{name: "a change to kritika's files withdraws even when a reviewer's request cannot be read", own: []string{".claude/rules/go.md"},
			reviewsErr: errors.New("forbidden"), dismissed: withdraws + "it changes files that configure kritika (.claude/rules/go.md) at abcdef1.",
			outcome: review.Approval{Reason: "it changes files that configure kritika (.claude/rules/go.md)"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &approvalForge{err: tt.err, requested: tt.requested, reviewsErr: tt.reviewsErr}
			p := &publishPhase{
				client: f, pr: &pullRequest{repository: "o/r", number: 7, headSHA: "abcdef1234", applied: store.AppliedFixes{Onto: tt.onto, Commits: tt.applied}},
				logger: slog.New(slog.DiscardHandler),
				settings: configfile.Settings{
					Review:     configfile.Review{ApproveFindings: tt.findings, ApproveRisk: review.RiskMedium, ApproveApplied: tt.approveApplied},
					Confidence: tt.want,
				},
				confidence: tt.confidence,
				unscored:   tt.unscored, unfinished: tt.unfinished,
				ownChanged: tt.own,
			}
			got := p.approve(t.Context(), tt.counts, !tt.moved, approvalInScope)
			if f.approved != tt.approved || f.dismissed != tt.dismissed {
				t.Fatalf("approved %q dismissed %q, want %q and %q", f.approved, f.dismissed, tt.approved, tt.dismissed)
			}
			if got == nil || *got != tt.outcome {
				t.Fatalf("outcome = %+v, want %+v", got, tt.outcome)
			}
		})
	}
}

// TestApproveOutOfScope: a pull request review.approve's conditions do not
// hold for is never approved, whatever its verdict: an approval the bot gave
// it is dismissed and said to be, and one it never had gets no word.
// Conditions that kritika failed to judge leave the approval as it stands.
func TestApproveOutOfScope(t *testing.T) {
	t.Parallel()
	const reason = "review.approve's conditions no longer hold for this pull request"
	for _, tt := range []struct {
		name      string
		scope     approvalScope
		none      bool
		err       error
		dismissed string
		outcome   *review.Approval
	}{
		{name: "an earlier approval is dismissed", scope: approvalOutOfScope,
			dismissed: "o/r#7: kritika: " + reason + " at abcdef1.", outcome: &review.Approval{Reason: reason}},
		{name: "none to dismiss says nothing", scope: approvalOutOfScope, none: true, dismissed: "o/r#7: kritika: " + reason + " at abcdef1."},
		{name: "a dismissal that fails is said to", scope: approvalOutOfScope, err: errors.New("forbidden"),
			dismissed: "o/r#7: kritika: " + reason + " at abcdef1.",
			outcome:   &review.Approval{Reason: "review.approve's conditions do not hold for this pull request; an earlier approval, if one stands, could not be dismissed"}},
		{name: "unjudged conditions touch nothing", scope: approvalUnjudged, outcome: &review.Approval{Reason: "review.approve's conditions could not be judged"}},
		{name: "a pull request closed since the review began is left as it stands", scope: approvalClosed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := &approvalForge{none: tt.none, err: tt.err}
			p := &publishPhase{client: f, pr: &pullRequest{repository: "o/r", number: 7, headSHA: "abcdef1234"}, logger: slog.New(slog.DiscardHandler)}
			got := p.approve(t.Context(), review.Counts{}, true, tt.scope)
			if f.approved != "" || f.dismissed != tt.dismissed {
				t.Fatalf("approved %q dismissed %q, want none and %q", f.approved, f.dismissed, tt.dismissed)
			}
			if (got == nil) != (tt.outcome == nil) || (got != nil && *got != *tt.outcome) {
				t.Fatalf("outcome = %+v, want %+v", got, tt.outcome)
			}
		})
	}
}

// TestChangedOwn: the paths of a change that steer kritika's reviews are
// .kritika.yaml, the rule file and skill directories, and the files that the
// configuration names, by either name of a rename. A path that only shares
// a prefix with one of them is not.
func TestChangedOwn(t *testing.T) {
	t.Parallel()
	settings := configfile.Settings{
		Skills: configfile.Skills{Paths: []string{"docs/skills/"}},
		Review: configfile.Review{
			Rules:     []configfile.Rule{{ID: "sql", File: "docs/sql-rules.md"}},
			Templates: configfile.ReviewTemplates{Summary: "./.github/kritika/summary.md"},
			Context:   []configfile.ContextFile{{Path: "AGENTS.md", Description: "Conventions."}},
		},
		Reviewers: map[string]configfile.Reviewer{"security": {File: "docs/security-agent.md"}},
	}
	const renamed = "diff --git a/.kritika.yaml b/kritika.yaml.bak\nsimilarity index 100%\nrename from .kritika.yaml\nrename to kritika.yaml.bak\n"
	for _, tt := range []struct {
		name    string
		changed []string
		diff    string
		want    []string
	}{
		{name: "code alone", changed: []string{"main.go", "docs/index.md"}},
		{name: "the repository file", changed: []string{"main.go", ".kritika.yaml"}, want: []string{".kritika.yaml"}},
		{name: "rule file directories", changed: []string{".agents/rules/go.md", ".claude/rules/sql/x.md"},
			want: []string{".agents/rules/go.md", ".claude/rules/sql/x.md"}},
		{name: "the configured skill directory, not the default one",
			changed: []string{"docs/skills/go/SKILL.md", ".agents/skills/go/SKILL.md"}, want: []string{"docs/skills/go/SKILL.md"}},
		{name: "files the configuration names",
			changed: []string{"docs/sql-rules.md", ".github/kritika/summary.md", "AGENTS.md", "docs/security-agent.md"},
			want:    []string{"docs/sql-rules.md", ".github/kritika/summary.md", "AGENTS.md", "docs/security-agent.md"}},
		{name: "a shared prefix is not a match", changed: []string{".kritika.yaml.bak", "docs/skillset/x.md", ".claude/rules.md"}},
		{name: "a rename away is by its base-side name", changed: []string{"kritika.yaml.bak"}, diff: renamed,
			want: []string{".kritika.yaml"}},
		{name: "a forge diff alone", diff: renamed, want: []string{".kritika.yaml"}},
		{name: "a path is listed once", changed: []string{".kritika.yaml"},
			diff: "diff --git a/.kritika.yaml b/.kritika.yaml\n--- a/.kritika.yaml\n+++ b/.kritika.yaml\n@@ -1 +1 @@\n-a\n+b\n",
			want: []string{".kritika.yaml"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := changedOwn(settings, slices.Concat(tt.changed, diffPaths(tt.diff))); !slices.Equal(got, tt.want) {
				t.Fatalf("changedOwn = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOwnReason(t *testing.T) {
	t.Parallel()
	got := ownReason([]string{"a", "b", "c", "d", "e"})
	if want := "it changes files that configure kritika (a, b, c and 2 more)"; got != want {
		t.Fatalf("ownReason = %q, want %q", got, want)
	}
}
