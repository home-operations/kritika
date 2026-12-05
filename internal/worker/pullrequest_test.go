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
// asked about.
type settleForge struct {
	forge.Client
	settled bool
	err     error
	asked   *string
}

func (f settleForge) MergeBaseSettled(_ context.Context, _, _ string, _ int, base, _ string) (bool, error) {
	*f.asked = base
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
	}{
		{name: "a settled merge base lets the review go on", settled: true, left: time.Minute},
		{name: "a merge base that lags a push snoozes the review", left: time.Minute, wantDone: true, wantSnooze: w.MergeBaseSnooze},
		{name: "a snooze is no longer than the wait that is left", left: w.MergeBaseSnooze / 2, wantDone: true, wantSnooze: w.MergeBaseSnooze / 2},
		{name: "a forge that never catches up is taken at its word"},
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
			if tt.wantSnooze == 0 {
				if err != nil {
					t.Fatalf("err = %v, want none", err)
				}
				return
			}
			// The snooze is cut to the wait that is left as awaitMergeBase
			// reads the clock, a moment after the test did.
			snooze, snoozed := errors.AsType[*river.JobSnoozeError](err)
			if !snoozed || snooze.Duration > tt.wantSnooze || snooze.Duration < tt.wantSnooze-time.Second {
				t.Fatalf("err = %v, want a snooze of %s", err, tt.wantSnooze)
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
