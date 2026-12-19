// Package forge is the worker's view of a forge: the few calls a review
// needs before and after the runner does its work. Each connection gets
// its own Client, authenticated as that connection.
package forge

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/webhook"
)

// Clients builds a forge client per App and repository owner: a GitHub
// App's installation, and with it the token, is its owner's.
type Clients interface {
	For(ctx context.Context, in *configfile.Connection, repo string) (Client, error)
}

// OpenPullRequest is a pull request as the forge lists or returns it. It has
// the same shape that the webhook parser produces, so the poller can dispatch
// it as an event.
type OpenPullRequest struct {
	webhook.PullRequest
	DefaultBranch string
	// Additions, Deletions and ChangedFiles are the size of the pull
	// request's diff as the forge counts it, lines and files. They are all
	// zero when it was listed rather than read alone.
	Additions, Deletions, ChangedFiles int
}

// CanRecover checks the live pull request attributes required by machine
// recovery. A configured login is authoritative even when Forgejo represents
// the automation account as an ordinary user.
func (p OpenPullRequest) CanRecover(number int, grant *configfile.ReviewRecovery) bool {
	return p.Number == number && p.State == "open" && !p.Merged && !p.Draft && !p.Fork &&
		p.BaseRef == grant.BaseRef && strings.EqualFold(p.Author, grant.Author)
}

// Comment is a pull request comment as the forge holds it: a conversation
// comment, or an inline one on a diff line that can reply to another.
type Comment struct {
	ID int64
	// Number is the pull request the comment is on, 0 where whoever made
	// the value did not say. GitLab addresses a note under its merge
	// request alone.
	Number      int
	Author      string
	AuthorIsBot bool
	Body        string
	CreatedAt   time.Time
	Inline      bool
	Path        string
	Line        int
	// Outdated is whether a later push to the pull request changed the lines
	// that an inline comment was made on.
	Outdated bool
	// InReplyTo is the root inline comment this one replies to, 0 for a
	// root or a conversation comment.
	InReplyTo int64
	// ReactionsUp and ReactionsDown count the 👍 and 👎 on the comment.
	ReactionsUp, ReactionsDown int
}

// Issue is an issue of a repository, as a pull request's description links
// one it closes.
type Issue struct {
	Number int
	Title  string
	Body   string
	// URL is the issue's page in the forge's web UI.
	URL string
	// PullRequest is set when the number names a pull request, which the
	// forge files among its issues.
	PullRequest bool
}

// StackEntry is a pull request under another in the same stack on the forge.
type StackEntry struct {
	Number int
	// Merged says that it merged, and Open that it can still merge. One
	// that is neither was closed without merging.
	Merged, Open bool
}

// InlineComment is one finding attached to a line on the head side of the
// PR diff. The forge rejects lines the diff does not show, so callers anchor
// first.
type InlineComment struct {
	Path string
	// Line is the line the comment is on. With StartLine set, it is the last
	// line of a range that starts there.
	Line      int
	StartLine int
	Body      string
}

// StatusState is the outcome a commit status reports. A review that ran
// reports success whatever it found: a review informs, it does not block.
// StatusFailure is for a repository that asks for more, a confidence score
// its pull request did not reach. StatusError is for a review that reached
// no verdict: canceled, timed out, ended by an agent that never submitted a
// valid review, or left unscored where a score was asked for. That is not
// a finding to weigh, and a success reads as one. StatusPending
// stands from a review's start until its outcome replaces it.
type StatusState string

// States kritika reports.
const (
	StatusPending StatusState = "pending"
	StatusSuccess StatusState = "success"
	StatusFailure StatusState = "failure"
	StatusError   StatusState = "error"
)

// StatusContext is the commit status context kritika reports under.
const StatusContext = "Kritika / Review"

// MaxStatusDescription is the length, in characters, GitHub truncates a
// commit status description to.
const MaxStatusDescription = 140

