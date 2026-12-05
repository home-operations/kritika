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

// settleForge answers MergeBaseSettled.
type settleForge struct {
	forge.Client
	settled bool
	err     error
}

func (f settleForge) MergeBaseSettled(context.Context, string, string, int, string) (bool, error) {
	return f.settled, f.err
}

func TestAwaitMergeBase(t *testing.T) {
	t.Parallel()
	down := errors.New("forge down")
	w := tuning.Get().Worker
	tests := []struct {
		name       string
		forge      settleForge
		queued     time.Duration
		wantDone   bool
		wantErr    error
		wantSnooze time.Duration
	}{
		{name: "a settled merge base lets the review go on", forge: settleForge{settled: true}, queued: time.Second},
		{name: "a merge base that lags a push snoozes the review", queued: time.Second, wantDone: true, wantSnooze: w.MergeBaseSnooze},
		{name: "a forge that never catches up is taken at its word", queued: w.MergeBaseWait},
		{name: "a forge that cannot say fails the attempt", forge: settleForge{err: down}, queued: time.Second, wantDone: true, wantErr: down},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			pr := &pullRequest{repository: "acme/widgets", number: 7, headSHA: "h"}
			done, err := awaitMergeBase(t.Context(), tt.forge, pr, time.Now().Add(-tt.queued), slog.New(slog.DiscardHandler))
			if done != tt.wantDone {
				t.Fatalf("done = %v (%v), want %v", done, err, tt.wantDone)
			}
			snooze, snoozed := errors.AsType[*river.JobSnoozeError](err)
			switch {
			case tt.wantSnooze != 0:
				if !snoozed || snooze.Duration != tt.wantSnooze {
					t.Fatalf("err = %v, want a snooze of %s", err, tt.wantSnooze)
				}
			case !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil):
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}
