package worker

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/jobs"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/tuning"
)

// TestConfidenceBudget: the scorer gets twice the agent's prompt budget,
// up to the cap, and never less than the agent's.
func TestConfidenceBudget(t *testing.T) {
	for prompt, want := range map[int]int{1_000: 2_000, tuning.Get().Review.DefaultBudgetTokens: 96_000, 60_000: 96_000, 120_000: 120_000} {
		if got := confidenceBudget(prompt); got != want {
			t.Errorf("confidenceBudget(%d) = %d, want %d", prompt, got, want)
		}
	}
}

func TestVerdict(t *testing.T) {
	tests := []struct {
		name       string
		confidence *review.Confidence
		unscored   bool
		gate       bool
		unfinished int
		findings   int
		wantState  forge.StatusState
		wantDesc   string
	}{
		{name: "no score asked for, no findings", wantState: forge.StatusSuccess, wantDesc: "no findings"},
		{name: "no score asked for, findings", findings: 2, wantState: forge.StatusSuccess, wantDesc: "2 finding(s)"},
		{
			name: "a score that reaches the threshold", confidence: &review.Confidence{Score: 4, Threshold: 4}, gate: true, findings: 1,
			wantState: forge.StatusSuccess, wantDesc: "confidence 4/5, 1 finding(s)",
		},
		{
			name: "a score under the threshold, gated", confidence: &review.Confidence{Score: 3, Threshold: 5}, gate: true, findings: 1,
			wantState: forge.StatusFailure, wantDesc: "confidence 3/5, below 5, 1 finding(s)",
		},
		{
			name: "a score under the threshold, not gated", confidence: &review.Confidence{Score: 3, Threshold: 5}, findings: 1,
			wantState: forge.StatusSuccess, wantDesc: "confidence 3/5, 1 finding(s)",
		},
		{name: "a score asked for and not given, gated", unscored: true, gate: true, wantState: forge.StatusError, wantDesc: "confidence not scored, no findings"},
		{name: "a score asked for and not given, not gated", unscored: true, wantState: forge.StatusSuccess, wantDesc: "confidence not scored, no findings"},
		{
			name: "a split review a part of which went unreviewed", confidence: &review.Confidence{Score: 5, Threshold: 4}, unfinished: 1,
			findings: 2, wantState: forge.StatusError, wantDesc: "review incomplete, 2 finding(s)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &publishPhase{confidence: tt.confidence, unscored: tt.unscored, unfinished: tt.unfinished,
				settings: configfile.Settings{Confidence: configfile.Confidence{Gate: tt.gate}}}
			if state, desc := p.verdict(tt.findings); state != tt.wantState || desc != tt.wantDesc {
				t.Fatalf("verdict = %s %q, want %s %q", state, desc, tt.wantState, tt.wantDesc)
			}
		})
	}
}

func TestSkipVerdict(t *testing.T) {
	tests := []struct {
		name      string
		carried   *review.Confidence
		gate      bool
		wantState forge.StatusState
		wantDesc  string
	}{
		{name: "nothing carried", wantState: forge.StatusSuccess, wantDesc: "skipped (why)"},
		{name: "a carried score that passes", carried: &review.Confidence{Score: 5, Threshold: 5}, gate: true,
			wantState: forge.StatusSuccess, wantDesc: "confidence 5/5, skipped (why)"},
		{name: "a carried score that does not, gated", carried: &review.Confidence{Score: 2, Threshold: 5}, gate: true,
			wantState: forge.StatusFailure, wantDesc: "confidence 2/5, below 5, skipped (why)"},
		{name: "a carried score that does not, not gated", carried: &review.Confidence{Score: 2, Threshold: 5},
			wantState: forge.StatusSuccess, wantDesc: "confidence 2/5, skipped (why)"},
		{name: "a carried risk is given with a score that passes", carried: &review.Confidence{Score: 5, Threshold: 5, Risk: review.RiskMedium},
			gate: true, wantState: forge.StatusSuccess, wantDesc: "confidence 5/5, medium risk, skipped (why)"},
		{name: "a carried risk is given with a score that does not", carried: &review.Confidence{Score: 2, Threshold: 5, Risk: review.RiskHigh},
			gate: true, wantState: forge.StatusFailure, wantDesc: "confidence 2/5, below 5, high risk, skipped (why)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if state, desc := skipVerdict(tt.carried, tt.gate, "why"); state != tt.wantState || desc != tt.wantDesc {
				t.Fatalf("skipVerdict = %s %q, want %s %q", state, desc, tt.wantState, tt.wantDesc)
			}
		})
	}
}

