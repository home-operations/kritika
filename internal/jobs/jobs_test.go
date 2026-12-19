package jobs

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/home-operations/kritika/internal/tuning"
	"github.com/riverqueue/river"
)

// uniqueFields returns the river:"unique" struct tag value for every field of
// v's type that carries one, keyed by field name. It mirrors, at the level a
// unit test can reach, what river's insert_opts.go hashes for ByArgs
// uniqueness: only tagged fields and nothing else.
func uniqueFields(v any) map[string]bool {
	out := make(map[string]bool)
	for f := range reflect.TypeOf(v).Fields() {
		if _, ok := f.Tag.Lookup("river"); ok {
			out[f.Name] = true
		}
	}
	return out
}

func TestReviewArgsUniqueTags(t *testing.T) {
	got := uniqueFields(ReviewArgs{})
	want := map[string]bool{"AccountID": true, "RepositoryID": true, "Number": true, "HeadSHA": true, "Request": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("river:\"unique\" fields = %v, want %v", got, want)
	}
}

func TestThreadArgsUniqueTags(t *testing.T) {
	got := uniqueFields(ThreadArgs{})
	want := map[string]bool{"CommentID": true, "Resolved": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("river:\"unique\" fields = %v, want %v", got, want)
	}
	if opts := (ThreadArgs{}).InsertOpts(); !reflect.DeepEqual(opts.UniqueOpts.ByState, LiveStates) {
		t.Fatalf("ByState = %v, want the live states", opts.UniqueOpts.ByState)
	}
}

// TestJobArgs pins each job's kind, queue and ByArgs uniqueness, and
// whether "request" is in the JSON that River hashes. A non-manual review
// (Request left empty) must serialize with no "request" key at all, not an
// empty string. Otherwise it perturbs the hash relative to jobs enqueued
// before the field existed. A manual re-run must carry it. Otherwise two
// re-runs of the same head collide.
func TestJobArgs(t *testing.T) {
	recovery := ReviewArgs{Trigger: TriggerRecovery, Request: TriggerRecovery}
	tests := []struct {
		name        string
		args        river.JobArgs
		wantKind    string
		wantQueue   string
		wantRequest bool
		wantCatchUp bool
	}{
		{name: "review", args: ReviewArgs{AccountID: "t", RepositoryID: "r", Number: 1, HeadSHA: "abc", Trigger: "push"},
			wantKind: "review", wantQueue: QueueReview},
		{name: "prepare", args: PrepareArgs{ReviewID: "review"}, wantKind: QueuePrepare, wantQueue: QueuePrepare},
		{name: "publish", args: PublishArgs{ReviewID: "review"}, wantKind: QueuePublish, wantQueue: QueuePublish},
		{name: "recover review", args: recovery, wantKind: QueueReview, wantQueue: QueueRecovery, wantRequest: true},
		{name: "prepare recovery", args: PrepareArgs{ReviewArgs: recovery, ReviewID: "review"},
			wantKind: QueuePrepare, wantQueue: QueueRecovery, wantRequest: true},
		{name: "publish recovery", args: PublishArgs{ReviewArgs: recovery, ReviewID: "review"},
			wantKind: QueuePublish, wantQueue: QueueRecovery, wantRequest: true},
		{name: "manual review", args: ReviewArgs{AccountID: "t", RepositoryID: "r", Number: 1, HeadSHA: "abc", Trigger: TriggerManual,
			Request: "11111111-1111-1111-1111-111111111111"}, wantKind: "review", wantQueue: QueueReview, wantRequest: true},
		{name: "follow-up", args: FollowUpArgs{AccountID: "t", RepositoryID: "r", Number: 1, CommentID: 7},
			wantKind: "followup", wantQueue: QueueFollowUp},
		{name: "thread", args: ThreadArgs{AccountID: "t", RepositoryID: "r", Number: 1, CommentID: 7, Resolved: true, Sender: "devin"},
			wantKind: "thread", wantQueue: QueueThread},
		{name: "index", args: IndexArgs{AccountID: "t", RepositoryID: "r", Trigger: TriggerPush},
			wantKind: "index", wantQueue: QueueIndexUpdate},
		{name: "index catch-up", args: IndexArgs{AccountID: "t", RepositoryID: "r", Trigger: TriggerPush, CatchUp: "run"},
			wantKind: "index", wantQueue: QueueIndexUpdate, wantCatchUp: true},
		{name: "index onboarding", args: IndexArgs{AccountID: "t", RepositoryID: "r", Trigger: TriggerOnboard},
			wantKind: "index", wantQueue: QueueIndex},
		{name: "index forced rebuild", args: IndexArgs{AccountID: "t", RepositoryID: "r", Trigger: TriggerReindex, Full: true},
			wantKind: "index", wantQueue: QueueIndex},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.args.Kind(); got != tt.wantKind {
				t.Fatalf("Kind() = %q, want %q", got, tt.wantKind)
			}
			opts := tt.args.(river.JobArgsWithInsertOpts).InsertOpts()
			if opts.Queue != tt.wantQueue || !opts.UniqueOpts.ByArgs {
				t.Fatalf("InsertOpts() = %+v, want queue %q unique by args", opts, tt.wantQueue)
			}
			data, err := json.Marshal(tt.args)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			var m map[string]any
			if err := json.Unmarshal(data, &m); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			if _, ok := m["request"]; ok != tt.wantRequest {
				t.Fatalf("json = %s, want a %q key: %v", data, "request", tt.wantRequest)
			}
			if _, ok := m["catch_up"]; ok != tt.wantCatchUp {
				t.Fatalf("json = %s, want a %q key: %v", data, "catch_up", tt.wantCatchUp)
			}
		})
	}
}

