package webapi

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/riverqueue/river/rivertype"

	"github.com/home-operations/kritika/internal/configfile"
	"github.com/home-operations/kritika/internal/model"
	"github.com/home-operations/kritika/internal/repoconfig"
	"github.com/home-operations/kritika/internal/review"
	"github.com/home-operations/kritika/internal/store"
	"github.com/home-operations/kritika/internal/transcript"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden.json")

var (
	t0 = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	t1 = t0.Add(90 * time.Second)
)

var goldenReview = Review{
	ID: "rev-1", Status: store.ReviewCompleted, Trigger: "push", Scope: review.ScopeIncremental,
	Model: "acme/large", HeadSHA: "abc123", CostUSD: 0.42, Tokens: TokenCounts{Input: 1000, Output: 200}, DurationMs: new(int64(90000)),
	CreatedAt: t0, FinishedAt: &t1, SkipReason: string(repoconfig.SkipFiltered), Error: "",
	Confidence: &Confidence{Score: 3, Threshold: 5, Reason: "The unchecked error stands.", Risk: review.RiskMedium, Model: "acme/judge"},
}

var goldenJob = Job{
	ID: 42, Kind: "review", State: rivertype.JobStateRetryable, Attempt: 2, MaxAttempts: 5, CreatedAt: t0, ScheduledAt: t1,
	AttemptedAt: &t0, FinalizedAt: nil, LastError: "github: list files: context deadline exceeded", Cause: CauseForgeUnavailable,
	Args: JobArgs{Repository: "alpha/one", Number: 7, Head: "abc123", Trigger: "push", CommentID: 0},
}

var goldenPullRef = PullRef{Repository: "alpha/one", Number: 7, Title: "Add widgets", URL: "https://git.example/alpha/one/pulls/7"}

var goldenSummary = AccountSummary{
	Slug: "github/alpha", Connection: "alpha-bot", Repositories: 3, Reviews7d: 9,
	Usage: MonthUsage{
		Tokens: 5000, CostUSD: 1.5, TokensPerMonth: 1000000, ReviewsToday: 2, ReviewsPerDay: 50,
		Reviews: 12, ReviewCostUSD: 1.2, MedianReviewCostUSD: new(0.08),
	},
	Attention: Attention{Failed: 1, P0: 2}, LastWebhookAt: &t0, LastPolledAt: &t1,
}

var goldenRepo = Repository{
	ID: "repo-1", FullName: "alpha/one", Enabled: true, Reached: true, DefaultBranch: "main", Visibility: "private",
	Index:      IndexState{ActiveCommit: "def456", ActiveAt: &t0, LastRunStatus: store.IndexCompleted, LastRunAt: &t1},
	LastReview: &ReviewRef{ID: "rev-1", Status: store.ReviewCompleted, CreatedAt: t0},
}

var goldenRepoSettings = RepoSettings{
	Enabled: true, Models: configfile.Models{
		Review: "openrouter/acme-large", Effort: "high",
		Routes: []configfile.ModelRoute{{Name: "deep", Model: "openrouter/acme-xl", Effort: new(model.EffortMax), When: []configfile.Filter{
			{Name: "migrations", Paths: []string{"db/migrations/**"}}, {Expr: "pr.lines > 800"},
		}}},
	}, Filters: configfile.Filters{
		Include: []configfile.Filter{{Expr: `pr.author.startsWith("renovate")`}, {Name: "wanted", Expr: `pr.labels.exists(l, l.name == "needs-review")`}},
		Exclude: []configfile.Filter{{Name: "drafts", Expr: "pr.draft"}},
	},
	Ignore: []string{"vendor/**"}, MaxDeltaFiles: 40,
	Confidence: configfile.Confidence{
		Model: "openrouter/acme-judge", Fallback: "openrouter/acme-judge-small", Effort: "low", Threshold: 5,
		Instructions: "Image bumps are low.",
	},
	Review: configfile.Review{
		RequireSuggestedFix: true,
		Templates:           configfile.ReviewTemplates{Summary: "docs/summary.tmpl"}, InlineComments: true, Dashboard: true,
		ApproveFindings: review.SeverityP2, ApproveRisk: review.RiskLow,
		Context: []configfile.ContextFile{{Path: "db/schema.sql", Description: "the schema", Paths: []string{"**/*.sql"}}},
	},
	Agent: configfile.AgentSettings{
		MaxSteps: 60, MaxToolOutputBytes: 32768, MaxTokens: 4000000, MaxPromptTokens: 24000, MaxParts: 8, Timeout: 20 * time.Minute,
		CommandTimeout: 30 * time.Second, MaxFetches: 8,
	},
	Limits: configfile.Limits{},
	Skills: configfile.Skills{
		Paths: []string{".agents/skills", ".claude/skills"},
		Scope: map[string]configfile.SkillScope{"review-renovate-pr": {When: []configfile.When{{Expr: `pr.headRef.startsWith("renovate/")`}}, Load: new(true)}},
	},
}

