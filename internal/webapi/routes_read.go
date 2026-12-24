package webapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/home-operations/kritika/internal/auth"
	"github.com/home-operations/kritika/internal/config"
	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/tuning"
)

// registerReads mounts the read-only API.
func (s *Server) registerReads(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/me", s.handler(s.getMe))
	mux.HandleFunc("PUT /api/v1/me/settings", s.handler(s.putSettings))
	mux.HandleFunc("GET /api/v1/accounts", s.handler(s.listAccounts))
	mux.HandleFunc("GET /api/v1/pulls", s.handler(s.listInstancePulls))
	mux.HandleFunc("GET /api/v1/queue", s.handler(s.listInstanceQueue))
	mux.HandleFunc("GET /api/v1/activity", s.handler(s.getInstanceActivity))
	mux.HandleFunc("GET /api/v1/problems", s.handler(s.listInstanceProblems))
	mux.HandleFunc("GET /api/v1/analytics", s.handler(s.getInstanceAnalytics))
	mux.HandleFunc("GET /api/v1/usage", s.handler(s.getInstanceUsage))
	mux.HandleFunc("GET /api/v1/admin/accounts", s.admin(s.listAdminAccounts))
	mux.HandleFunc("GET /api/v1/admin/instance", s.admin(s.listInstanceSettings))
	mux.HandleFunc("GET /api/v1/admin/tools", s.admin(s.getToolUsage))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}", s.account(s.getAccount))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/repos", s.account(s.listRepos))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/repos/{owner}/{repo}", s.account(s.getRepo))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/repos/{owner}/{repo}/index", s.account(s.getIndex))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/repos/{owner}/{repo}/index/files", s.account(s.listIndexFiles))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/repos/{owner}/{repo}/index/chunks", s.account(s.listIndexChunks))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/index-runs", s.account(s.listIndexRuns))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/pulls", s.account(s.listPulls))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/pulls/{owner}/{repo}/{number}", s.account(s.getPull))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/findings", s.account(s.listFindings))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/findings/summary", s.account(s.summarizeFindings))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/findings/export", s.account(s.exportFindings))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/rules", s.account(s.listRules))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/followups", s.account(s.listFollowups))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/followups/{commentId}/transcript", s.account(s.getFollowupTranscript))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/reviews/{id}", s.account(s.getReview))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/reviews/{id}/diff", s.account(s.getReviewDiff))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/reviews/{id}/transcript", s.account(s.getReviewTranscript))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/reviews/{id}/raw", s.account(s.getReviewRaw))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/usage", s.account(s.getUsage))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/chatgpt/allowances", s.account(s.getChatGPTAllowances))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/analytics", s.account(s.getAnalytics))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/analytics/dependencies", s.account(s.getDependencyDrift))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/attention", s.account(s.getAttention))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/queue", s.account(s.listQueue))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/activity", s.account(s.getActivity))
	mux.HandleFunc("GET /api/v1/accounts/{forge}/{name}/problems", s.account(s.listProblems))
}

func toUser(a store.User) User {
	return User{ID: a.ID, DisplayName: a.DisplayName, Email: a.Email, AvatarURL: a.AvatarURL}
}

func (s *Server) getMe(w http.ResponseWriter, r *http.Request) error {
	p := auth.PrincipalFrom(r.Context())
	me := Me{
		User: toUser(p.User), Admin: p.Admin, Accounts: []string{}, AccountHosts: map[string]string{},
		Settings: UserSettings(p.User.Settings),
	}
	file := s.current.Get()
	for _, t := range readable(file, p) {
		me.Accounts = append(me.Accounts, t.Slug())
		if c := file.ConnectionFor(t); c != nil {
			me.AccountHosts[t.Slug()] = c.ForgeHosts()[0]
		}
	}
	writeJSON(w, http.StatusOK, me)
	return nil
}

// timeZoneName is the shape of an IANA zone name. Whether it names a zone
// is the browser's to say, which is what formats with it: the server's own
// zone database need not match the viewer's.
var timeZoneName = regexp.MustCompile(`^[A-Za-z0-9_+-]+(/[A-Za-z0-9_+-]+){0,2}$`)

