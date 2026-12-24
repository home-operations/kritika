// Mirrors internal/webapi/types.go field for field. The Go side pins the
// JSON names in internal/webapi/testdata/*.golden.json. Timestamps are
// RFC 3339 strings. null means "none".

// Where a connection is declared: the configuration file (or its
// environment), or the dashboard.

// A person signed in to the dashboard.
export interface User {
  id: string;
  displayName: string;
  email: string;
  avatarUrl: string;
}

// admin administers the instance and every account. accounts are the slugs
// ("<forge>/<name>") of the accounts the viewer can read. accountHosts is the
// host of the forge each one is on, by slug: accounts of one name on two
// instances of a forge differ by it alone.
export interface Me {
  user: User;
  admin: boolean;
  accounts: string[];
  accountHosts: Record<string, string>;
  settings: UserSettings;
}

// What a user chose for their own dashboard. '' leaves the choice to the
// browser. timeZone is an IANA zone name.
export interface UserSettings {
  timeZone: string;
  clock: '' | '12' | '24';
  theme: '' | 'light' | 'dark';
}

// local is the admin's username and password form, posted to /auth/local.
export type SignInProviderType = 'local' | 'oidc' | 'github' | 'forgejo' | 'gitea' | 'gitlab';

export interface SignInProvider {
  name: string;
  type: SignInProviderType;
  displayName: string;
  // The sign-in page leaves for this provider by itself.
  auto?: boolean;
}

// A keyset-paginated list: pass nextCursor back as ?cursor= for the next
// page. It is null on the last one.
export interface Page<T> {
  items: T[];
  nextCursor: string | null;
}

// unauthenticated and csrf come from the auth middleware in front of every
// API route: no valid session, and a state change that is not same-origin.
export type ErrorCode = 'not_found' | 'bad_request' | 'invalid_cursor' | 'ambiguous' | 'internal' | 'unauthenticated' | 'csrf';

export interface ErrorBody {
  code: ErrorCode | string;
  message: string;
}

export type ReviewStatus =
  | 'running'
  | 'prepared'
  | 'completed'
  | 'superseded'
  | 'skipped'
  | 'capped'
  | 'failed'
  | 'canceled';
export type ReviewScope = 'full' | 'incremental';
// The repository's own reasons, then the runner's.
export type SkipReason = '' | 'disabled' | 'filtered' | 'only_skipped_paths' | 'unchanged_patch' | 'too_large';
export type Severity = 'p0' | 'p1' | 'p2';
export type IndexRunStatus = 'running' | 'completed' | 'failed' | 'superseded';
export type FollowupStatus = 'answered' | 'ignored' | 'failed';
export type Forge = 'github' | 'forgejo' | 'gitlab' | 'gitea';
// account groups the instance's usage by account. An account's own has no such group.
export type UsageGroup = 'hour' | 'day' | 'week' | 'model' | 'repo' | 'role' | 'review' | 'account';
export type JobState =
  | 'available'
  | 'scheduled'
  | 'running'
  | 'retryable'
  | 'pending'
  | 'completed'
  | 'cancelled'
  | 'discarded';
// Why a job's last attempt failed, where the server can tell. '' otherwise.
export type JobCause = 'forge_unavailable';
export type EventKind = 'review' | 'runner_run' | 'index_run' | 'followup' | 'model_call';
export type TranscriptKind = 'agent_step' | 'followup' | 'confidence' | 'merge';
export type MessageRole = 'user' | 'assistant';

// reviews are the ones that completed this month. reviewCostUsd is what they
// cost together. medianReviewCostUsd is the median cost of one, null when none
// completed. Both leave out the unpricedReviews, whose cost is not known.
export interface MonthUsage {
  tokens: number;
  costUsd: number;
  unpricedCalls?: number;
  tokensPerMonth: number;
  reviewsToday: number;
  reviewsPerDay: number;
  reviews: number;
  unpricedReviews?: number;
  reviewCostUsd: number;
  medianReviewCostUsd: number | null;
}

// connection names the connection serving the account. attention and the
// three times are its health: what wants a look, when the connection's
// webhook last delivered, verified and unsigned, and when the account was
// last polled, each null for never.
export interface AccountSummary {
  chatgptEnabled?: boolean;
  slug: string;
  connection: string;
  repositories: number;
  reviews7d: number;
  usage: MonthUsage;
  attention: Attention;
  lastWebhookAt: string | null;
  lastUnsignedWebhookAt: string | null;
  lastPolledAt: string | null;
}

