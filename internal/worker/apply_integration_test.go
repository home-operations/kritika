//go:build integration

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/configfile/configfiletest"
	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/ingest"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/store/storetest"
	"github.com/home-operations/kritika/internal/webhook"
)

// applyForge serves a file and a branch, records the commits that apply
// fixes to it, and counts the approvals it was asked to dismiss. kritika's
// commit of fixes is c0ffee.
type applyForge struct {
	forge.Client
	commitErr, tipErr, dismissErr error
	tip                           string
	commits                       []forge.FileChange
	branch, parent                string
	dismissed                     int
}

func (f *applyForge) FileAt(context.Context, string, string, string, string) ([]byte, error) {
	return []byte("a\nb\n"), nil
}

func (f *applyForge) CommitSubject(_ context.Context, _, _, sha string) (string, error) {
	if sha == "c0ffee" {
		return fixesHeadline, nil
	}
	return "feat: something", nil
}

func (f *applyForge) CommitFiles(_ context.Context, _, _, branch, parent, _ string, files []forge.FileChange) (string, error) {
	f.branch, f.parent = branch, parent
	if f.commitErr != nil {
		return "", f.commitErr
	}
	f.commits = append(f.commits, files...)
	return "c0ffee", nil
}

func (f *applyForge) BranchTip(context.Context, string, string, string) (string, string, error) {
	return f.tip, "", f.tipErr
}

func (f *applyForge) DismissApprovals(context.Context, string, string, int, string) (int, error) {
	f.dismissed++
	return 1, f.dismissErr
}

