package webapi

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/auth"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/tuning"
)

func (s *Server) getInstanceActivity(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	return s.serveActivity(ctx, w, readable(s.current.Get(), auth.PrincipalFrom(ctx)))
}

func (s *Server) getActivity(w http.ResponseWriter, r *http.Request, t *accountScope) error {
	return s.serveActivity(r.Context(), w, []*configfile.Account{t.account})
}

// serveActivity serves what last happened in accounts. Each is read under its
// own row-level security, and the lists are merged after.
func (s *Server) serveActivity(ctx context.Context, w http.ResponseWriter, accounts []*configfile.Account) error {
	items := tuning.Get().WebAPI.OverviewItems
	since := s.now().Add(-tuning.Get().WebAPI.OverviewWindow)
	out := Activity{Reviews: []RecentReview{}, IndexRuns: []RecentIndexRun{}, Findings: []RecentFinding{}, Pulls: []RecentPull{}}
	for _, account := range accounts {
		slug := account.Slug()
		if err := s.store.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
			reviews, err := store.RecentReviews(ctx, tx, items)
			if err != nil {
				return err
			}
			for _, v := range reviews {
				out.Reviews = append(out.Reviews, RecentReview{
					Account: slug, ID: v.ID, Pull: pullRef(v.PullRequest), Status: v.Status, Error: v.Error,
					Findings: severityCounts(v.Findings), FinishedAt: v.FinishedAt,
				})
			}
			runs, err := store.RecentIndexRuns(ctx, tx, items)
			if err != nil {
				return err
			}
			for _, x := range runs {
				out.IndexRuns = append(out.IndexRuns, RecentIndexRun{
					Account: slug, ID: x.ID, Repository: x.Repository, Mode: x.Mode, Status: x.Status, ChunkCount: x.ChunkCount,
					Error: x.Error, FinishedAt: x.FinishedAt,
				})
			}
			findings, err := store.RecentFindings(ctx, tx, since, items)
			if err != nil {
				return err
			}
			for _, f := range findings {
				out.Findings = append(out.Findings, RecentFinding{
					Account: slug, ID: f.ID, ReviewID: f.ReviewID, Pull: pullRef(f.PullRequest), Severity: f.Severity, Title: f.Title,
					Path: f.Path, FirstSeenAt: f.FirstSeenAt,
				})
			}
			pulls, err := store.RecentPulls(ctx, tx, items)
			if err != nil {
				return err
			}
			for _, p := range pulls {
				out.Pulls = append(out.Pulls, RecentPull{
					Account: slug, Pull: pullRef(p.PullRequest), Author: p.Author, Draft: p.Draft, OpenedAt: p.OpenedAt,
				})
			}
			return nil
		}); err != nil {
			return err
		}
	}
	out.Reviews = newest(out.Reviews, items, func(v RecentReview) time.Time { return v.FinishedAt })
	out.IndexRuns = newest(out.IndexRuns, items, func(x RecentIndexRun) time.Time { return x.FinishedAt })
	out.Findings = newest(out.Findings, items, func(f RecentFinding) time.Time { return f.FirstSeenAt })
	out.Pulls = newest(out.Pulls, items, func(p RecentPull) time.Time { return p.OpenedAt })
	writeJSON(w, http.StatusOK, out)
	return nil
}

// newest is the first limit of rows, the newest first. Rows of one time keep
// their order.
func newest[T any](rows []T, limit int, at func(T) time.Time) []T {
	slices.SortStableFunc(rows, func(a, b T) int { return at(b).Compare(at(a)) })
	return rows[:min(len(rows), limit)]
}

// listInstanceProblems serves the problems of every account that the caller
// can read. An admin is also told of the account entries that no connection
// serves, which are no account's to read.
func (s *Server) listInstanceProblems(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	file, p := s.current.Get(), auth.PrincipalFrom(ctx)
	out := []Problem{}
	if p.Admin {
		for _, a := range file.Unserved() {
			out = append(out, Problem{Account: a.Slug(), Kind: ProblemUnserved, Error: "no connection serves this account", Count: 1})
		}
	}
	for _, account := range readable(file, p) {
		problems, err := s.accountProblems(ctx, file, account)
		if err != nil {
			return err
		}
		out = append(out, problems...)
	}
	return s.serveProblems(w, out)
}

func (s *Server) listProblems(w http.ResponseWriter, r *http.Request, t *accountScope) error {
	problems, err := s.accountProblems(r.Context(), t.file, t.account)
	if err != nil {
		return err
	}
	return s.serveProblems(w, problems)
}

// serveProblems serves problems, the newest first. One of a configuration has
// no time: it stands now, until someone changes it, and so comes first.
func (s *Server) serveProblems(w http.ResponseWriter, problems []Problem) error {
	now := s.now()
	writeJSON(w, http.StatusOK, newest(problems, tuning.Get().WebAPI.DefaultLimit, func(p Problem) time.Time {
		if p.At == nil {
			return now
		}
		return *p.At
	}))
	return nil
}

// accountProblems is what kritika could not do for account within tuning's
// WebAPI.OverviewWindow, and what it could not take of its repositories'
// .kritika.yaml files.
func (s *Server) accountProblems(ctx context.Context, file *configfile.File, account *configfile.Account) ([]Problem, error) {
	values := tuning.Get().WebAPI
	since := s.now().Add(-values.OverviewWindow)
	var recorded []store.ProblemRow
	var unanswered []store.FailedFollowup
	var repos []store.RepoRow
	var files map[string]store.RepoFileRow
	if err := s.store.WithAccount(ctx, account.ID(), func(tx pgx.Tx) error {
		var err error
		if recorded, err = store.ListProblems(ctx, tx, since, values.DefaultLimit); err != nil {
			return err
		}
		if unanswered, err = store.FailedFollowups(ctx, tx, since, values.DefaultLimit); err != nil {
			return err
		}
		if repos, err = allRepos(ctx, tx); err != nil {
			return err
		}
		files, err = store.LastRepoFiles(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	slug, settings := account.Slug(), file.Settings(account)
	out := make([]Problem, 0, len(recorded)+len(unanswered))
	for _, row := range repos {
		if !row.Enabled || !file.Runs(account, row.RepoTraits) {
			continue
		}
		f, ok := files[row.ID]
		if !ok || f.Doc == nil {
			continue
		}
		if why := configProblem([]byte(*f.Doc), settings); why != "" {
			out = append(out, Problem{Account: slug, Kind: ProblemConfig, Error: why, Count: 1, Repository: row.FullName})
		}
	}
	for _, b := range recorded {
		p := Problem{Account: slug, Kind: b.Kind, Error: b.Error, Count: b.Count, At: &b.LastSeenAt, ReviewID: b.ReviewID}
		if b.PullRequest != nil {
			p.Pull = new(pullRef(*b.PullRequest))
		}
		out = append(out, p)
	}
	for _, f := range unanswered {
		out = append(out, Problem{
			Account: slug, Kind: ProblemFollowup, Error: f.Reason, Count: 1, At: &f.CreatedAt,
			Pull: new(pullRef(f.PullRequest)), CommentID: f.CommentID,
		})
	}
	return out, nil
}

// configProblem is why a review does not take the .kritika.yaml doc, or all of
// it, over the admin's settings, "" when it does.
func configProblem(doc []byte, settings configfile.Settings) string {
	m, err := repoconfig.Merge(doc, settings)
	if err != nil {
		return "the file is ignored: " + err.Error()
	}
	return strings.Join(m.Dropped, "; ")
}