func TestLabelChange(t *testing.T) {
	tests := []struct {
		trigger string
		want    bool
	}{
		{trigger: "labeled", want: true},
		{trigger: "unlabeled", want: true},
		{trigger: "opened"},
		{trigger: "synchronize"},
		{trigger: "poll"},
		{trigger: TriggerManual},
		{trigger: ""},
	}
	for _, tt := range tests {
		t.Run(tt.trigger, func(t *testing.T) {
			if got := LabelChange(tt.trigger); got != tt.want {
				t.Fatalf("LabelChange(%q) = %v, want %v", tt.trigger, got, tt.want)
			}
		})
	}
}

// TestIndexArgsUniqueTags pins the key that an index job is unique on. The
// key holds the repository, not the commit, so a burst of pushes is one job.
// It also holds Full, so a forced rebuild is never folded into an update.
// CatchUp keeps the rebuild's follow-up distinct from pushes that can publish
// before it.
func TestIndexArgsUniqueTags(t *testing.T) {
	got := uniqueFields(IndexArgs{})
	want := map[string]bool{"RepositoryID": true, "Full": true, "CatchUp": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("river:\"unique\" fields = %v, want %v", got, want)
	}
}

// TestReviewAttempts pins that the review, follow-up and thread jobs bound
// their tries rather than taking River's default.
func TestReviewAttempts(t *testing.T) {
	for kind, opts := range map[string]river.InsertOpts{
		"review": ReviewArgs{}.InsertOpts(), "followup": FollowUpArgs{}.InsertOpts(), "thread": ThreadArgs{}.InsertOpts(),
	} {
		if opts.MaxAttempts != tuning.Get().Jobs.ReviewAttempts {
			t.Fatalf("%s: MaxAttempts = %d, want %d", kind, opts.MaxAttempts, tuning.Get().Jobs.ReviewAttempts)
		}
	}
}

// TestIndexArgsPriorities pins that updates run before forced rebuilds and
// both before onboarding, and that every index job is retried a few times.
func TestIndexArgsPriorities(t *testing.T) {
	priority := map[string]int{}
	for _, trigger := range []string{TriggerPush, TriggerReindex, TriggerOnboard} {
		opts := IndexArgs{Trigger: trigger}.InsertOpts()
		if opts.MaxAttempts != tuning.Get().Jobs.IndexAttempts {
			t.Fatalf("%s: MaxAttempts = %d, want %d", trigger, opts.MaxAttempts, tuning.Get().Jobs.IndexAttempts)
		}
		priority[trigger] = opts.Priority
	}
	if priority[TriggerPush] >= priority[TriggerReindex] || priority[TriggerReindex] >= priority[TriggerOnboard] {
		t.Fatalf("priorities = %v, want push before reindex before onboard (lower runs first)", priority)
	}
}

// TestAttemptsFollowTuning: a job's tries are tuning's as the process has
// them when it is inserted.
func TestAttemptsFollowTuning(t *testing.T) {
	tuning.Override(t, func(v *tuning.Values) { v.Jobs.ReviewAttempts, v.Jobs.IndexAttempts = 2, 5 })
	if got := (ReviewArgs{}).InsertOpts().MaxAttempts; got != 2 {
		t.Errorf("review MaxAttempts = %d, want 2", got)
	}
	if got := (IndexArgs{Trigger: TriggerPush}).InsertOpts().MaxAttempts; got != 5 {
		t.Errorf("index MaxAttempts = %d, want 5", got)
	}
}