// live is false for an entry of the instance spec no connection serves,
// which conflict explains.
// AdminUser is a user who signed in, as an admin lists them. access is
// what their newest session the configuration still honors lets them
// read, null without one. sessions counts those sessions.
export interface AdminUser extends User {
  signIns: UserSignIn[];
  access: UserAccess | null;
  sessions: number;
  firstSeenAt: string;
  lastSignInAt: string | null;
}

// UserSignIn is one of a user's sign-ins: the provider type and the login
// it knows them by.
export interface UserSignIn {
  provider: string;
  login: string;
}

// UserAccess is what a session lets its user read: everything as an
// admin, every account, or the slugs of accounts.
export interface UserAccess {
  admin: boolean;
  allAccounts: boolean;
  accounts: string[];
}

// APIToken is a personal access token as its owner or an admin lists it,
// never its value. accounts are the accounts it reads unless allAccounts.
// owner is set in an admin's list alone.
export interface APIToken {
  id: string;
  name: string;
  owner: User | null;
  allAccounts: boolean;
  accounts: string[];
  status: TokenStatus;
  createdAt: string;
  expiresAt: string | null;
  lastUsedAt: string | null;
}

// TokenStatus: a token stops at its expiry, and goes stale when the
// sign-in configuration it came from changes.
export type TokenStatus = 'active' | 'expired' | 'stale';

// CreateTokenRequest creates a token reading accounts, or everything its
// creator reads when it names none, for expiresInDays days, 0 for never.
export interface CreateTokenRequest {
  name: string;
  accounts: string[];
  expiresInDays: number;
}

// CreatedToken is a token just created, with its value, shown this once.
export interface CreatedToken extends APIToken {
  token: string;
}

export interface AdminAccount extends AccountSummary {
  live: boolean;
  conflict?: string;
}

// CredentialsSet says which of a connection's credentials are set: a
// GitHub App's client id, a Forgejo integration's audience and the
// read-only one runners fetch as, and the private key both sign with. A
// GitLab service account's or Gitea bot user's token and the read-only one
// runners fetch with.
export interface CredentialsSet {
  clientId?: boolean;
  privateKey?: boolean;
  audience?: boolean;
  runnerAudience?: boolean;
  token?: boolean;
  runnerToken?: boolean;
  webhookSecret: boolean;
}

export interface Connection {
  name: string;
  forge: Forge;
  // host is the Forgejo, GitLab or Gitea instance a bot talks to. It is absent for GitHub.
  host?: string;
  accounts: string[];
  credentials: CredentialsSet;
  hookPath: string;
  // lastWebhookAt is null until a webhook for the connection reaches
  // kritika. Until then, kritika only polls it.
  lastWebhookAt: string | null;
  // lastUnsignedWebhookAt is when one last arrived with no signature, which
  // an App with no webhook secret sends. It is null when none arrived.
  lastUnsignedWebhookAt: string | null;
}

// effort is how hard the review model reasons, one of the providers'
// levels. '' leaves it to the provider.
export interface Models {
  review: string;
  fallback: string;
  effort: string;
  // routes pick another model for a pull request one of whose conditions
  // holds. The first route that holds wins. review is the default.
  routes?: ModelRoute[];
}

export interface ModelRoute {
  name?: string;
  model: string;
  effort?: string;
  fallback?: string;
  when: Condition[];
}

export interface Limits {
  reviewsPerDay: number;
  tokensPerMonth: number;
}

// One condition on a pull request: expr, CEL over pr, paths, globs one of
// which a changed path must match, or both. name and expr are '' when it
// has none, and paths is absent.
export interface Condition {
  name: string;
  expr: string;
  paths?: string[];
}

// A pull request is reviewed when one of include holds, or there are none,
// and none of exclude does.
export interface Filters {
  include: Condition[];
  exclude: Condition[];
}

export interface AccountDetail {
  slug: string;
  connection: Connection;
  models: Models;
  limits: Limits;
  filters: Filters;
  usage: MonthUsage;
  // lastPolledAt is when kritika last polled the account for pull requests,
  // null when it never has.
  lastPolledAt: string | null;
}

export interface IndexState {
  activeCommit: string;
  activeAt: string | null;
  lastRunStatus: IndexRunStatus | '';
  lastRunAt: string | null;
  // job is the repository's index job queued or running, the running one
  // when there are several.
  job: IndexJob | null;
  // backlog is the repository's place, from 1, among the account's
  // repositories waiting for the onboarding feeder to queue their first
  // index. It is absent when it is not waiting.
  backlog?: number;
  // truncated is true when the active index's full build stopped at the
  // indexer's budget, leaving out the files past it. It is absent when not.
  truncated?: boolean;
}

