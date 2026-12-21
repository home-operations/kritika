package webapi

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/tuning"
)

// listRules serves the rules, review instructions and context files that the
// account's running repositories read: the configuration's, and each
// repository's own from its .kritika.yaml as its last review read it. It
// serves a written rule with the findings that cite it.
func (s *Server) listRules(w http.ResponseWriter, r *http.Request, t *accountScope) error {
	rules, err := s.accountRules(r.Context(), t, "")
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, rules)
	return nil
}

// accountRules is what listRules serves, of the repository named repo
// alone unless it is "".
func (s *Server) accountRules(ctx context.Context, t *accountScope, repo string) ([]Rule, error) {
	var repos []store.RepoRow
	var files map[string]store.RepoFileRow
	var cited []store.RuleCitation
	if err := s.read(ctx, t, func(tx pgx.Tx) error {
		var err error
		if repos, err = allRepos(ctx, tx); err != nil {
			return err
		}
		if files, err = store.LastRepoFiles(ctx, tx); err != nil {
			return err
		}
		cited, err = store.RuleCitations(ctx, tx)
		return err
	}); err != nil {
		return nil, err
	}
	in := make([]repoRules, 0, len(repos))
	found := repo == ""
	for _, row := range repos {
		if repo != "" && !strings.EqualFold(row.FullName, repo) {
			continue
		}
		found = true
		if !row.Enabled || !t.file.Runs(t.account, row.RepoTraits) {
			continue
		}
		rr := repoRules{name: row.FullName, settings: t.file.Settings(t.account), sources: t.file.Sources(t.account)}
		if f, ok := files[row.ID]; ok && f.Doc != nil {
			rr.doc = []byte(*f.Doc)
		}
		in = append(in, rr)
	}
	if !found {
		return nil, errNotFound("repository")
	}
	return countCitations(collectRules(in), cited), nil
}

// allRepos reads every repository of the account, a page of tuning's
// WebAPI.RulesRepoPage at a time.
func allRepos(ctx context.Context, tx pgx.Tx) ([]store.RepoRow, error) {
	var repos []store.RepoRow
	page := store.Page{Limit: tuning.Get().WebAPI.RulesRepoPage}
	for {
		rows, next, err := store.ListRepos(ctx, tx, store.RepoFilter{}, page)
		if err != nil {
			return nil, err
		}
		repos = append(repos, rows...)
		if next == nil {
			return repos, nil
		}
		page.After = *next
	}
}

// countCitations adds to each written rule the findings of its
// repositories that cite its id.
func countCitations(rules []Rule, cited []store.RuleCitation) []Rule {
	for i, r := range rules {
		if r.Kind != RuleWritten {
			continue
		}
		for _, c := range cited {
			if c.Rule == r.ID && slices.Contains(r.Repositories, c.Repository) {
				rules[i].Findings += c.Findings
				rules[i].Addressed += c.Addressed
				rules[i].Dismissed += c.Dismissed
				rules[i].Downvoted += c.Downvoted
			}
		}
	}
	return rules
}

// repoRules is what one repository's rules come from.
type repoRules struct {
	name     string
	settings configfile.Settings
	sources  map[string]configfile.Source
	// doc is the .kritika.yaml its last review read, nil for none.
	doc []byte
}

// collectRules lists each rule once, with every repository that reads it,
// ordered by kind, path or id, and source. A .kritika.yaml that does not
// parse adds nothing, as a review ignores it.
func collectRules(repos []repoRules) []Rule {
	byKey := map[string]*Rule{}
	add := func(r Rule, repo string) {
		parts := []string{string(r.Kind), r.ID, r.Text, r.Path, r.Description, strings.Join(r.Paths, "\x00"), whenKey(r.When), string(r.Source)}
		key := strings.Join(parts, "\x01")
		if got, ok := byKey[key]; ok {
			got.Repositories = append(got.Repositories, repo)
			return
		}
		r.Repositories = []string{repo}
		byKey[key] = &r
	}
	for _, rr := range repos {
		own := rr.settings.Review
		contextFrom := RuleSource(rr.sources["context"])
		for _, c := range own.Context {
			add(Rule{Kind: RuleContext, Path: c.Path, Description: c.Description, Paths: c.Paths, Source: contextFrom}, rr.name)
		}
		for _, w := range own.Rules {
			add(Rule{
				Kind: RuleWritten, ID: w.ID, Text: w.Rule, Path: w.File, Paths: w.Paths, When: w.When, Source: RuleSource(configfile.SourceDefaults),
			}, rr.name)
		}
		if rr.doc == nil {
			continue
		}
		m, err := repoconfig.Merge(rr.doc, rr.settings)
		if err != nil {
			continue
		}
		for _, c := range m.Review.Context {
			if !slices.ContainsFunc(own.Context, func(o configfile.ContextFile) bool { return o.Path == c.Path }) {
				add(Rule{Kind: RuleContext, Path: c.Path, Description: c.Description, Paths: c.Paths, Source: RuleFromRepository}, rr.name)
			}
		}
		for _, w := range m.Review.Rules[len(own.Rules):] {
			add(Rule{
				Kind: RuleWritten, ID: w.ID, Text: w.Rule, Path: w.File, Paths: w.Paths, When: w.When, Source: RuleFromRepository,
			}, rr.name)
		}
	}
	out := make([]Rule, 0, len(byKey))
	for _, r := range byKey {
		slices.Sort(r.Repositories)
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b Rule) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Path, b.Path), cmp.Compare(a.ID, b.ID), cmp.Compare(a.Source, b.Source),
			cmp.Compare(a.Description, b.Description), cmp.Compare(a.Text, b.Text))
	})
	return out
}

// whenKey is a rule's conditions as one string, for telling rows apart.
func whenKey(when []configfile.When) string {
	parts := make([]string, 0, 2*len(when))
	for _, w := range when {
		parts = append(parts, w.Name, w.Expr)
	}
	return strings.Join(parts, "\x00")
}