var goldenIndexRun = IndexRun{
	ID: "ix-1", Repository: "alpha/one", CommitSHA: "def456", BaseSHA: "", EmbedModel: "embed", Mode: "full",
	Status: store.IndexCompleted, Trigger: "push", ChunkCount: 12, Error: "", CreatedAt: t0, FinishedAt: &t1,
}

var goldenPull = Pull{
	Repository: "alpha/one", Number: 7, Title: "Add widgets", Author: "ada", State: "open", Draft: false, Merged: false,
	HeadSHA: "abc123", HeadRef: "widgets", BaseRef: "main", URL: "https://git.example/alpha/one/pulls/7", OpenedAt: &t0,
	UpdatedAt: t1, Labels: []Label{{Name: "bug", Color: "ff0000"}},
	LastReview: &ReviewBrief{
		ID: "rev-1", Status: store.ReviewCompleted, Scope: review.ScopeFull,
		Findings: SeverityCounts{P0: 1, P1: 2, P2: 3}, CreatedAt: t0,
	},
	ReviewCount: 2, CostUSD: 0.84,
}

var goldenFollowup = Followup{
	ID: "fu-1", CommentID: 99, Repository: "alpha/one", Number: 7, PullURL: goldenPullRef.URL, Author: "bob", Inline: true, Path: "a.go", Line: 4,
	Status: store.FollowupAnswered, Reason: "", ReplyCommentID: new(int64(100)), Model: "acme/large", CreatedAt: t0,
}

var goldenTools = []ToolDef{{Name: "grep", Description: "search", InputSchema: json.RawMessage(`{"type":"object"}`)}}