// An index job queued or running.
export interface IndexJob {
  id: number;
  state: JobState;
  trigger: string;
  full: boolean;
  attempt: number;
  createdAt: string;
  attemptedAt: string | null;
}

// What a repository's active index generation holds. indexed is false,
// with zero counts, when it has none. current is false when another
// embedder than the applied one built it. truncated is true when its full
// build stopped at the indexer's budget, leaving out the files past it.
export interface IndexContents {
  indexed: boolean;
  commit: string;
  embedModel: string;
  embedDims: number;
  builtAt: string | null;
  finishedAt: string | null;
  chunks: number;
  files: number;
  current: boolean;
  truncated: boolean;
}

export interface IndexFile {
  path: string;
  language: string;
  chunks: number;
}

// text is served to admins only.
export interface IndexChunk {
  startLine: number;
  endLine: number;
  language: string;
  symbol: string;
  kind: string;
  scope: string;
  text?: string;
}

export interface IndexChunks {
  path: string;
  items: IndexChunk[];
  truncated: boolean;
}

export interface ReviewRef {
  id: string;
  status: ReviewStatus;
  createdAt: string;
}

export interface Repository {
  id: string;
  fullName: string;
  enabled: boolean;
  // reached is whether the account's connection still reaches it. It is
  // false for one deleted, renamed, transferred or taken from what the
  // connection reaches, which never runs whatever turnedOn says.
  reached: boolean;
  defaultBranch: string;
  archived: boolean;
  fork: boolean;
  // visibility is public, private or internal as GitHub reports it, "" until it has.
  visibility: string;
  // turnedOn starts false for discovered repositories, then follows the
  // admin's choice. null lets the configuration decide.
  turnedOn: boolean | null;
  index: IndexState;
  lastReview: ReviewRef | null;
}

export interface AgentLimits {
  maxSteps: number;
  maxToolOutputBytes: number;
  maxTokens: number;
  maxPromptTokens: number;
  maxParts: number;
  timeoutSeconds: number;
  commandTimeoutSeconds: number;
  maxFetches: number;
}

export interface ContextFile {
  path: string;
  description: string;
  paths?: string[];
}

export interface ReviewBlock {
  requireSuggestedFix: boolean;
  templates: { summary?: string; inline?: string };
  inlineComments: boolean;
  dashboard: boolean;
  approve: boolean;
  // approveWhen is absent when approval holds for every pull request, and
  // approveWhenInRepo when the repository's .kritika.yaml adds none.
  approveWhen?: Condition[];
  approveWhenInRepo?: Condition[];
  // approveFindings is the most severe finding a review can leave open and
  // still be approved, and approveRisk the highest risk a scored change can
  // be rated.
  approveFindings: 'p2' | 'none';
  approveRisk: Risk;
  // approveApplied approves a pull request kritika committed fixes to, and
  // apply commits the review's exact suggestions.
  approveApplied: boolean;
  apply: boolean;
  diagram: boolean;
  cost: boolean;
  context: ContextFile[];
}

// What narrows when a skill is offered: a changed path matching one of
// paths, and one of the when conditions holding.
export interface SkillScope {
  paths?: string[];
  when?: { name: string; expr: string }[];
  // load is whether a review the skill applies to is given its
  // instructions in the system prompt, rather than its name to read: as
  // the scope sets it, or as its paths and when conditions decide.
  load: boolean;
}

export interface RepoSettings {
  enabled: boolean;
  models: Models;
  filters: Filters;
  ignore: string[];
  skills: { paths: string[]; scope: Record<string, SkillScope> };
  maxAutoReviews: number;
  maxDeltaFiles: number;
  review: ReviewBlock;
  confidence: {
    model: string;
    fallback: string;
    effort: string;
    threshold: number;
    gate: boolean;
    // gateWhen is absent when the gate holds every scored pull request.
    gateWhen?: Condition[];
    instructions: string;
    // floors is absent when neither the admin nor the repository set any.
    floors?: Partial<Record<Risk, string[]>>;
    // when is absent when every pull request is scored, and whenInRepo
    // when the repository's .kritika.yaml adds none.
    when?: Condition[];
    whenInRepo?: Condition[];
  };
  agent: AgentLimits;
  limits: Limits;
}