// TestCarryApproval: an unchanged patch's carried score is held to the
// threshold and the risk ceiling asked for now. It decides kritika's approval
// only where the repository has it approve.
func TestCarryApproval(t *testing.T) {
	settings := func(approve bool, threshold int) configfile.Settings {
		return configfile.Settings{
			Review:     configfile.Review{Approve: approve, ApproveFindings: review.SeverityP2, ApproveRisk: review.RiskLow},
			Confidence: configfile.Confidence{Model: "p/judge", Threshold: threshold},
		}
	}
	carried := func(threshold int) *review.Confidence {
		return &review.Confidence{Score: 4, Threshold: threshold, Risk: review.RiskLow}
	}
	strict := settings(true, 4)
	strict.Review.ApproveFindings = review.SeverityNone
	unscored := func(findings review.Severity) configfile.Settings {
		return configfile.Settings{Review: configfile.Review{Approve: true, ApproveFindings: findings}}
	}
	tests := []struct {
		name                string
		settings            configfile.Settings
		carried             *review.Confidence
		open                review.Counts
		own                 []string
		applied             []string
		approved, dismissed string
	}{
		{name: "nothing carried withdraws from a pull request kritika committed fixes to", settings: unscored(review.SeverityP2),
			applied: []string{"c0ffee"}, dismissed: "o/r#7: kritika: kritika committed suggested fixes to this pull request at abcdef1."},
		{name: "nothing carried withdraws from it where applied allows it, for want of a score", applied: []string{"c0ffee"},
			settings:  configfile.Settings{Review: configfile.Review{Approve: true, ApproveFindings: review.SeverityP2, ApproveApplied: true}},
			dismissed: "o/r#7: kritika: kritika committed suggested fixes to this pull request, and approving it takes a confidence score at abcdef1."},
		{name: "nothing carried", settings: settings(true, 4)},
		{name: "a passing score approves beside open P2s under p2", settings: settings(true, 4), carried: carried(4),
			open: review.Counts{P2: 2}, approved: "o/r#7@abcdef1234"},
		{name: "a passing score withdraws beside an open P2 under none", settings: strict, carried: carried(4),
			open: review.Counts{P2: 1}, dismissed: "o/r#7: kritika: 0 P0, 0 P1 and 1 P2 finding(s) at abcdef1."},
		{name: "a passing score with nothing open approves under none", settings: strict, carried: carried(4),
			approved: "o/r#7@abcdef1234"},
		{name: "nothing carried leaves the approval beside open P2s under p2", settings: unscored(review.SeverityP2),
			open: review.Counts{P2: 1}},
		{name: "nothing carried withdraws beside an open P2 under none", settings: unscored(review.SeverityNone),
			open: review.Counts{P2: 1}, dismissed: "o/r#7: kritika: 0 P0, 0 P1 and 1 P2 finding(s) at abcdef1."},
		{name: "nothing carried approves nothing under none", settings: unscored(review.SeverityNone)},
		{name: "approvals off", settings: settings(false, 4), carried: carried(4)},
		{name: "a score that still passes approves the new head", settings: settings(true, 4), carried: carried(4),
			approved: "o/r#7@abcdef1234"},
		{name: "a threshold raised since withdraws", settings: settings(true, 5), carried: carried(5),
			dismissed: "o/r#7: kritika: confidence 4/5 is below the threshold of 5 at abcdef1."},
		{name: "nothing carried for a pull request the repository left unscored withdraws",
			settings:  configfile.Settings{Review: configfile.Review{Approve: true}, Confidence: configfile.Confidence{RepoUnscored: true}},
			dismissed: "o/r#7: kritika: this repository's confidence.when leaves it unscored at abcdef1."},
		{name: "a passing score withdraws from a patch that changes kritika's files", settings: settings(true, 4), carried: carried(4),
			own: []string{".kritika.yaml"}, dismissed: "o/r#7: kritika: it changes files that configure kritika (.kritika.yaml) at abcdef1."},
		{name: "nothing carried withdraws from a patch that changes kritika's files", settings: settings(true, 4),
			own:       []string{".agents/skills/go/SKILL.md"},
			dismissed: "o/r#7: kritika: it changes files that configure kritika (.agents/skills/go/SKILL.md) at abcdef1."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &approvalForge{}
			carryApproval(t.Context(), slog.New(slog.DiscardHandler), approvalInScope, f,
				&pullRequest{repository: "o/r", number: 7, headSHA: "abcdef1234", applied: store.AppliedFixes{Commits: tt.applied}}, tt.settings, tt.carried, tt.open, tt.own)
			if f.approved != tt.approved || f.dismissed != tt.dismissed {
				t.Fatalf("approved %q dismissed %q, want %q and %q", f.approved, f.dismissed, tt.approved, tt.dismissed)
			}
		})
	}
}