// goldens is one populated instance of every DTO, by golden file name.
var goldens = map[string]any{
	"page": Page[Repository]{Items: []Repository{goldenRepo}, NextCursor: new("opaque")},
	"me": Me{
		User:  User{ID: "acct-1", DisplayName: "Ada", Email: "ada@example.com", AvatarURL: "https://img.example/a.png"},
		Admin: true, Accounts: []string{"github/alpha"}, AccountHosts: map[string]string{"github/alpha": "github.com"},
		Settings: UserSettings{TimeZone: "Europe/Amsterdam", Clock: "24", Theme: "dark"},
	},
	"account_summary": goldenSummary,
	"admin_account":   AdminAccount{AccountSummary: goldenSummary, Live: false, Conflict: "no connection serves this account"},
	"admin_user": AdminUser{
		User:    User{ID: "u-1", DisplayName: "Ada Lovelace", Email: "ada@example.com", AvatarURL: "https://img.example/a.png"},
		SignIns: []UserSignIn{{Provider: "github", Login: "ada"}},
		Access:  &UserAccess{Accounts: []string{"github/alpha"}}, Sessions: 2, FirstSeenAt: t0, LastSignInAt: &t1,
	},
	"api_token": APIToken{
		ID: "tok-1", Name: "laptop agent", Owner: &User{ID: "u-1", DisplayName: "Ada Lovelace", Email: "ada@example.com"},
		Accounts: []string{"github/alpha"}, Status: TokenActive, CreatedAt: t0, ExpiresAt: &t1, LastUsedAt: &t1,
	},
	"created_token": CreatedToken{
		APIToken: APIToken{ID: "tok-2", Name: "ci", AllAccounts: true, Accounts: []string{}, Status: TokenActive, CreatedAt: t0},
		Token:    "kritika_example",
	},
	"account_detail": AccountDetail{
		Slug: "github/alpha",
		Connection: Connection{
			Name: "alpha-bot", Forge: configfile.ForgeGitHub, Accounts: []string{"alpha"},
			Credentials: CredentialsSet{ClientID: true, PrivateKey: true, WebhookSecret: true},
			HookPath:    "/hooks/alpha-bot", LastWebhookAt: &t0,
		},
		Models: configfile.Models{Review: "openrouter/acme-large", Fallback: "openrouter/acme-small", Effort: "high"},
		Limits: configfile.Limits{ReviewsPerDay: 50, TokensPerMonth: 1000000}, Filters: configfile.Filters{Include: []configfile.Filter{}, Exclude: []configfile.Filter{{Name: "drafts", Expr: "pr.draft"}}},
		Usage: goldenSummary.Usage, LastPolledAt: &t1,
	},
	"repository":       goldenRepo,
	"instance_setting": InstanceSetting{Section: "connections", Key: "alpha-bot", Value: "alpha, webhook /hooks/alpha-bot", Source: configfile.SourceFile},
	"repo_detail": RepoDetail{
		Repository: goldenRepo,
		Settings:   goldenRepoSettings,
		Sources: map[string]configfile.Source{
			"trigger.exclude": configfile.SourceDefaults, "review.model": configfile.SourceDefaults, "trigger.limit": configfile.SourceDefault,
			"limits": configfile.SourceAccount,
		},
		RepoConfig: &RepoConfig{
			ReviewID: "rev-1", Commit: "def456", Found: true,
			Settings: func() RepoSettings {
				s := goldenRepoSettings
				s.Models.Review, s.Models.Routes = "openrouter/acme-small", nil
				return s
			}(),
			Filters: configfile.Filters{Include: []configfile.Filter{}, Exclude: []configfile.Filter{{Name: "skip-label", Expr: `pr.labels.exists(l, l.name == "skip-review")`}}},
			Dropped: []string{`.kritika.yaml: review.model "q/big" was dropped; allowed: a model of openrouter`},
		},
		IndexRuns: []IndexRun{goldenIndexRun},
		IndexJobs: []IndexJob{{ID: 42, State: "available", Trigger: "push", CreatedAt: t0}},
	},
	"waiting_repository": func() Repository {
		r := goldenRepo
		r.Index = IndexState{Backlog: 3}
		return r
	}(),
	"truncated_repository": func() Repository {
		r := goldenRepo
		r.Index.Truncated = true
		return r
	}(),
	"index_run": goldenIndexRun,
	"index_contents": IndexContents{
		Indexed: true, Commit: "def456", EmbedModel: "embed", EmbedDims: 1024, BuiltAt: &t0, FinishedAt: &t1,
		Chunks: 12, Files: 3, Current: true,
	},
	"index_file": IndexFile{Path: "cmd/app/main.go", Language: "go", Chunks: 4},
	"index_chunks": IndexChunks{Path: "cmd/app/main.go", Items: []IndexChunk{
		{StartLine: 1, EndLine: 20, Language: "go", Symbol: "main", Kind: "function", Text: "func main() {}"},
	}},
	"pull": goldenPull,
	"activity": Activity{
		Reviews: []RecentReview{{
			Account: "github/alpha", ID: "rev-1", Pull: goldenPullRef, Status: store.ReviewCompleted,
			Findings: SeverityCounts{P0: 1, P2: 2}, FinishedAt: t1,
		}},
		IndexRuns: []RecentIndexRun{{
			Account: "github/alpha", ID: "ix-1", Repository: "alpha/one", Mode: "full", Status: store.IndexCompleted, ChunkCount: 1200,
			FinishedAt: t1,
		}},
		Findings: []RecentFinding{{
			Account: "github/alpha", ID: "f-1", ReviewID: "rev-1", Pull: goldenPullRef, Severity: review.SeverityP0,
			Title: "Nil map write", Path: "a.go", FirstSeenAt: t1,
		}},
		Pulls: []RecentPull{{Account: "github/alpha", Pull: goldenPullRef, Author: "ada", OpenedAt: t0}},
	},
	"problem": Problem{
		Account: "github/alpha", Kind: store.ProblemInlineComments, Error: "inline review not posted: 403 Resource not accessible by integration",
		Count: 2, At: &t1, Pull: &goldenPullRef, ReviewID: "rev-1",
	},
	"review":   goldenReview,
	"followup": goldenFollowup,
	"pull_detail": PullDetail{
		Pull: goldenPull, Reviews: []Review{goldenReview}, Followups: []Followup{goldenFollowup}, Job: &goldenJob,
	},
	"review_detail": ReviewDetail{
		Review: ReviewInfo{
			Review: goldenReview, Pull: goldenPullRef, PullState: "open", ScopeReason: "delta",
			MergeBaseSHA: "base1", PatchID: "patch1", PriorReviewID: new("rev-0"), CancelRequestedAt: nil,
		},
		Summary: &Summary{Take: "Looks fine.", Praise: []string{"tests"}, Diagram: "flowchart TD\n  A --> B"},
		Findings: []Finding{{
			ID: "f-1", Path: "a.go", Line: 3, EndLine: 5, Severity: review.SeverityP0, Title: "nil deref",
			Explanation: "x may be nil", SuggestedFix: "check x", Replacement: "if x != nil {}", AgentPrompt: "fix it",
			Fingerprint: "fp", PostedInline: true, ForgeCommentID: new(int64(55)), CreatedAt: t0, ReactionsUp: 2, ReactionsDown: 1,
			Rules: []string{"wrap-errors"}, Agents: []string{"security", "default"}, Status: store.FindingOpen,
		}},
		RunnerRun: &RunnerRun{
			ID: "run-1", Phase: "done", JobName: "job", PodName: "pod", NodeName: "node", CreatedAt: t0, ScheduledAt: &t0,
			StartedAt: &t0, FinishedAt: &t1, HeartbeatAt: &t1, ExitCode: new(0), TerminationReason: "Completed",
			DeadlineExceeded: false, Error: "", LogTail: "ok\n",
		},
		AgentRun: &AgentRun{
			StopReason: "submitted", Steps: 3, ToolCalls: map[string]int{"grep": 2},
			Timeline: []TimelineStep{{Index: 0, Part: 1, Tools: []string{"grep"}, DurationMs: 1200, OutputBytes: 300, InputTokens: 100, OutputTokens: 20}},
			Sources:  []string{"https://docs.example"}, SkillsOffered: []string{"renovate-review", "go-style"}, SkillsOpened: []string{"renovate-review"},
			CommandsOffered: []string{"gh", "helm"}, CommandsRun: []string{"helm"},
			Usage:   Usage{Input: 100, CacheRead: 50, CacheWrite: 10, Output: 20},
			CostUSD: 0.1, Model: "acme/large", Error: "", CreatedAt: t1, Result: json.RawMessage(`{"findings":[]}`),
			CarriedReviewID: new("rev-0"),
			Parts: []AgentPart{
				{Paths: []string{"a.go"}, Stop: "submitted", Error: "", Steps: 3, Agent: "default", CostUSD: 0.06},
				{Paths: []string{"a.go"}, Stop: "submitted", ForcedBy: "time", Error: "", Steps: 2, Agent: "security", Full: true,
					CostUSD: 0.04},
			},
		},
		Usage: []UsageRow{{Role: "review", Model: "acme/large", Upstream: "acme", InputTokens: 100, OutputTokens: 20, CostUSD: 0.1, CreatedAt: t1}},
		ContextPack: &ContextPack{
			HeadSHA: "abc123", BaseSHA: "base1", PatchID: "patch1", ChangedPaths: []string{"a.go"}, DeltaPaths: []string{"a.go"},
			PriorHeadSHA: new("abc000"), RuleIDs: []string{"wrap-errors", "no-tokens"},
			Stages: []Stage{{
				Stage: "definitions", Path: "b.go", Language: "go", Symbol: "F", Kind: "func", Scope: "pkg", StartLine: 1,
				EndLine: 9, Ref: "F", Bytes: 120,
			}},
			RepoNotes: []string{"docs/missing.md: not found"}, RepoFiles: []RepoFile{{Path: ".kritika.yaml", Size: 42}}, CreatedAt: t0,
		},
	},
	"account_finding": AccountFinding{
		Finding: Finding{
			ID: "f-1", Path: "a.go", Line: 3, EndLine: 5, Severity: review.SeverityP0, Title: "nil deref",
			Explanation: "x may be nil", SuggestedFix: "check x", Replacement: "", AgentPrompt: "", Fingerprint: "fp",
			PostedInline: true, ForgeCommentID: new(int64(55)), CreatedAt: t0, ReactionsUp: 2, ReactionsDown: 1,
			Rules: []string{"wrap-errors"}, Agents: []string{}, Status: store.FindingAddressed,
		},
		ReviewID: "rev-1", Pull: goldenPullRef, FirstSeenAt: t0, LastSeenAt: t1,
	},
	"finding_summary": FindingSummary{
		FindingCounts: FindingCounts{Findings: 12, Addressed: 6, Dismissed: 3, Downvoted: 2},
		Categories: []FindingGroup{
			{Key: "correctness", Findings: 7, Addressed: 4, Dismissed: 1, Downvoted: 1},
			{Key: "tests", Findings: 5, Addressed: 2, Dismissed: 2, Downvoted: 1},
		},
		Rules:  []FindingGroup{{Key: "wrap-errors", Findings: 4, Addressed: 1, Dismissed: 2, Downvoted: 1}},
		Agents: []FindingGroup{{Key: "default", Findings: 12, Addressed: 6, Dismissed: 3, Downvoted: 2}},
		Directories: []FindingGroup{
			{Key: "internal/", Repository: "alpha/one", Findings: 8, Addressed: 5, Dismissed: 1, Downvoted: 0},
			{Key: "", Repository: "alpha/one", Findings: 4, Addressed: 1, Dismissed: 2, Downvoted: 2},
		},
	},
	"finding_export": FindingExport{
		Items: []AccountFinding{{
			ID: "f-1", Path: "a.go", Line: 3, EndLine: 5, Severity: review.SeverityP0, Category: review.CategoryCorrectness,
			Title: "nil deref", Explanation: "x may be nil", Fingerprint: "fp", PostedInline: true, ForgeCommentID: new(int64(55)),
			CreatedAt: t0, Rules: []string{"wrap-errors"}, Agents: []string{}, Status: store.FindingDismissed,
			DismissReason: "house style", DismissSource: store.DismissedByCommand,
			ReviewID: "rev-1", Pull: goldenPullRef, FirstSeenAt: t0, LastSeenAt: t1,
		}},
		Truncated: true,
	},
	"review_diff": ReviewDiff{Diff: "diff --git a/a.go b/a.go\n", DeltaDiff: ""},
	"review_raw": ReviewRaw{
		RepoFiles: map[string]string{".kritika.yaml": "review: { approve: true }\n"},
		Stages: []ContextChunk{{
			Stage: "definitions", Path: "b.go", Language: "go", Symbol: "F", Kind: "func", Scope: "pkg", StartLine: 1, EndLine: 9,
			Ref: "F", Text: "func F() {}",
		}},
		Result: json.RawMessage(`{"findings":[]}`), LogTail: "ok\n",
	},
	"transcript": Transcript{
		System: "You review code.", Tools: goldenTools,
		Turns: []Turn{{
			Index: 0, ID: "mc-1", Kind: transcript.KindAgentStep, Step: 0, Model: "acme/large", Upstream: "acme",
			System: new("You review code, again."), Tools: new(goldenTools), Reset: false, MessagesFrom: 0,
			Messages: []Message{{
				Role: model.RoleUser, Text: "review this",
				ToolCalls:   []ToolCall{{ID: "c1", Name: "grep", Input: json.RawMessage(`{"q":"x"}`)}},
				ToolResults: []ToolResult{{CallID: "c0", Content: "hit", IsError: false, TruncatedBytes: 10}},
			}},
			Response: Response{Text: "done", ToolCalls: []ToolCall{}, Stop: model.StopEndTurn},
			Usage:    Usage{Input: 10, CacheRead: 5, CacheWrite: 1, Output: 2}, CostUSD: 0.01, DurationMs: 1500, Error: "",
			Truncated: false, CreatedAt: t0, RunnerRunID: "run-1",
		}},
	},
	"usage_series": UsageSeries{
		Group: store.UsageByDay, From: t0, To: t1, Previous: []UsagePoint{},
		Rows: []UsagePoint{{Key: "2026-09-01", InputTokens: 100, CacheReadTokens: 50, CacheWriteTokens: 5, OutputTokens: 20, CostUSD: 0.1, Calls: 2}},
	},
	"attention": Attention{Failed: 2, Capped: 1, P0: 3, Paused: 1},
	"dependency_drift": []DependencyDrift{
		{Repository: "alpha/one", Path: "kubernetes/apps/o11y/kube-prometheus-stack/app/ocirepository.yaml", Dependency: "tag: *", Bumps: 4, Levels: 2,
			Risks: map[review.Risk]int{review.RiskMedium: 3, review.RiskHigh: 1}, Reaches: map[review.Reach]int{review.ReachCentral: 4},
			LastAt: t1, LastRisk: review.RiskHigh, LastReach: review.ReachCentral, LastStep: review.StepMinor},
		{Repository: "alpha/one", Path: "go.mod", Dependency: "github.com/x/widgets *", Bumps: 2, Levels: 1,
			Risks: map[review.Risk]int{review.RiskLow: 2}, Reaches: map[review.Reach]int{review.ReachStandalone: 2},
			LastAt: t0, LastRisk: review.RiskLow, LastReach: review.ReachStandalone, LastStep: review.StepPatch},
	},
	"analytics": Analytics{
		Group: store.AnalyticsByDay, From: t0, To: t1,
		Current: AnalyticsTotals{
			PullRequests: 3, Reviews: 5, Failed: 1, Findings: SeverityCounts{P0: 1, P1: 2, P2: 3}, Addressed: 2,
			Categories:  map[review.Category]int{review.CategoryCorrectness: 2, review.CategorySecurity: 1, review.CategoryPerformance: 0, review.CategoryReliability: 1, review.CategoryCompatibility: 0, review.CategoryAccessibility: 0, review.CategoryMaintainability: 2, review.CategoryTests: 0},
			ReactionsUp: 4, ReactionsDown: 1, CostUSD: 1.25, Tokens: 1200, MedianReviewMs: new(int64(90000)), MedianMergeMs: new(int64(129600000)),
		},
		Previous: AnalyticsTotals{Findings: SeverityCounts{}, Categories: categoryCounts(nil)},
		Series:   []AnalyticsPoint{{Key: "2026-09-01", Reviews: 5, Failed: 1, Tokens: 1200, MedianReviewMs: new(int64(90000)), Findings: SeverityCounts{P0: 1, P1: 2, P2: 3}, CostUSD: 1.25}},
		Repositories: []RepoActivity{
			{Repository: "alpha/one", Reviews: 5, Findings: SeverityCounts{P0: 1, P1: 2, P2: 3}, Addressed: 2},
		},
		Refusals: []EgressRefusal{
			{Repository: "alpha/one", Host: "registry.example.com", Count: 12, Runs: 3, Reasons: map[string]int64{"host not allowed": 10, "host denied": 2}, LastSeenAt: t1},
			{Repository: "alpha/one", Host: "docs.example.com", Count: 4, Runs: 4, Reasons: map[string]int64{"host not allowed": 4}, LastSeenAt: t1},
			{Repository: "alpha/two", Host: "registry.example.com", Count: 2, Runs: 1, Reasons: map[string]int64{"host denied": 2}, LastSeenAt: t0},
		},
	},
	"rule": Rule{
		Kind: RuleWritten, ID: "wrap-errors", Text: "Wrap an error with the package name before returning it.", Paths: []string{"**/*.go"},
		When:   []configfile.When{},
		Source: RuleSource(configfile.SourceDefaults), Repositories: []string{"alpha/one"}, Findings: 3, Addressed: 1, Dismissed: 1,
		Downvoted: 1,
	},
	"job": goldenJob,
	"instance_queue": InstanceQueue{
		Jobs:  []InstanceJob{{Job: goldenJob, Account: "github/alpha"}},
		Slots: []ModelSlots{{Account: "github/alpha", Model: "openrouter/acme-large", Held: 2, Slots: 2}},
	},
	"event":  Event{Kind: store.EventReview, Account: "alpha", ID: "rev-1", ReviewID: new("rev-1")},
	"resync": Resync{Entry: "assets/index-abc123.js"},
	"error":  ErrorBody{Code: CodeNotFound, Message: "account not found"},
}