// defaults is a setting written at the configuration file's root, account
// limits written in an account's entry.
export type ConfigSource = 'default' | 'env' | 'file' | 'defaults' | 'account' | 'repository';

// One instance-wide setting, read-only in the admin console: a secret
// shows only whether it is set.
export interface InstanceSetting {
  section: string;
  key: string;
  value: string;
  source: ConfigSource;
}

// The repository's .kritika.yaml as the last review that ran read it, at
// its merge base, applied to the admin's configuration as it is now.
export interface RepoConfig {
  reviewId: string;
  commit: string;
  found: boolean;
  settings: RepoSettings;
  filters: Filters;
  dropped: string[];
  ignored?: string;
}

export interface IndexRun {
  id: string;
  repository: string;
  commitSha: string;
  baseSha: string;
  embedModel: string;
  mode: 'full' | 'incremental';
  status: IndexRunStatus;
  trigger: string;
  chunkCount: number;
  error: string;
  createdAt: string;
  finishedAt: string | null;
}

export interface RepoDetail extends Repository {
  settings: RepoSettings;
  // Where each setting in the admin's configuration comes from, by policy key.
  sources: Record<string, ConfigSource>;
  repoConfig: RepoConfig | null;
  indexRuns: IndexRun[];
  // The repository's index jobs queued or running, the running ones first.
  indexJobs: IndexJob[];
}

export interface Label {
  name: string;
  color: string;
}

export interface SeverityCounts {
  p0: number;
  p1: number;
  p2: number;
}

export interface ReviewBrief {
  id: string;
  status: ReviewStatus;
  scope: ReviewScope;
  findings: SeverityCounts;
  createdAt: string;
}

export interface Pull {
  repository: string;
  number: number;
  title: string;
  author: string;
  state: 'open' | 'closed';
  draft: boolean;
  // fork is whether the head is in another repository.
  fork: boolean;
  merged: boolean;
  // paused is whether its automatic reviews are paused: a push is recorded,
  // not reviewed, until someone asks for a review or resumes them.
  paused: boolean;
  headSha: string;
  headRef: string;
  baseRef: string;
  url: string;
  openedAt: string | null;
  updatedAt: string;
  labels: Label[];
  lastReview: ReviewBrief | null;
  // Reviews that completed, and what every review of it spent.
  reviewCount: number;
  costUsd: number;
  unpricedCalls?: number;
}

// The account's open pull requests that want a look, by why. One can count
// under several.
export interface Attention {
  failed: number;
  capped: number;
  p0: number;
  paused: number;
}

export interface TokenCounts {
  input: number;
  output: number;
}

export interface Review {
  id: string;
  status: ReviewStatus;
  trigger: string;
  scope: ReviewScope;
  model: string;
  headSha: string;
  costUsd: number;
  unpricedCalls?: number;
  calls?: number;
  planCalls?: number;
  tokens: TokenCounts;
  durationMs: number | null;
  createdAt: string;
  finishedAt: string | null;
  skipReason: SkipReason;
  error: string;
  // confidence is null for a review that was not scored.
  confidence: Confidence | null;
}

// Confidence is the score a second model gave a reviewed pull request, out
// of 5, against the threshold its repository set.
export interface Confidence {
  score: number;
  threshold: number;
  passed: boolean;
  reason: string;
  risk: Risk | '';
  model: string;
}

export type Risk = 'low' | 'medium' | 'high' | 'critical';

export interface Followup {
  id: string;
  commentId: number;
  repository: string;
  number: number;
  // pullUrl is the pull request on the forge, where its comments are.
  pullUrl: string;
  author: string;
  inline: boolean;
  path: string;
  line: number;
  status: FollowupStatus;
  reason: string;
  replyCommentId: number | null;
  model: string;
  createdAt: string;
}

export interface InstancePull extends Pull {
  account: string;
}

export interface PullDetail {
  pull: Pull;
  reviews: Review[];
  followups: Followup[];
  // The pull request's review job that has not finished, if any.
  job: Job | null;
}

export interface PullRef {
  repository: string;
  number: number;
  title: string;
  url: string;
}

export interface ReviewInfo extends Review {
  pull: PullRef;
  // A merged or closed pull request is reviewed only when someone asks.
  pullState: 'open' | 'closed';
  pullMerged: boolean;
  scopeReason: string;
  mergeBaseSha: string;
  patchId: string;
  priorReviewId: string | null;
  // newestReviewId is the pull request's newest review that was not skipped, null when none is newer than this.
  newestReviewId: string | null;
  cancelRequestedAt: string | null;
  // replacedByReviewId is the newer review whose start canceled this one, null for a review that ended any other way.
  replacedByReviewId: string | null;
}