// putSettings replaces the caller's own settings.
func (s *Server) putSettings(w http.ResponseWriter, r *http.Request) error {
	var req UserSettings
	if err := readBody(r, &req); err != nil {
		return err
	}
	switch {
	case req.TimeZone != "" && (len(req.TimeZone) > 64 || !timeZoneName.MatchString(req.TimeZone)):
		return errBadRequest(CodeBadRequest, "timeZone must be an IANA time zone name, or empty")
	case req.Clock != "" && req.Clock != "12" && req.Clock != "24":
		return errBadRequest(CodeBadRequest, `clock must be "12", "24" or empty`)
	case req.Theme != "" && req.Theme != "light" && req.Theme != "dark":
		return errBadRequest(CodeBadRequest, `theme must be "light", "dark" or empty`)
	}
	if err := s.store.SetUserSettings(r.Context(), auth.PrincipalFrom(r.Context()).User.ID, store.UserSettings(req)); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// readable lists the running accounts that p can read, in order.
func readable(file *configfile.File, p *auth.Principal) []*configfile.Account {
	var out []*configfile.Account
	for i := range file.Accounts {
		if p.CanRead(file.Accounts[i].ID()) {
			out = append(out, &file.Accounts[i])
		}
	}
	return out
}

func (s *Server) listAccounts(w http.ResponseWriter, r *http.Request) error {
	p := auth.PrincipalFrom(r.Context())
	file := s.current.Get()
	out := []AccountSummary{}
	for _, t := range readable(file, p) {
		sum, err := s.accountSummary(r.Context(), file, t)
		if err != nil {
			return err
		}
		out = append(out, sum)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) accountSummary(ctx context.Context, file *configfile.File, t *configfile.Account) (AccountSummary, error) {
	var stats store.AccountStats
	var attention store.Attention
	var polled *time.Time
	var webhooks map[string]store.WebhookDeliveries
	err := s.store.WithAccount(ctx, t.ID(), func(tx pgx.Tx) error {
		var err error
		stats, err = store.ReadAccountStats(ctx, tx, func(traits configfile.RepoTraits) bool { return file.Runs(t, traits) })
		if err != nil {
			return err
		}
		if attention, err = store.ReadAttention(ctx, tx); err != nil {
			return err
		}
		if polled, err = store.ReadLastPoll(ctx, tx); err != nil {
			return err
		}
		webhooks, err = store.ReadWebhookDeliveries(ctx, tx)
		return err
	})
	if err != nil {
		return AccountSummary{}, err
	}
	sum := AccountSummary{
		Slug: t.Slug(), Repositories: stats.Repositories,
		Reviews7d: stats.Reviews7d, Usage: monthUsage(stats.Month, file.Settings(t).Limits),
		Attention: attentionDTO(attention), LastPolledAt: polled,
		ChatGPTEnabled: len(file.ChatGPTProviders(t)) > 0,
	}
	if in := file.ConnectionFor(t); in != nil {
		sum.Connection = in.Name
		d := webhooks[in.ID()]
		sum.LastWebhookAt, sum.LastUnsignedWebhookAt = d.Verified, d.Unsigned
	}
	return sum, nil
}

func monthUsage(m store.MonthUsage, l configfile.Limits) MonthUsage {
	return MonthUsage{
		Tokens: m.Tokens, CostUSD: m.CostUSD, UnpricedCalls: m.UnpricedCalls, TokensPerMonth: l.TokensPerMonth,
		ReviewsToday: m.ReviewsToday, ReviewsPerDay: l.ReviewsPerDay,
		Reviews: m.Reviews, UnpricedReviews: m.UnpricedReviews, ReviewCostUSD: m.ReviewCostUSD,
		MedianReviewCostUSD: m.MedianReviewCostUSD,
	}
}

// listAdminAccounts lists every running account, and every entry of the
// instance spec no connection serves. It is reported as a missing route to
// anyone but an admin.
func (s *Server) listAdminAccounts(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	file := s.current.Get()
	out := []AdminAccount{}
	for i := range file.Accounts {
		sum, err := s.accountSummary(ctx, file, &file.Accounts[i])
		if err != nil {
			return err
		}
		out = append(out, AdminAccount{AccountSummary: sum, Live: true})
	}
	for _, a := range file.Unserved() {
		out = append(out, AdminAccount{Slug: a.Slug(), Conflict: "no connection serves this account"})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (s *Server) getAccount(w http.ResponseWriter, r *http.Request, t *accountScope) error {
	ctx := r.Context()
	var month store.MonthUsage
	var webhooks map[string]store.WebhookDeliveries
	var polled *time.Time
	if err := s.read(ctx, t, func(tx pgx.Tx) error {
		var err error
		if month, err = store.ReadMonthUsage(ctx, tx); err != nil {
			return err
		}
		if webhooks, err = store.ReadWebhookDeliveries(ctx, tx); err != nil {
			return err
		}
		polled, err = store.ReadLastPoll(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	settings := t.file.Settings(t.account)
	d := AccountDetail{
		Slug:   t.account.Slug(),
		Models: settings.Models, Limits: settings.Limits, Filters: settings.Filters,
		Usage: monthUsage(month, settings.Limits), LastPolledAt: polled,
	}
	if in := t.file.ConnectionFor(t.account); in != nil {
		d.Connection = connection(in)
		d.Connection.delivered(webhooks[in.ID()])
	}
	writeJSON(w, http.StatusOK, d)
	return nil
}

func connection(in *configfile.Connection) Connection {
	c := Connection{
		Name: in.Name, Forge: in.Forge, Accounts: in.Accounts, HookPath: "/hooks/" + in.Name,
		Credentials: CredentialsSet{WebhookSecret: in.WebhookSecretValue().Value() != ""},
	}
	if in.Forge == configfile.ForgeGitLab {
		c.Host = in.GitLab.Host
		c.Credentials.Token = in.GitLab.TokenValue().Value() != ""
		c.Credentials.RunnerToken = in.GitLab.RunnerTokenValue().Value() != ""
		return c
	}
	if in.Forge == configfile.ForgeGitea {
		c.Host = in.Gitea.Host
		c.Credentials.Token = in.Gitea.TokenValue().Value() != ""
		c.Credentials.RunnerToken = in.Gitea.RunnerTokenValue().Value() != ""
		return c
	}
	if in.Forge == configfile.ForgeForgejo {
		c.Host = in.Forgejo.Host
		c.Credentials.PrivateKey = in.Forgejo.PrivateKeyValue().Value() != ""
		c.Credentials.Audience = in.Forgejo.AudienceValue() != ""
		c.Credentials.RunnerAudience = in.Forgejo.RunnerAudienceValue() != ""
		return c
	}
	c.Credentials.ClientID, c.Credentials.PrivateKey = in.App.ClientIDValue() != "", in.App.PrivateKeyValue().Value() != ""
	return c
}

func (s *Server) listRepos(w http.ResponseWriter, r *http.Request, t *accountScope) error {
	page, err := parsePage(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	f := store.RepoFilter{Kind: store.RepoKind(q.Get("type")), Query: strings.TrimSpace(q.Get("q"))}
	if !f.Kind.Valid() {
		return errBadRequest(CodeBadRequest, "type must be forks, public, archived or unreachable")
	}
	ctx := r.Context()
	var rows []store.RepoRow
	var next *store.Cursor
	var queue indexQueue
	if err := s.read(ctx, t, func(tx pgx.Tx) error {
		if rows, next, err = store.ListRepos(ctx, tx, f, page); err != nil {
			return err
		}
		queue, err = readIndexQueue(ctx, tx, t)
		return err
	}); err != nil {
		return err
	}
	items := make([]Repository, len(rows))
	for i, row := range rows {
		items[i] = repository(row, t.file.Runs(t.account, row.RepoTraits))
		queue.apply(&items[i])
	}
	writeJSON(w, http.StatusOK, newPage(items, next))
	return nil
}

// repository is r as the API shows it: enabled when the App reaches it and
// it runs.
func repository(r store.RepoRow, on bool) Repository {
	out := Repository{
		ID: r.ID, FullName: r.FullName, Enabled: r.Enabled && on, Reached: r.Enabled, DefaultBranch: r.DefaultBranch,
		Archived: r.Archived, Fork: r.Fork, Visibility: r.Visibility, TurnedOn: r.TurnedOn,
		Index: IndexState{
			ActiveCommit: r.ActiveCommit, ActiveAt: r.ActiveAt, LastRunStatus: r.LastIndexStatus, LastRunAt: r.LastIndexAt,
			Truncated: r.IndexTruncated,
		},
	}
	if r.LastReview != nil {
		out.LastReview = &ReviewRef{ID: r.LastReview.ID, Status: r.LastReview.Status, CreatedAt: r.LastReview.CreatedAt}
	}
	return out
}

// findRepo resolves {owner}/{repo}.
func findRepo(ctx context.Context, tx pgx.Tx, r *http.Request) (store.RepoRow, error) {
	return lookupRepo(ctx, tx, r.PathValue("owner")+"/"+r.PathValue("repo"))
}

// lookupRepo resolves a repository of the account by its full name.
func lookupRepo(ctx context.Context, tx pgx.Tx, name string) (store.RepoRow, error) {
	row, err := store.FindRepo(ctx, tx, name)
	if errors.Is(err, store.ErrNotFound) {
		return row, errNotFound("repository")
	}
	return row, err
}

func (s *Server) getRepo(w http.ResponseWriter, r *http.Request, t *accountScope) error {
	ctx := r.Context()
	var row store.RepoRow
	var runs []store.IndexRunRow
	var file *store.RepoFileRow
	var queue indexQueue
	if err := s.read(ctx, t, func(tx pgx.Tx) error {
		var err error
		if row, err = findRepo(ctx, tx, r); err != nil {
			return err
		}
		if queue, err = readIndexQueue(ctx, tx, t); err != nil {
			return err
		}
		if runs, _, err = store.ListIndexRuns(ctx, tx, row.ID, store.Page{Limit: tuning.Get().WebAPI.RecentIndexRuns}); err != nil {
			return err
		}
		f, err := store.LastRepoFile(ctx, tx, row.ID)
		switch {
		case err == nil:
			file = &f
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	settings := t.file.Settings(t.account)
	d := RepoDetail{
		Repository: repository(row, t.file.Runs(t.account, row.RepoTraits)),
		Settings:   repoSettings(settings), Sources: t.file.Sources(t.account),
		RepoConfig: repoConfig(settings, file), IndexRuns: indexRuns(runs),
		IndexJobs: queue.jobs[row.ID],
	}
	queue.apply(&d.Repository)
	if d.IndexJobs == nil {
		d.IndexJobs = []IndexJob{}
	}
	writeJSON(w, http.StatusOK, d)
	return nil
}

// repoConfig applies the .kritika.yaml that a review read to the admin's
// configuration as it is now. It is nil when no review read one.
func repoConfig(settings configfile.Settings, row *store.RepoFileRow) *RepoConfig {
	if row == nil {
		return nil
	}
	var doc []byte
	if row.Doc != nil {
		doc = []byte(*row.Doc)
	}
	m, err := repoconfig.Merge(doc, settings)
	out := &RepoConfig{
		ReviewID: row.ReviewID, Commit: row.Commit, Found: row.Doc != nil, Settings: repoSettings(m.Settings),
		Dropped: m.Dropped, Filters: m.InRepoFilters,
	}
	if err != nil {
		out.Ignored = err.Error()
	}
	return out
}

// repoSettings is s as the API serves it. The slices that the dashboard reads
// are never null, and each skill scope's load is the one it applies.
func repoSettings(s configfile.Settings) RepoSettings {
	return RepoSettings{
		Enabled: s.Enabled, Models: s.Models, Filters: s.Filters,
		Ignore: s.Ignore, MaxAutoReviews: s.MaxAutoReviews,
		MaxDeltaFiles: s.Incremental.MaxDeltaFiles,
		Review:        s.Review, Confidence: s.Confidence, Skills: loadedScopes(s.Skills), Agent: s.Agent, Limits: s.Limits,
	}
}

func loadedScopes(s configfile.Skills) configfile.Skills {
	if len(s.Scope) == 0 {
		return s
	}
	scope := make(map[string]configfile.SkillScope, len(s.Scope))
	for name, sc := range s.Scope {
		sc.Load = new(sc.Loads())
		scope[name] = sc
	}
	s.Scope = scope
	return s
}

func indexRuns(rows []store.IndexRunRow) []IndexRun {
	out := make([]IndexRun, len(rows))
	for i, x := range rows {
		out[i] = IndexRun{
			ID: x.ID, Repository: x.Repository, CommitSHA: x.CommitSHA, BaseSHA: x.BaseSHA, EmbedModel: x.EmbedModel, Mode: x.Mode,
			Status: x.Status, Trigger: x.Trigger, ChunkCount: x.ChunkCount, Error: x.Error, CreatedAt: x.CreatedAt, FinishedAt: x.FinishedAt,
		}
	}
	return out
}

// repoFilter resolves ?repo=owner/name to a repository id, "" without one.
func repoFilter(ctx context.Context, tx pgx.Tx, r *http.Request) (string, error) {
	return repoID(ctx, tx, r.URL.Query().Get("repo"))
}

// repoID resolves a repository of the account by its full name to its id,
// "" for no name.
func repoID(ctx context.Context, tx pgx.Tx, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	row, err := lookupRepo(ctx, tx, name)
	return row.ID, err
}

// searchRepoFilter distinguishes an unknown search term from an unfiltered
// list, while keeping missing repository detail routes as 404s.
func searchRepoFilter(ctx context.Context, tx pgx.Tx, r *http.Request) (string, bool, error) {
	name := r.URL.Query().Get("repo")
	if name == "" {
		return "", true, nil
	}
	row, err := store.FindRepo(ctx, tx, name)
	if errors.Is(err, store.ErrNotFound) {
		return "", false, nil
	}
	return row.ID, err == nil, err
}

func (s *Server) listIndexRuns(w http.ResponseWriter, r *http.Request, t *accountScope) error {
	page, err := parsePage(r)
	if err != nil {
		return err
	}
	ctx := r.Context()
	var rows []store.IndexRunRow
	var next *store.Cursor
	if err := s.read(ctx, t, func(tx pgx.Tx) error {
		repoID, err := repoFilter(ctx, tx, r)
		if err != nil {
			return err
		}
		rows, next, err = store.ListIndexRuns(ctx, tx, repoID, page)
		return err
	}); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, newPage(indexRuns(rows), next))
	return nil
}

func (s *Server) listInstanceSettings(w http.ResponseWriter, r *http.Request) error {
	writeJSON(w, http.StatusOK, instanceSettings(s.current.Get(), s.env))
	return nil
}

// instanceSettings are the configuration that no account owns: this process's
// environment, then the connections, sign-in, and the instance defaults, each
// with where it comes from.
func instanceSettings(f *configfile.File, env []config.EnvVar) []InstanceSetting {
	out := []InstanceSetting{}
	add := func(section, key, value string, source configfile.Source) {
		out = append(out, InstanceSetting{Section: section, Key: key, Value: value, Source: source})
	}
	for _, e := range env {
		source := configfile.SourceDefault
		if e.Set {
			source = configfile.SourceEnv
		} else if e.File {
			source = configfile.SourceFile
		}
		section, key := "environment", e.Name
		if e.File {
			section, key = "file", e.Path
		}
		add(section, key, withoutCredentials(e.Value), source)
	}
	for _, in := range f.Connections {
		source := configfile.SourceFile
		add("apps", in.Name, strings.Join(in.Accounts, ", ")+", webhook /hooks/"+in.Name, source)
	}
	a := f.Auth
	authFrom := func(set bool) configfile.Source {
		switch {
		case set:
			return configfile.SourceFile
		}
		return configfile.SourceDefault
	}
	add("auth", "sessionTTL", a.SessionTTLOrDefault().String(), authFrom(a.SessionTTL > 0))
	add("auth", "autoSignIn", strconv.FormatBool(a.AutoSignInOrDefault()), authFrom(a.AutoSignIn != nil))
	admin, _, local := a.AdminUser()
	if !local {
		admin = "none"
	}
	add("auth", "admin", admin, authFrom(local))
	for _, s := range a.SignIns() {
		value := s.Label()
		if s.Issuer != "" {
			value += " at " + s.Issuer
		}
		if s.Host != "" {
			value += " at " + s.Host
		}
		if s.RoleMappingExpr == "" {
			value += ", no role mapping"
		}
		add("auth", string(s.Type()), value, authFrom(true))
	}
	layer := f.FileLayer()
	for _, name := range slices.Sorted(maps.Keys(layer.Providers)) {
		p := layer.Providers[name]
		value := string(p.Type)
		if p.BaseURL != "" {
			value += " at " + withoutCredentials(p.BaseURL)
		}
		add("providers", name, value, p.Source)
	}
	for _, m := range []struct {
		key string
		v   configfile.FileValue
	}{{"model", layer.Review}, {"fallback", layer.Fallback}} {
		if m.v.Value != "" {
			add("review", m.key, m.v.Value, m.v.Source)
		}
	}
	for _, d := range layer.Defaults {
		group, key, _ := strings.Cut(d.Key, ".")
		add(group, key, d.Value, d.Source)
	}
	if e := layer.Embedding; e != nil {
		add("embedding", e.Model, fmt.Sprintf("%d dimensions", e.Dims), e.Source)
	}
	return out
}

// withoutCredentials is s with the credentials of a URL it is removed: an
// endpoint can carry its password.
func withoutCredentials(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return s
	}
	u.User = nil
	return u.String() + " (credentials hidden)"
}