func TestDTOGolden(t *testing.T) {
	for name, v := range goldens {
		t.Run(name, func(t *testing.T) {
			got, err := jsonv2.Marshal(v, jsonOptions, jsontext.WithIndent("  "))
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, '\n')
			path := filepath.Join("testdata", name+".golden.json")
			if *update {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			// Compared compacted: the repository's JSON formatter re-wraps
			// the files, which changes no name, order or value.
			var gotC, wantC bytes.Buffer
			if err := json.Compact(&gotC, got); err != nil {
				t.Fatal(err)
			}
			if err := json.Compact(&wantC, want); err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			if !bytes.Equal(gotC.Bytes(), wantC.Bytes()) {
				t.Errorf("%s changed; the UI's types.ts mirrors it. got:\n%s", path, got)
			}
		})
	}
}

// TestTurnTools: a turn that kept its tools says null, which the UI tells
// apart from a turn that cleared them.
func TestTurnTools(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools *[]ToolDef
		want  string
	}{
		{name: "unchanged", tools: nil, want: `"tools":null`},
		{name: "cleared", tools: new([]ToolDef{}), want: `"tools":[]`},
		{name: "changed", tools: new(goldenTools), want: `"tools":[{`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := jsonv2.Marshal(Turn{Tools: tc.tools}, jsonOptions)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(got, []byte(tc.want)) {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

// TestRepoSettingsSkillLoads: each skill scope is served with the load it
// applies, written or decided by its paths and conditions, without writing
// through to the configuration.
func TestRepoSettingsSkillLoads(t *testing.T) {
	scope := map[string]configfile.SkillScope{
		"paths": {Paths: []string{"db/**"}}, "conditions": {When: []configfile.When{{Expr: "pr.draft"}}}, "neither": {},
		"off": {Paths: []string{"db/**"}, Load: new(false)}, "on": {Load: new(true)},
	}
	got := repoSettings(configfile.Settings{Skills: configfile.Skills{Scope: scope}}).Skills.Scope
	for name, want := range map[string]bool{"paths": true, "conditions": true, "neither": false, "off": false, "on": true} {
		if load := got[name].Load; load == nil || *load != want {
			t.Errorf("%s: load = %v, want %v", name, load != nil && *load, want)
		}
	}
	if scope["paths"].Load != nil {
		t.Error("serving the settings wrote a load into their scope")
	}
}