export interface Summary {
  headline?: string;
  take: string;
  praise: string[];
  diagram?: string;
}

export interface Finding {
  id: string;
  path: string;
  line: number;
  endLine: number;
  severity: Severity;
  category: Category | '';
  title: string;
  explanation: string;
  suggestedFix: string;
  replacement: string;
  agentPrompt: string;
  fingerprint: string;
  postedInline: boolean;
  forgeCommentId: number | null;
  createdAt: string;
  reactionsUp: number;
  reactionsDown: number;
  // rules are the ids of the review rules it enforces.
  rules: string[];
  // agents are the names of the agents that raised it. It is empty when the
  // default pass alone did, and "default" can appear alongside others.
  agents: string[];
  // status is what became of it on its pull request. dismissReason is the
  // reason a dismissed one was dismissed with, and dismissSource what
  // dismissed it.
  status: FindingStatus;
  dismissReason: string;
  dismissSource: DismissSource | '';
}

export type AnalyticsGroup = 'day' | 'week' | 'month';

export interface AnalyticsTotals {
  tokens: number;
  pullRequests: number;
  reviews: number;
  failed: number;
  findings: SeverityCounts;
  categories: Record<Category, number>;
  addressed: number;
  reactionsUp: number;
  reactionsDown: number;
  costUsd: number;
  unpricedCalls?: number;
  medianReviewMs: number | null;
  medianMergeMs: number | null;
}

export interface AnalyticsPoint {
  failed: number;
  tokens: number;
  medianReviewMs: number | null;
  key: string;
  reviews: number;
  findings: SeverityCounts;
  costUsd: number;
}

export interface RepoActivity {
  repository: string;
  // account is set in the instance's list.
  account?: string;
  reviews: number;
  findings: SeverityCounts;
  addressed: number;
}

// EgressRefusal is how often the gateway refused one host, to the runs of
// one repository, by reason. The host is what the agent asked for, text
// steered by the content under review: never a link. A run belongs to one
// repository, so runs add up across a host's rows.
export interface EgressRefusal {
  // repository is "" for runs without one.
  repository: string;
  // account is set in the instance's list.
  account?: string;
  host: string;
  count: number;
  runs: number;
  reasons: Record<string, number>;
  lastSeenAt: string;
}

// How one dependency's updates were rated over the window: the judge's own
// risk per update and the reach it gave the dependency, counted, with the
// last update's rating. More levels than one is drift.
export interface DependencyDrift {
  repository: string;
  path: string;
  dependency: string;
  bumps: number;
  levels: number;
  risks: Record<string, number>;
  reaches: Record<string, number>;
  lastAt: string;
  lastRisk: string;
  lastReach: string;
  lastStep: string;
}

export interface Analytics {
  group: AnalyticsGroup;
  from: string;
  to: string;
  current: AnalyticsTotals;
  previous: AnalyticsTotals;
  series: AnalyticsPoint[];
  repositories: RepoActivity[];
  refusals: EgressRefusal[];
}

export type RuleKind = 'rule' | 'context';
// repository is the repository's own .kritika.yaml.
export type RuleSource = 'default' | 'env' | 'file' | 'defaults' | 'repository';

// Rule is one written rule or file that reviews read. It says where it is
// set, the paths it applies to (every change when empty), and the repositories
// that read it. id, text and when are a written rule's. when is the conditions
// on the pull request, one of which must hold for it to apply (always when
// empty). path and description are a file's.
export interface Rule {
  kind: RuleKind;
  id: string;
  text: string;
  path: string;
  description: string;
  paths: string[];
  when: { name: string; expr: string }[];
  source: RuleSource;
  repositories: string[];
  // findings, addressed, dismissed and downvoted are a written rule's: its
  // repositories' findings that cite its id, and how many of those were
  // addressed, dismissed, or drew a 👎 on their comment.
  findings: number;
  addressed: number;
  dismissed: number;
  downvoted: number;
}

export type FindingStatus = 'open' | 'addressed' | 'dismissed';

// DismissSource is what dismissed a finding: the dismiss command, a
// maintainer resolving its thread, or kritika conceding it in a reply.
export type DismissSource = 'command' | 'resolved' | 'conceded';

