package worker

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/riverqueue/river"

	"github.com/home-operations/kritika/internal/forge"
	"github.com/home-operations/kritika/internal/tuning"
)

// settleForge answers MergeBaseSettled, and keeps the merge base it was
// asked about. One that stalls answers only once the question's context
// ends.
type settleForge struct {
	forge.Client
	settled bool
	err     error
	stalls  bool
	asked   *string
}

func (f settleForge) MergeBaseSettled(ctx context.Context, _, _ string, _ int, base, _ string) (bool, error) {
	*f.asked = base
	if f.stalls {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return f.settled, f.err
}

func TestAwaitMergeBase(t *testing.T) {
	t.Parallel()
	down := errors.New("forge down")
	w := tuning.Get().Worker
	tests := []struct {
		name string
		// settled and err are the forge's answer, and left is how much of
		// mergeBaseWait the review has not used yet.
		settled    bool
		err        error
		left       time.Duration
		wantDone   bool
		wantSnooze time.Duration
		wantFailed bool
	}{
		{name: "a settled merge base lets the review go on", settled: true, left: time.Minute},
		{name: "a merge base that lags a push snoozes the review", left: time.Minute, wantDone: true, wantSnooze: w.MergeBaseSnooze},
		{name: "a snooze is no longer than the wait that is left", left: w.MergeBaseSnooze / 2, wantDone: true, wantSnooze: w.MergeBaseSnooze / 2},
		{name: "a merge base that still lags a push fails the attempt", wantDone: true, wantFailed: true},
		{name: "a forge that cannot say snoozes the review", err: down, left: time.Minute, wantDone: true, wantSnooze: w.MergeBaseSnooze},
		{name: "a forge that still cannot say is taken at its word", err: down},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var asked string
			client := settleForge{settled: tt.settled, err: tt.err, asked: &asked}
			pr := &pullRequest{repository: "acme/widgets", number: 7, headSHA: "h"}
			queued := time.Now().Add(tt.left - w.MergeBaseWait)
			done, err := awaitMergeBase(t.Context(), client, pr, "b1", queued, slog.New(slog.DiscardHandler))
			if done != tt.wantDone || asked != "b1" {
				t.Fatalf("done = %v (%v) after asking about %q, want %v after asking about b1", done, err, asked, tt.wantDone)
			}
			// The snooze is cut to the wait that is left as awaitMergeBase
			// reads the clock, a moment after the test did.
			snooze, snoozed := errors.AsType[*river.JobSnoozeError](err)
			if tt.wantFailed {
				if err == nil || snoozed {
					t.Fatalf("err = %v, want one that fails the attempt", err)
				}
				return
			}
			if tt.wantSnooze == 0 {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				return
			}
			if !snoozed || snooze.Duration > tt.wantSnooze || snooze.Duration < tt.wantSnooze-time.Second {
				t.Fatalf("err = %v, want a snooze of %s", err, tt.wantSnooze)
			}
		})
	}
}

// TestAwaitMergeBaseBoundsAStalledForge: a forge that does not answer in
// mergeBaseTimeout is one that cannot say, whatever is left of the wait.
func TestAwaitMergeBaseBoundsAStalledForge(t *testing.T) {
	tuning.Override(t, func(v *tuning.Values) { v.Worker.MergeBaseTimeout = 50 * time.Millisecond })
	wait := tuning.Get().Worker.MergeBaseWait
	pr := &pullRequest{repository: "acme/widgets", number: 7, headSHA: "h"}
	for _, tt := range []struct {
		name       string
		queued     time.Time
		wantSnooze bool
	}{
		{name: "within the wait, the review snoozes", queued: time.Now(), wantSnooze: true},
		{name: "after the wait, the review goes on", queued: time.Now().Add(-wait)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var asked string
			started := time.Now()
			done, err := awaitMergeBase(t.Context(), settleForge{stalls: true, asked: &asked}, pr, "b1", tt.queued, slog.New(slog.DiscardHandler))
			_, snoozed := errors.AsType[*river.JobSnoozeError](err)
			if done != tt.wantSnooze || snoozed != tt.wantSnooze || (!snoozed && err != nil) || asked != "b1" {
				t.Fatalf("done = %v, err = %v after asking about %q, want snooze = %v", done, err, asked, tt.wantSnooze)
			}
			if took := time.Since(started); took > wait/2 {
				t.Fatalf("the forge was given %s to answer, want mergeBaseTimeout", took)
			}
		})
	}
}

// TestAwaitMergeBaseEndsWithItsJob: a job that is stopping fails its
// attempt rather than snoozing or going on.
func TestAwaitMergeBaseEndsWithItsJob(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var asked string
	pr := &pullRequest{repository: "acme/widgets", number: 7, headSHA: "h"}
	for _, client := range []settleForge{{asked: &asked}, {err: context.Canceled, asked: &asked}, {settled: true, asked: &asked}} {
		done, err := awaitMergeBase(ctx, client, pr, "b1", time.Now(), slog.New(slog.DiscardHandler))
		if !done || !errors.Is(err, context.Canceled) {
			t.Errorf("forge answered %v, %v: done = %v, err = %v, want the job's cancellation", client.settled, client.err, done, err)
		}
	}
}