// StatusDescription is s cut to MaxStatusDescription characters, the last
// an ellipsis when it had to be cut. It counts characters, not bytes, so it
// never splits one.
func StatusDescription(s string) string {
	if utf8.RuneCountInString(s) <= MaxStatusDescription {
		return s
	}
	return string([]rune(s)[:MaxStatusDescription-1]) + "…"
}

// Permission is a login's access level to a repository, in ascending order.
type Permission string

// Levels a forge grants a collaborator.
const (
	PermissionNone     Permission = "none"
	PermissionRead     Permission = "read"
	PermissionTriage   Permission = "triage"
	PermissionWrite    Permission = "write"
	PermissionMaintain Permission = "maintain"
	PermissionAdmin    Permission = "admin"
)

// Valid reports whether p is one of the known permission levels.
func (p Permission) Valid() bool {
	switch p {
	case PermissionNone, PermissionRead, PermissionTriage, PermissionWrite, PermissionMaintain, PermissionAdmin:
		return true
	}
	return false
}

// CommitInfo is what a commit says of itself: its subject, its parents, and
// the login of the account that authored it, "" where the forge knows none.
type CommitInfo struct {
	Subject string
	Parents []string
	Author  string
}

// FileChange is the whole new content of the file at Path.
type FileChange struct {
	Path    string
	Content []byte
}

// ErrCommitRefused is a commit known not to have been made: the forge
// refused it, or it was never asked for.
var ErrCommitRefused = errors.New("forge: the commit was refused")

// ErrFileTooLarge is FileAt refusing a file over tuning's Forge.MaxFileBytes.
var ErrFileTooLarge = errors.New("forge: file is over the size limit")

// ErrNotFound is the forge having no issue, pull request or comment of
// the number or id asked for, as when it was deleted.
var ErrNotFound = errors.New("forge: not found")

// ErrUnsupported is a call the forge has no API for, such as resolving a
// review thread on Forgejo. A caller whose work is best effort there
// treats it as a no-op rather than a failure.
var ErrUnsupported = errors.New("forge: not supported by this forge")