// FindingCounts is how many findings there are, and how many of those were
// addressed, dismissed, or drew a 👎 on their comment.
export interface FindingCounts {
  findings: number;
  addressed: number;
  dismissed: number;
  downvoted: number;
}

// FindingGroup is the findings that share a key, counted. The key is a
// category, a rule id, or an agent's name ("default" for the default pass).
// It can also be a directory of repository one below the path filter, with a
// trailing slash. For a file in no directory below it, the key is the path
// filter itself ("" for none).
export interface FindingGroup extends FindingCounts {
  key: string;
  repository: string;
}

// FindingSummary is the findings the list's filters keep, counted, and the
// most common categories, rules, agents and directories among them.
export interface FindingSummary extends FindingCounts {
  categories: FindingGroup[];
  rules: FindingGroup[];
  agents: FindingGroup[];
  directories: FindingGroup[];
}

// Category is what kind of problem a finding is.
export type Category = 'correctness' | 'security' | 'performance' | 'reliability' | 'compatibility' | 'accessibility' | 'maintainability' | 'tests';

// AccountFinding is one finding of a pull request, however many of its
// reviews reported it, as the latest of them did.
export interface AccountFinding extends Finding {
  reviewId: string;
  pull: PullRef;
  firstSeenAt: string;
  lastSeenAt: string;
}

// Activity is what last happened in one account, or in every account the
// viewer can read, each list the newest first.
export interface Activity {
  reviews: RecentReview[];
  indexRuns: RecentIndexRun[];
  findings: RecentFinding[];
  pulls: RecentPull[];
}

export interface RecentReview {
  account: string;
  id: string;
  pull: PullRef;
  status: ReviewStatus;
  error: string;
  findings: SeverityCounts;
  finishedAt: string;
}

export interface RecentIndexRun {
  account: string;
  id: string;
  repository: string;
  mode: 'full' | 'incremental';
  status: IndexRunStatus;
  chunkCount: number;
  error: string;
  finishedAt: string;
}

// reviewId is the latest review that reported the finding.
export interface RecentFinding {
  account: string;
  id: string;
  reviewId: string;
  pull: PullRef;
  severity: Severity;
  title: string;
  path: string;
  firstSeenAt: string;
}

export interface RecentPull {
  account: string;
  pull: PullRef;
  author: string;
  draft: boolean;
  openedAt: string;
}

// ProblemKind is what a forge refused (the first eight), a comment left
// unanswered, a .kritika.yaml that was ignored or lost values, or an account
// entry that no connection serves.
export type ProblemKind =
  | 'inline_comments'
  | 'commit_status'
  | 'approval'
  | 'fixes'
  | 'summary'
  | 'threads'
  | 'poll'
  | 'repository_sync'
  | 'followup'
  | 'config'
  | 'unserved';

// Problem is something kritika could not do, or a configuration it could not
// take. at is null for a configuration, which stands until someone changes it.
export interface Problem {
  account: string;
  kind: ProblemKind;
  error: string;
  count: number;
  at: string | null;
  repository?: string;
  pull?: PullRef;
  reviewId?: string;
  commentId?: number;
}

export interface RunnerRun {
  id: string;
  phase: string;
  jobName: string;
  podName: string;
  nodeName: string;
  createdAt: string;
  scheduledAt: string | null;
  startedAt: string | null;
  finishedAt: string | null;
  heartbeatAt: string | null;
  exitCode: number | null;
  terminationReason: string;
  deadlineExceeded: boolean;
  error: string;
  logTail: string;
}

export interface Usage {
  input: number;
  cacheRead: number;
  cacheWrite: number;
  output: number;
}

export interface TimelineStep {
  index: number;
  // part is the part of a split review the step was for, from 1. It is 0 when the review was not split.
  part: number;
  tools: string[];
  durationMs: number;
  outputBytes: number;
  inputTokens: number;
  outputTokens: number;
}

export interface AgentRun {
  stopReason: string;
  // forcedBy is the limit that made the loop tell the agent to submit: steps,
  // tokens or time. It is absent when it never did, and for a split review,
  // whose parts each say.
  forcedBy?: string;
  steps: number;
  toolCalls: Record<string, number>;
  timeline: TimelineStep[];
  sources: string[];
  // skillsOffered are the repository skills the agent was able to read, and
  // skillsOpened the ones it did read. commandsOffered and commandsRun are the
  // same for the run tool's commands.
  skillsOffered: string[];
  skillsOpened: string[];
  commandsOffered: string[];
  commandsRun: string[];
  usage: Usage;
  costUsd: number;
  unpricedSteps?: number;
  model: string;
  error: string;
  createdAt: string;
  // The submitted review JSON. null unless the agent submitted.
  result: unknown;
  // carriedReviewId is the review whose conversation the agent carried on, null when it started afresh.
  carriedReviewId: string | null;
  // parts are how the parts of a split review ended, in part order. It is empty when the review was not split.
  parts: AgentPart[];
}