// TestApplyFixes: the review's exact suggestion is committed on the head it
// reviewed, which is recorded and whose approval is dismissed before. A
// review of that commit applies nothing. A delivery made again reports the
// commit at the branch's tip, or commits again. Only a commit that the forge
// refused, or that was never made, takes back the head that its own attempt
// recorded. Any other failure keeps it.
func TestApplyFixes(t *testing.T) {
	ctx := t.Context()
	st := storetest.Open(t)
	t.Setenv("TEST_PEM", "pem")
	t.Setenv("TEST_SECRET", "test-provider-key")
	file := configfiletest.Load(t, configYAML)
	if err := st.ApplyConfig(ctx, file); err != nil {
		t.Fatal(err)
	}
	storetest.Repositories(t, st, file, "onedr0p/home-ops")
	insertOnly, err := river.NewClient(riverpgxv5.New(st.App()), &river.Config{})
	if err != nil {
		t.Fatal(err)
	}
	account, _ := file.Account(configfile.ForgeGitHub, "onedr0p")
	open := func(number int) {
		out, err := ingest.NewService(st, insertOnly).Dispatch(ctx, ingest.Request{File: file, Account: account, Event: webhook.Event{
			Kind: webhook.KindPullRequest, Action: "opened", Account: "onedr0p",
			Repository:  &webhook.Repository{FullName: "onedr0p/home-ops", DefaultBranch: "main"},
			PullRequest: &webhook.PullRequest{Number: number, Title: "t", Author: "a", State: "open", HeadRef: "feature", HeadSHA: "head", BaseRef: "main"},
		}})
		if err != nil || out.Status != ingest.Enqueued {
			t.Fatalf("dispatch = %+v, %v", out, err)
		}
	}
	load := func(number int) *pullRequest {
		pr, err := loadPullRequest(ctx, st, account.ID(), configfile.RepositoryID(account.ID(), "onedr0p/home-ops"), number)
		if err != nil {
			t.Fatal(err)
		}
		return pr
	}
	findings := []review.Finding{{Path: "a.go", Line: 2, Replacement: "B", Title: "Capitalize"}}
	phase := func(number int, f *applyForge) *publishPhase {
		return &publishPhase{w: &publicationWorker{Store: st}, account: account, pr: load(number), client: f,
			settings: configfile.Settings{Review: configfile.Review{Apply: true}}, logger: slog.New(slog.DiscardHandler)}
	}

	t.Run("applies, and a review of its commit does not", func(t *testing.T) {
		open(4244)
		f := &applyForge{}
		if applied, note := phase(4244, f).applyFixes(ctx, findings); !applied || note != "kritika applied 1 suggested fix(es) in c0ffee" {
			t.Fatalf("applyFixes = %v, %q", applied, note)
		}
		if f.branch != "feature" || f.parent != "head" || len(f.commits) != 1 || string(f.commits[0].Content) != "a\nB\n" || f.dismissed != 1 {
			t.Fatalf("commit on %q onto %q of %+v, %d dismissal(s)", f.branch, f.parent, f.commits, f.dismissed)
		}
		if got := load(4244).applied; !slices.Equal(got.Onto, []string{"head"}) || !slices.Equal(got.Commits, []string{"c0ffee"}) {
			t.Fatalf("applied = %+v", got)
		}
		own := phase(4244, &applyForge{})
		own.pr.headSHA = "c0ffee"
		if applied, note := own.applyFixes(ctx, findings); applied ||
			note != "no suggested fixes were applied: the head is kritika's own commit of suggested fixes" {
			t.Fatalf("on kritika's own commit: applyFixes = %v, %q", applied, note)
		}
	})

	for _, tt := range []struct {
		name     string
		number   int
		head     string
		recorded bool
		f        *applyForge
		applied  bool
		note     string
		commits  int
		// onto and made are the heads and the commits recorded after.
		onto, made []string
	}{
		{name: "a delivery made again after its commit landed", number: 4252, recorded: true, f: &applyForge{tip: "c0ffee"},
			applied: true, note: "kritika applied 1 suggested fix(es) in c0ffee", onto: []string{"head"}},
		{name: "a delivery made again that stopped before its commit", number: 4253, recorded: true, f: &applyForge{tip: "head"},
			applied: true, note: "kritika applied 1 suggested fix(es) in c0ffee", commits: 1, onto: []string{"head"}, made: []string{"c0ffee"}},
		{name: "a head that moved", number: 4245, head: "newer", f: &applyForge{}},
		{name: "a forge without the API", number: 4246, f: &applyForge{commitErr: forge.ErrUnsupported},
			note: "suggested fixes are not applied on this forge"},
		{name: "a refused commit", number: 4247, f: &applyForge{commitErr: fmt.Errorf("%w: moved", forge.ErrCommitRefused), tip: "theirs"},
			note: "suggested fixes were not applied: the forge refused the commit"},
		{name: "a failed commit on a branch that did not move", number: 4248, f: &applyForge{commitErr: errors.New("timeout"), tip: "head"},
			applied: true, note: "kritika may have applied suggested fixes: the forge did not say", onto: []string{"head"}},
		{name: "a delivery made again whose commit is refused", number: 4255, recorded: true,
			f:       &applyForge{commitErr: fmt.Errorf("%w: moved", forge.ErrCommitRefused), tip: "theirs"},
			applied: true, note: "kritika may have applied suggested fixes: the forge did not say", onto: []string{"head"}},
		{name: "a lost answer to a commit that landed", number: 4249, f: &applyForge{commitErr: errors.New("timeout"), tip: "c0ffee"},
			applied: true, note: "kritika applied 1 suggested fix(es) in c0ffee", onto: []string{"head"}, made: []string{"c0ffee"}},
		{name: "a lost answer on a branch someone moved", number: 4250, f: &applyForge{commitErr: errors.New("timeout"), tip: "theirs"},
			applied: true, note: "kritika may have applied suggested fixes: the forge did not say", onto: []string{"head"}},
		{name: "a lost answer and a branch that cannot be read", number: 4254,
			f:       &applyForge{commitErr: errors.New("timeout"), tipErr: errors.New("timeout")},
			applied: true, note: "kritika may have applied suggested fixes: the forge did not say", onto: []string{"head"}},
		{name: "an approval that cannot be dismissed", number: 4251, f: &applyForge{dismissErr: errors.New("forbidden")},
			note: "suggested fixes were not applied: kritika's approval could not be dismissed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			open(tt.number)
			if tt.recorded {
				pr := load(tt.number)
				if err := st.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
					return store.RecordAppliedOnto(ctx, tx, pr.id, "head")
				}); err != nil {
					t.Fatal(err)
				}
			}
			p := phase(tt.number, tt.f)
			if tt.head != "" {
				p.pr.headSHA = tt.head
			}
			applied, note := p.applyFixes(ctx, findings)
			if applied != tt.applied || note != tt.note || len(tt.f.commits) != tt.commits {
				t.Fatalf("applyFixes = %v, %q with %d commit(s); want %v, %q with %d", applied, note, len(tt.f.commits), tt.applied, tt.note, tt.commits)
			}
			got := load(tt.number).applied
			if len(got.Onto)+len(tt.onto) > 0 && !slices.Equal(got.Onto, tt.onto) || len(got.Commits)+len(tt.made) > 0 && !slices.Equal(got.Commits, tt.made) {
				t.Fatalf("applied = %+v, want onto %v and commits %v", got, tt.onto, tt.made)
			}
		})
	}
}