// Client is one connection's access to its forge.
type Client interface {
	// MergeBase asks the forge for the merge-base of pull request number, of
	// base (its base branch) and head (its head commit). It asks the same way
	// that the forge computes the pull request's diff: GitHub compares the
	// two, Forgejo reports the pull request's own.
	MergeBase(ctx context.Context, owner, repo string, number int, base, head string) (string, error)
	// MergeBaseSettled reports whether base, MergeBase's answer for pull
	// request number at head, is that head's. Forgejo and Gitea work a pull
	// request's merge base out in the background after a push, and answer
	// with the one from before the push until then. GitHub and GitLab
	// compute it for the head they are asked about, so it is always settled
	// there. false with no error says that base is not the head's merge
	// base, and an error that the forge could not tell.
	MergeBaseSettled(ctx context.Context, owner, repo string, number int, base, head string) (bool, error)
	// PullRequestDiff is pull request number's unified diff, from base,
	// its merge-base, to head. Forgejo diffs the pull request as it stands,
	// which is from its current merge base to its current head. A diff too
	// large to read whole is an error, never a truncated diff.
	PullRequestDiff(ctx context.Context, owner, repo string, number int, base, head string) (string, error)
	// CloneURL is the HTTPS clone URL of a repository on this forge.
	CloneURL(owner, repo string) string
	// GitToken is the credential a runner fetches repo, a name under the
	// client's account, with: a short-lived installation token on GitHub
	// that can only read repo. It reaches a pod that reads untrusted
	// content and runs commands an agent chose.
	GitToken(ctx context.Context, repo string) (string, error)
	// BranchTip returns the commit that a branch points at. An empty branch
	// means the repository's default branch, whose name is also returned. A
	// branch or repository that the forge does not have is an error wrapping
	// ErrNotFound.
	BranchTip(ctx context.Context, owner, repo, branch string) (sha, resolvedBranch string, err error)
	// CommitSubject returns the first line of commit sha's message.
	CommitSubject(ctx context.Context, owner, repo, sha string) (string, error)
	// FileAt returns the content of the file at path in commit ref. A path
	// that is not a file there is an error wrapping fs.ErrNotExist, and a
	// file over MaxFileBytes one wrapping ErrFileTooLarge.
	FileAt(ctx context.Context, owner, repo, ref, path string) ([]byte, error)
	// CommitFiles commits the new content of files as one commit on branch,
	// whose parent is parent, and returns the commit's SHA. It commits
	// nothing when the branch no longer points at parent. The commit's
	// message is message. A commit known not to have been made, as one the
	// forge refused on a branch that moved or one never asked for, is an
	// error wrapping ErrCommitRefused: any other error leaves unknown whether
	// the commit landed. A forge without the API returns ErrUnsupported.
	CommitFiles(ctx context.Context, owner, repo, branch, parent, message string, files []FileChange) (string, error)
	// Issue returns issue number of the repository. A number that names
	// none is an error wrapping ErrNotFound.
	Issue(ctx context.Context, owner, repo string, number int) (Issue, error)
	// StackBelow returns the pull requests under pull request number in
	// its stack, lowest first. It returns none for a pull request in no
	// stack or at the bottom of one, and on a forge that has no stacks.
	StackBelow(ctx context.Context, owner, repo string, number int) ([]StackEntry, error)

	// BotLogin is the login comments posted through this client carry, so
	// the sticky comment can be matched by author and marker together.
	BotLogin(ctx context.Context) (string, error)
	// FindComment returns the id of the first PR conversation comment by
	// login whose body contains marker, or 0 when there is none.
	FindComment(ctx context.Context, owner, repo string, number int, login, marker string) (int64, error)
	// CreateComment posts a PR conversation comment and returns its id.
	CreateComment(ctx context.Context, owner, repo string, number int, body string) (int64, error)
	// UpdateComment replaces the body of conversation comment id. An id
	// that names none, say one deleted since, is an error wrapping
	// ErrNotFound.
	UpdateComment(ctx context.Context, owner, repo string, id int64, body string) error
	// CreateReview posts a non-blocking review with inline comments pinned to
	// headSHA and returns each comment's id, in order, 0 where the forge did
	// not say. ids is nil when the review was not posted. When the review was
	// posted but CreateReview failed to read its comments back, it returns
	// ids, all 0, and the error.
	CreateReview(ctx context.Context, owner, repo string, number int, headSHA string, comments []InlineComment) (ids []int64, err error)
	// Approve posts an approving review of headSHA and reports whether it
	// posted one. It posts none where the bot's approval of that head
	// stands, nor where one of an older head stands and the forge still
	// counts it. The review has no body: the summary comment gives the
	// verdict behind it.
	Approve(ctx context.Context, owner, repo string, number int, headSHA string) (bool, error)
	// ChangesRequested reports whether a reviewer other than the bot
	// stands as requesting changes on the pull request.
	ChangesRequested(ctx context.Context, owner, repo string, number int) (bool, error)
	// DismissApprovals dismisses each of the bot's standing approvals of
	// the pull request with message, and returns how many it dismissed.
	DismissApprovals(ctx context.Context, owner, repo string, number int, message string) (int, error)
	// SetStatus sets the kritika commit status on sha.
	SetStatus(ctx context.Context, owner, repo, sha string, state StatusState, description string) error
	// FileURL links lines line through endLine (0 for line alone) of path
	// at sha in the forge's web UI.
	FileURL(owner, repo, sha, path string, line, endLine int) string
	// CommitURL links commit sha in the forge's web UI.
	CommitURL(owner, repo, sha string) string
	// ThreadURL links the thread of inline comment id on pull request
	// number in the forge's web UI.
	ThreadURL(owner, repo string, number int, id int64) string

	// GetComment fetches comment id on pull request number. inline selects
	// the review-comment namespace, which GitHub and Forgejo keep apart from
	// conversation comments. GitLab addresses a note under its merge request
	// alone, so the number is what finds one on a merge request since closed.
	GetComment(ctx context.Context, owner, repo string, number int, id int64, inline bool) (Comment, error)
	// ListConversation returns the PR's conversation comments, oldest first.
	// It and ListInline can stop short of the end of a pull request with
	// thousands.
	ListConversation(ctx context.Context, owner, repo string, number int) ([]Comment, error)
	// ListInline returns the PR's inline review comments, oldest first.
	ListInline(ctx context.Context, owner, repo string, number int) ([]Comment, error)
	// Permission is the login's access to the repository: admin, maintain,
	// write, triage, read or none.
	Permission(ctx context.Context, owner, repo, login string) (Permission, error)
	// ReplyInline posts a reply in inline comment to's thread and returns
	// its id, 0 when the forge does not say.
	ReplyInline(ctx context.Context, owner, repo string, number int, to Comment, body string) (int64, error)
	// React adds the bot's reaction, such as ReactionEyes, to a comment and
	// returns the reaction's id, which Unreact takes. Reacting again with
	// the same content returns the reaction already there.
	React(ctx context.Context, owner, repo string, to Comment, content string) (int64, error)
	// Unreact removes the bot's reaction id from a comment.
	Unreact(ctx context.Context, owner, repo string, from Comment, id int64) error
	// ReactToPullRequest adds the bot's reaction to the pull request itself
	// and returns the reaction's id, as React does for a comment.
	ReactToPullRequest(ctx context.Context, owner, repo string, number int, content string) (int64, error)
	// UnreactToPullRequest removes the bot's reaction id from the pull
	// request itself.
	UnreactToPullRequest(ctx context.Context, owner, repo string, number int, id int64) error
	// Reaction returns the id of the bot's reaction of content on a
	// comment, 0 when it has none.
	Reaction(ctx context.Context, owner, repo string, on Comment, content string) (int64, error)
	// PullRequestReaction returns the id of the bot's reaction of content
	// on the pull request itself, 0 when it has none.
	PullRequestReaction(ctx context.Context, owner, repo string, number int, content string) (int64, error)
	// ThreadResolved reads the state of the thread inline comment id opened.
	// Found is false when the thread no longer exists.
	ThreadResolved(ctx context.Context, owner, repo string, number int, id int64) (resolved, found bool, err error)
	// ThreadsResolved reads the state of every thread on a pull request in
	// one pass, under the id of the inline comment that opened it: whether
	// it stands resolved. A thread that no longer exists has no entry.
	ThreadsResolved(ctx context.Context, owner, repo string, number int) (map[int64]bool, error)

	// ResolveThread resolves the review thread that inline comment id opened,
	// when it is still open, and reports whether it did. With onlyOwn, a
	// thread that someone else wrote in is left open: it is a conversation,
	// left to its people unless one of them asked.
	ResolveThread(ctx context.Context, owner, repo string, number int, id int64, onlyOwn bool) (bool, error)
	// ListOpenPullRequests returns the open pull requests updated since a
	// time, most recently updated first. The zero time lists them all.
	ListOpenPullRequests(ctx context.Context, owner, repo string, since time.Time) ([]OpenPullRequest, error)
	// PullRequest returns one pull request as it stands, open or closed. A
	// missing one is an error wrapping ErrNotFound.
	PullRequest(ctx context.Context, owner, repo string, number int) (OpenPullRequest, error)
	// Commit returns what commit sha of owner/repo says of itself. A forge
	// without the API returns ErrUnsupported.
	Commit(ctx context.Context, owner, repo, sha string) (CommitInfo, error)
	// OpenPullRequestsFrom returns the numbers of the open pull requests
	// whose head is branch of owner/repo, as they stand. A forge without the
	// API returns ErrUnsupported.
	OpenPullRequestsFrom(ctx context.Context, owner, repo, branch string) ([]int, error)
}

// Reactions the bot leaves on a pull request it reviews and on a mention it
// answers: the 👀 while it works, then the 👍 once it answers or the 😕 when it
// fails to answer.
const (
	ReactionEyes   = "eyes"
	ReactionDone   = "+1"
	ReactionFailed = "confused"
)

// CanWrite reports whether a permission level allows pushing.
func CanWrite(permission Permission) bool {
	switch permission {
	case PermissionAdmin, PermissionMaintain, PermissionWrite:
		return true
	}
	return false
}