// AgentPart is one part of a split review: its files, why its agent stopped, with the error it ended on, and its steps.
export interface AgentPart {
  reusedFrom?: string;
  // agent is the named agent the part was for. It is absent for the default pass alone.
  agent?: string;
  // full is whether that agent reviewed the whole change, though the review was incremental.
  full?: boolean;
  // costUsd is the part's model-call cost. It is absent when it is 0 or unknown.
  costUsd?: number;
  paths: string[];
  stop: string;
  forcedBy?: string;
  error: string;
  steps: number;
}

export interface UsageRow {
  runnerRunId?: string;
  role: string;
  model: string;
  upstream: string;
  inputTokens: number;
  outputTokens: number;
  costUsd: number;
  chatgptPlan?: boolean;
  unpriced?: boolean;
  createdAt: string;
}

export interface Stage {
  stage: string;
  path: string;
  language: string;
  symbol: string;
  kind: string;
  scope: string;
  startLine: number;
  endLine: number;
  ref: string;
  bytes: number;
}

export interface RepoFile {
  path: string;
  size: number;
}

export interface ContextPack {
  headSha: string;
  baseSha: string;
  patchId: string;
  changedPaths: string[];
  deltaPaths: string[];
  priorHeadSha: string | null;
  stages: Stage[];
  repoNotes: string[];
  // ruleIds are the ids of the rules the review was given to apply.
  ruleIds: string[];
  repoFiles: RepoFile[];
  createdAt: string;
}

export interface ReviewDetail {
  review: ReviewInfo;
  summary: Summary | null;
  findings: Finding[];
  runnerRun: RunnerRun | null;
  agentRun: AgentRun | null;
  usage: UsageRow[];
  contextPack: ContextPack | null;
}

export interface ReviewDiff {
  pending?: boolean;
  diff: string;
  deltaDiff: string;
  swept: boolean;
}

export interface ContextChunk {
  stage: string;
  path: string;
  language: string;
  symbol: string;
  kind: string;
  scope: string;
  startLine: number;
  endLine: number;
  ref: string;
  text: string;
}

export interface ReviewRaw {
  repoFiles: Record<string, string>;
  stages: ContextChunk[];
  result: unknown;
  logTail: string;
}

export interface ToolDef {
  name: string;
  description: string;
  inputSchema: unknown;
}

export interface ToolCall {
  id: string;
  name: string;
  input: unknown;
}

export interface ToolResult {
  callId: string;
  content: string;
  isError: boolean;
  truncatedBytes: number;
}

export interface Message {
  role: MessageRole;
  text: string;
  toolCalls: ToolCall[];
  toolResults: ToolResult[];
}

export interface Response {
  text: string;
  toolCalls: ToolCall[];
  stop: string;
}

// system and tools are non-null only on a turn that changed them from its
// part's turn before. At a part's first turn, the comparison is with the
// conversation's. reset says that messages is the whole request rather than what is new since
// the previous turn of its run.
export interface Turn {
  index: number;
  id: string;
  kind: TranscriptKind;
  step: number;
  part: number;
  model: string;
  upstream: string;
  system: string | null;
  tools: ToolDef[] | null;
  reset: boolean;
  messagesFrom: number;
  messages: Message[];
  response: Response;
  usage: Usage;
  costUsd: number;
  chatgptPlan?: boolean;
  unpriced?: boolean;
  durationMs: number;
  error: string;
  truncated: boolean;
  createdAt: string;
  runnerRunId: string;
  // carriedReviewId is the review whose conversation holds the messages before messagesFrom, null when they are earlier turns here.
  carriedReviewId: string | null;
}

export interface Transcript {
  system: string;
  tools: ToolDef[];
  turns: Turn[];
}

export interface UsagePoint {
  key: string;
  // account is set in the instance's series for a review run's key, and
  // for an account's row when grouped by account.
  account?: string;
  inputTokens: number;
  cacheReadTokens: number;
  cacheWriteTokens: number;
  outputTokens: number;
  costUsd: number;
  unpricedCalls?: number;
  calls: number;
  planCalls?: number;
}