// TestEarlierRisk: a review of a new head is given the risk that the last
// review was rated under the same instructions. A re-run of the same head, a
// re-run asked for, a rating under other instructions, and one that a floor
// held start afresh.
func TestEarlierRisk(t *testing.T) {
	rated := func(rubric string) *review.Confidence {
		return &review.Confidence{Score: 4, Risk: review.RiskHigh, Reason: "A major bump.", Rubric: rubric}
	}
	tests := []struct {
		name    string
		prior   priorReview
		trigger string
		want    *review.EarlierRisk
	}{
		{name: "no earlier review"},
		{name: "an earlier review left unscored", prior: priorReview{id: "r1", headSHA: "old"}},
		{name: "a re-run of the head it rated", prior: priorReview{id: "r1", headSHA: "new", confidence: rated("rubric")}},
		{name: "a rating under other instructions", prior: priorReview{id: "r1", headSHA: "old", confidence: rated("other")}},
		{name: "a rating from before rubrics", prior: priorReview{id: "r1", headSHA: "old", confidence: rated("")}},
		{name: "a re-run asked for at a new head", prior: priorReview{id: "r1", headSHA: "old", confidence: rated("rubric")}, trigger: jobs.TriggerManual},
		{name: "a rating a floor held", prior: priorReview{id: "r1", headSHA: "old",
			confidence: &review.Confidence{Score: 4, Risk: review.RiskHigh, Rated: review.RiskLow, Held: "charts/x.yaml", Reason: "Docs only.", Rubric: "rubric"}}},
		{name: "a new head under the same instructions", prior: priorReview{id: "r1", headSHA: "old", confidence: rated("rubric")},
			want: &review.EarlierRisk{HeadSHA: "old", Risk: review.RiskHigh, Reason: "A major bump."}},
		{name: "a rating with a concern", prior: priorReview{id: "r1", headSHA: "old",
			confidence: &review.Confidence{Score: 4, Risk: review.RiskMedium, Reason: "Not shown applied.", Rubric: "rubric", Concern: true}},
			want: &review.EarlierRisk{HeadSHA: "old", Risk: review.RiskMedium, Reason: "Not shown applied.", Concern: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := earlierRisk(tt.prior, "new", "rubric", tt.trigger)
			if (got == nil) != (tt.want == nil) || (got != nil && *got != *tt.want) {
				t.Fatalf("earlierRisk = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestConcernCarries: a concern stays told across reviews that, told of
// it, have none of their own for it, so the score does not swing back.
func TestConcernCarries(t *testing.T) {
	rated := func(concern bool) priorReview {
		return priorReview{id: "r", headSHA: "old", confidence: &review.Confidence{Risk: review.RiskMedium, Rubric: "rubric", Concern: concern}}
	}
	// A raises it, B and C are told of it and have none of their own.
	a := concerned(true, earlierRisk(priorReview{}, "a", "rubric", ""))
	b := concerned(false, earlierRisk(rated(a), "b", "rubric", ""))
	c := concerned(false, earlierRisk(rated(b), "c", "rubric", ""))
	if !a || !b || !c {
		t.Fatalf("concerned across reviews = %v, %v, %v; want it kept", a, b, c)
	}
	// A re-run rates afresh, so it is told nothing and keeps nothing.
	if concerned(false, earlierRisk(rated(true), "d", "rubric", jobs.TriggerManual)) {
		t.Fatal("a manual re-run kept the concern")
	}
	if concerned(false, earlierRisk(rated(false), "e", "rubric", "")) {
		t.Fatal("a concern appeared that no review had")
	}
}

// TestAttachHistory: a dependency's last rating is given at the bump of
// this change that moves it, in the order of the bumps, and one that no
// bump moves is left out.
func TestAttachHistory(t *testing.T) {
	listed := []review.Bump{
		{Path: "a.yaml", Line: 3, Key: "a.yaml tag: *.*.*"},
		{Path: "b.yaml", Line: 7, Key: "b.yaml tag: *.*.*"},
		{Path: "c.yaml", Line: 9, Key: "c.yaml tag: *.*.*"},
	}
	rows := []review.BumpHistory{
		{Key: "c.yaml tag: *.*.*", Number: 3, Step: review.StepPatch, Reach: review.ReachCentral, Risk: review.RiskMedium},
		{Key: "a.yaml tag: *.*.*", Number: 1, Step: review.StepMinor, Reach: review.ReachStandalone, Risk: review.RiskLow, Reason: "r"},
		{Key: "z.yaml tag: *.*.*", Number: 2, Step: review.StepMajor, Reach: review.ReachShared, Risk: review.RiskHigh},
	}
	want := []review.BumpHistory{
		{Key: "a.yaml tag: *.*.*", Path: "a.yaml", Line: 3, Number: 1, Step: review.StepMinor, Reach: review.ReachStandalone, Risk: review.RiskLow, Reason: "r"},
		{Key: "c.yaml tag: *.*.*", Path: "c.yaml", Line: 9, Number: 3, Step: review.StepPatch, Reach: review.ReachCentral, Risk: review.RiskMedium},
	}
	if got := attachHistory(listed, rows); !slices.Equal(got, want) {
		t.Fatalf("attachHistory = %+v, want %+v", got, want)
	}
	if got := attachHistory(listed, nil); got != nil {
		t.Fatalf("attachHistory of none = %+v", got)
	}
}

// TestUniqueKeys: two bumps that share a key, such as the versions of two
// of a chart's dependencies, are not asked after, whether the list the
// judge is shown holds both or cuts off before the second.
func TestUniqueKeys(t *testing.T) {
	bumps := []review.Bump{
		{Path: "Chart.yaml", Line: 8, Key: "Chart.yaml version: *"},
		{Path: "a.yaml", Line: 3, Key: "a.yaml tag: *"},
		{Path: "b.yaml", Line: 3, Key: "b.yaml tag: *"},
		{Path: "Chart.yaml", Line: 11, Key: "Chart.yaml version: *"},
	}
	for _, tt := range []struct {
		name   string
		listed int
		want   []string
	}{
		{name: "the whole list", listed: 4, want: []string{"a.yaml tag: *", "b.yaml tag: *"}},
		{name: "cut before the second of a pair", listed: 3, want: []string{"a.yaml tag: *", "b.yaml tag: *"}},
		{name: "cut after the first bump", listed: 1},
		{name: "none listed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := uniqueKeys(bumps, tt.listed); !slices.Equal(got, tt.want) {
				t.Fatalf("uniqueKeys = %q, want %q", got, tt.want)
			}
		})
	}
	if got := uniqueKeys(nil, 0); got != nil {
		t.Fatalf("uniqueKeys of none = %q", got)
	}
}

// TestListedBumpsCutKeepsDuplicates: a list cut between two bumps that
// share a key leaves the first out of the keys asked after, and the stored
// verdicts hold the unlisted bump, with no reach, so the stored review
// shows the duplicate too.
func TestListedBumpsCutKeepsDuplicates(t *testing.T) {
	var diff strings.Builder
	for i := range 40 {
		path := fmt.Sprintf("kubernetes/apps/group-%02d/%s/app/helmrelease.yaml", i, strings.Repeat("x", 60))
		fmt.Fprintf(&diff, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1 +1 @@\n-    version: 1.2.3\n+    version: 1.2.4\n", path, path, path, path)
	}
	path := "kubernetes/apps/group-00/" + strings.Repeat("x", 60) + "/app/helmrelease.yaml"
	fmt.Fprintf(&diff, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -9 +9 @@\n-    version: 2.0.0\n+    version: 2.0.1\n", path, path, path, path)
	bumps := review.Bumps(diff.String())
	listed := review.ListedBumps(bumps)
	if len(listed) >= len(bumps) || bumps[0].Key != bumps[len(bumps)-1].Key {
		t.Fatalf("%d of %d bumps listed, first key %q, last key %q: the fixture must cut between a pair", len(listed), len(bumps), bumps[0].Key, bumps[len(bumps)-1].Key)
	}
	if keys := uniqueKeys(bumps, len(listed)); slices.Contains(keys, bumps[0].Key) || len(keys) != len(listed)-1 {
		t.Fatalf("keys = %q, want the listed ones but the pair's", keys)
	}
	verdicts := review.BumpVerdicts(bumps, make([]review.Reach, len(listed)))
	if len(verdicts) != len(bumps) || verdicts[len(bumps)-1].Reach != "" || verdicts[len(bumps)-1].Key != bumps[0].Key {
		t.Fatalf("verdicts = %d of %d bumps, last %+v", len(verdicts), len(bumps), verdicts[len(verdicts)-1])
	}
}
