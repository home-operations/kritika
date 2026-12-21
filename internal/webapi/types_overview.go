package webapi

import (
	"time"

	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/store"
)

// Activity is what last happened in one account, or in every account that the
// caller can read, each list the newest first and cut to tuning's
// WebAPI.OverviewItems.
type Activity struct {
	Reviews   []RecentReview   `json:"reviews"`
	IndexRuns []RecentIndexRun `json:"indexRuns"`
	Findings  []RecentFinding  `json:"findings"`
	Pulls     []RecentPull     `json:"pulls"`
}

// RecentReview is a review that ended, and how.
type RecentReview struct {
	Account    string             `json:"account"`
	ID         string             `json:"id"`
	Pull       PullRef            `json:"pull"`
	Status     store.ReviewStatus `json:"status"`
	Error      string             `json:"error"`
	Findings   SeverityCounts     `json:"findings"`
	FinishedAt time.Time          `json:"finishedAt"`
}

// RecentIndexRun is an index run that completed or failed.
type RecentIndexRun struct {
	Account    string               `json:"account"`
	ID         string               `json:"id"`
	Repository string               `json:"repository"`
	Mode       string               `json:"mode"`
	Status     store.IndexRunStatus `json:"status"`
	ChunkCount int                  `json:"chunkCount"`
	Error      string               `json:"error"`
	FinishedAt time.Time            `json:"finishedAt"`
}

// RecentFinding is an open finding by when it was first reported. ReviewID is
// the latest review that reported it.
type RecentFinding struct {
	Account     string          `json:"account"`
	ID          string          `json:"id"`
	ReviewID    string          `json:"reviewId"`
	Pull        PullRef         `json:"pull"`
	Severity    review.Severity `json:"severity"`
	Title       string          `json:"title"`
	Path        string          `json:"path"`
	FirstSeenAt time.Time       `json:"firstSeenAt"`
}

// RecentPull is an open pull request by when it was opened.
type RecentPull struct {
	Account  string    `json:"account"`
	Pull     PullRef   `json:"pull"`
	Author   string    `json:"author"`
	Draft    bool      `json:"draft"`
	OpenedAt time.Time `json:"openedAt"`
}

// Kinds of Problem beside the store's recorded ones: a comment left
// unanswered, a .kritika.yaml that was ignored or lost values, and an account
// entry that no connection serves.
const (
	ProblemFollowup store.ProblemKind = "followup"
	ProblemConfig   store.ProblemKind = "config"
	ProblemUnserved store.ProblemKind = "unserved"
)

// Problem is something kritika could not do, or a configuration it could not
// take. Which of Pull, ReviewID, CommentID and Repository it has says where to
// look, and an account's own has none. Count is how often it happened. At is
// null for a configuration, which stands until someone changes it.
type Problem struct {
	Account    string            `json:"account"`
	Kind       store.ProblemKind `json:"kind"`
	Error      string            `json:"error"`
	Count      int64             `json:"count"`
	At         *time.Time        `json:"at"`
	Repository string            `json:"repository,omitzero"`
	Pull       *PullRef          `json:"pull,omitzero"`
	ReviewID   string            `json:"reviewId,omitzero"`
	CommentID  int64             `json:"commentId,omitzero"`
}