export interface UsageSeries {
  previous: UsagePoint[];
  group: UsageGroup;
  from: string;
  to: string;
  rows: UsagePoint[];
}

export interface ChatGPTAllowanceWindow {
  usedPercent: number;
  windowDurationMins: number | null;
  resetsAt: number | null;
}

export interface ChatGPTAllowance {
  limitId: string;
  primary: ChatGPTAllowanceWindow | null;
  secondary: ChatGPTAllowanceWindow | null;
  observedAt: string;
}

export interface ChatGPTProviderUsage {
  provider: string;
  connected: boolean;
  allowances: ChatGPTAllowance[];
}

export interface JobArgs {
  repository: string;
  number: number;
  head: string;
  trigger: string;
  commentId: number;
  resolved?: boolean;
}

export interface Job {
  heartbeatOverdue?: boolean;
  recentFailure?: boolean;
  cancelableReviewId?: string;
  heartbeatAt?: string;
  id: number;
  kind: 'review' | 'review_prepare' | 'review_publish' | 'followup' | 'thread' | 'index';
  state: JobState;
  attempt: number;
  maxAttempts: number;
  createdAt: string;
  scheduledAt: string;
  attemptedAt: string | null;
  finalizedAt: string | null;
  args: JobArgs;
  lastError: string;
  cause: JobCause | '';
}

// A job with the slug of the account it is of.
export interface InstanceJob extends Job {
  account: string;
}

// How many of a model's slots a running review holds. account is the
// account whose slots they are, or empty where the model's provider is the
// instance's and every account shares them. slots is the limit, 0 for none.
export interface ModelSlots {
  account: string;
  model: string;
  held: number;
  slots: number;
}

// The queue of every account the viewer can read, and the model slots that
// say why a job waits.
export interface InstanceQueue {
  jobs: InstanceJob[];
  slots: ModelSlots[];
}

// One server-sent event's data. The SSE event name is its kind, plus
// "resync" (Resync) when the client must refetch everything it shows.
export interface LiveEvent {
  kind: EventKind;
  account: string;
  id: string;
  reviewId: string | null;
}

// The data of the resync event, which opens every stream. entry is the
// path of the dashboard's entry script, "" when the server serves a UI
// built without the manifest. A tab that booted from another script runs
// another build, and reloads instead.
export interface Resync {
  entry: string;
}

// The management API: actions, connections and the audit log.
// ErrorBody.code can also be one of these.
export type ManagementErrorCode =
  | 'forbidden'
  | 'no_head'
  | 'not_cancelable'
  | 'already_queued'
  | 'forge_error'
  | 'installation_served';

export interface Meta {
  version: string;
  webUrl: string;
}

export interface Accepted {
  jobId?: number;
}

// One account a connection's GitHub App is installed on. served is whether
// the connection lists the account. kritika reviews nothing on one it does
// not, and an admin can uninstall the App there.
export interface AppInstallation {
  id: number;
  account: string;
  accountType: string;
  allRepositories: boolean;
  suspended: boolean;
  served: boolean;
  url?: string;
}

// How far the instance is from reviewing: what the Configuration page's
// checklist shows.
export interface SetupStatus {
  webUrl: string;
  // Where each connection's webhook goes, its name appended.
  hooksUrl: string;
  connections: string[];
  // review.model, '' when unset.
  reviewModel: string;
  embedding: boolean;
}

// RegisterResult is what a registration changed on each account whose
// listing it registered, by the account's slug.
export interface RegisterResult {
  accounts: Record<string, RegisterCount>;
}

export interface RegisterCount {
  added: number;
  // disabled is how many the account's listing no longer has.
  disabled: number;
}

export type AuditAction =
  | 'config.update'
  | 'account.update'
  | 'app.create'
  | 'app.uninstall'
  | 'review.rerun'
  | 'review.cancel'
  | 'repo.reindex'
  | 'repo.turn_on'
  | 'repo.turn_off';

// Turns a repository on, or off.
export interface TurnOnRequest {
  on: boolean;
}

export interface AuditEvent {
  id: string;
  at: string;
  actor: User | null;
  account: string;
  action: AuditAction;
  target: string;
  detail: Record<string, unknown>;
}

export interface ToolUsage {
  from: string;
  to: string;
  recordedRuns: number;
  totalExecutions: number;
  tools: { name: string; executions: number }[];
}
