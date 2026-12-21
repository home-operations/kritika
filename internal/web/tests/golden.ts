// Playwright fixtures built from the Go API's golden JSON files
// (internal/webapi/testdata/*.golden.json), which pin the wire format of
// every DTO. This file reads them instead of hand-writing mock bodies. A DTO
// change on the Go side then shows up as a failing UI test, not a silently
// stale mock. Where a golden is too thin to exercise a view (one diff
// header, one of each list), tests extend it. They use spreads of the golden
// itself, typed against src/lib/types.ts.
import { readFileSync } from 'node:fs';
import type { Page as PWPage, Route } from '@playwright/test';
import type * as T from '../src/lib/types';

const dir = new URL('../../webapi/testdata/', import.meta.url);

export function golden<V>(name: string): V {
  return JSON.parse(readFileSync(new URL(`${name}.golden.json`, dir), 'utf8')) as V;
}

// The golden user chose a zone, a clock and a theme. The pages are tested
// as a user who left each to the browser sees them.
export const NO_SETTINGS: T.UserSettings = { timeZone: '', clock: '', theme: '' };
export const me: T.Me = { ...golden<T.Me>('me'), settings: NO_SETTINGS };
export const accountSummary = golden<T.AccountSummary>('account_summary');
export const adminAccount = golden<T.AdminAccount>('admin_account');
export const adminUser = golden<T.AdminUser>('admin_user');
export const apiToken = golden<T.APIToken>('api_token');
export const createdToken = golden<T.CreatedToken>('created_token');
export const instanceSetting = golden<T.InstanceSetting>('instance_setting');
export const toolUsage = golden<T.ToolUsage>('tool_usage');
export const repoPage = golden<T.Page<T.Repository>>('page');
export const repoDetail = golden<T.RepoDetail>('repo_detail');
export const pull = golden<T.Pull>('pull');
export const pullDetail = golden<T.PullDetail>('pull_detail');
// Findings carry the agents that raised them, which the goldens can leave
// out: the default agent alone is an empty list.
const reviewDetailGolden = golden<T.ReviewDetail>('review_detail');
export const reviewDetail: T.ReviewDetail = { ...reviewDetailGolden, findings: reviewDetailGolden.findings.map((f) => ({ agents: [], ...f })) };
export const reviewDiff = golden<T.ReviewDiff>('review_diff');
export const reviewRaw = golden<T.ReviewRaw>('review_raw');
export const transcript = golden<T.Transcript>('transcript');
export const job = golden<T.Job>('job');
export const instanceQueue = golden<T.InstanceQueue>('instance_queue');
export const followup = golden<T.Followup>('followup');
export const accountFinding: T.AccountFinding = { agents: [], ...golden<T.AccountFinding>('account_finding') };
export const findingSummary = golden<T.FindingSummary>('finding_summary');
export const analytics = golden<T.Analytics>('analytics');
export const dependencyDrift = golden<T.DependencyDrift[]>('dependency_drift');
export const attention = golden<T.Attention>('attention');
export const activity = golden<T.Activity>('activity');
export const problem = golden<T.Problem>('problem');
export const rule = golden<T.Rule>('rule');
export const usageSeries = golden<T.UsageSeries>('usage_series');
export const liveEvent = golden<T.LiveEvent>('event');
export const resync = golden<T.Resync>('resync');
export const meta = golden<T.Meta>('meta');
export const appInstallation = golden<T.AppInstallation>('app_installation');
export const setupStatus = golden<T.SetupStatus>('setup_status');
export const auditEvent = golden<T.AuditEvent>('audit_event');
export const accepted = golden<T.Accepted>('accepted');

export const SLUG = me.accounts[0]!;

// The golden diff is only the file header. Add a hunk whose new-side line
// 3 is where the golden finding (a.go:3) points.
export const diffWithHunk: T.ReviewDiff = {
  ...reviewDiff,
  diff: `${reviewDiff.diff}--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,4 @@\n package a\n \n+var x *int\n func f() {}\n`,
};

export function pageOf<V>(items: V[], nextCursor: string | null = null): T.Page<V> {
  return { items, nextCursor };
}

// builtEntry is the entry script the build manifest in dist/ names, as the
// server reads it. It is read when called rather than when this file loads,
// so it names the build the preview server serves.
export function builtEntry(): string {
  const manifest = JSON.parse(readFileSync(new URL('../dist/.vite/manifest.json', import.meta.url), 'utf8')) as Record<string, { file: string }>;
  return manifest['index.html']!.file;
}

// resyncFrame is the frame a stream opens with, from a server whose
// dashboard's entry script is entry.
export function resyncFrame(entry: string): string {
  return `event: resync\ndata: ${JSON.stringify({ ...resync, entry })}\n\n`;
}

type Body = unknown | ((url: URL) => unknown);

// mockApi answers /api/v1/* from a table of [pathname pattern, body] rows
// (first match wins). It records every request URL so that a test can assert
// on query parameters. Anything unmatched is a 404 with the API's error shape.
export async function mockApi(page: PWPage, table: [RegExp, Body][]): Promise<URL[]> {
  const seen: URL[] = [];
  await page.route('**/api/v1/**', (route: Route) => {
    const url = new URL(route.request().url());
    seen.push(url);
    const hit = table.find(([re]) => re.test(url.pathname));
    if (!hit) {
      return route.fulfill({ status: 404, contentType: 'application/json', body: JSON.stringify(golden('error')) });
    }
    const body = typeof hit[1] === 'function' ? (hit[1] as (u: URL) => unknown)(url) : hit[1];
    return route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(body) });
  });
  return seen;
}

const t = `/api/v1/accounts/${SLUG}`;

// defaultApi is every read endpoint answered from its golden.
export function defaultApi(): [RegExp, Body][] {
  return [
    [/\/api\/v1\/meta$/, meta],
    [/\/api\/v1\/me$/, me],
    [/\/api\/v1\/accounts$/, [accountSummary]],
    [/\/api\/v1\/queue$/, instanceQueue],
    // The instance's and an account's.
    [/\/activity$/, activity],
    [/\/problems$/, [] satisfies T.Problem[]],
    [/\/api\/v1\/analytics$/, { ...analytics, current: { ...analytics.current, medianReviewMs: null, medianMergeMs: null }, repositories: analytics.repositories.map((r) => ({ ...r, account: SLUG })), refusals: analytics.refusals.map((r) => ({ ...r, account: SLUG })) }],
    [/\/api\/v1\/usage$/, usageSeries],
    [/\/api\/v1\/pulls$/, pageOf([{ ...pull, account: SLUG }])],
    [/\/api\/v1\/admin\/accounts$/, [adminAccount]],
    [/\/api\/v1\/admin\/users$/, [adminUser]],
    [/\/api\/v1\/admin\/tokens$/, [apiToken]],
    [/\/api\/v1\/me\/tokens$/, [{ ...apiToken, owner: null }]],
    [/\/api\/v1\/admin\/instance$/, [instanceSetting]],
    [/\/api\/v1\/admin\/tools$/, toolUsage],
    [/\/api\/v1\/admin\/connections$/, [golden<T.AccountDetail>('account_detail').connection]],
    [/\/api\/v1\/admin\/setup$/, setupStatus],
    [new RegExp(`${t}/repos$`), repoPage],
    [new RegExp(`${t}/repos/alpha/one$`), repoDetail],
    [
      new RegExp(`${t}/pulls$`),
      (u: URL) => (u.searchParams.get('cursor') ? pageOf([{ ...pull, number: 8, title: 'More widgets', url: pull.url.replace(/\d+$/, '8') }]) : pageOf([pull], repoPage.nextCursor)),
    ],
    [new RegExp(`${t}/pulls/alpha/one/7$`), pullDetail],
    [new RegExp(`${t}/findings$`), pageOf([accountFinding])],
    [new RegExp(`${t}/findings/summary$`), findingSummary],
    [new RegExp(`${t}/analytics$`), analytics],
    [new RegExp(`${t}/analytics/dependencies$`), dependencyDrift],
    [new RegExp(`${t}/attention$`), { failed: 0, capped: 0, p0: 0, paused: 0 } satisfies T.Attention],
    [new RegExp(`${t}/rules$`), [rule]],
    [new RegExp(`${t}/followups$`), pageOf([followup])],
    [new RegExp(`${t}/followups/\\d+/transcript$`), transcript],
    [new RegExp(`${t}/reviews/rev-1$`), reviewDetail],
    [new RegExp(`${t}/reviews/rev-1/diff$`), diffWithHunk],
    [new RegExp(`${t}/reviews/rev-1/transcript$`), transcript],
    [new RegExp(`${t}/reviews/rev-1/raw$`), reviewRaw],
    [new RegExp(`${t}/usage$`), usageSeries],
    [new RegExp(`${t}/queue$`), [job]],
    [new RegExp(`${t}$`), golden<T.AccountDetail>('account_detail')],
  ];
}

// A write the tests answer: status and body (none for 204).
export interface Reply {
  status: number;
  body?: unknown;
}

export interface Sent {
  method: string;
  url: URL;
  body: unknown;
}

// mockWrites answers non-GET /api/v1/* requests from [method, pathname
// pattern, reply] rows (first match wins) and records each with its JSON
// body. It takes precedence over mockApi, so register it after. GETs and
// unmatched writes fall through to mockApi.
export async function mockWrites(page: PWPage, rows: [string, RegExp, Reply | ((s: Sent) => Reply)][]): Promise<Sent[]> {
  const sent: Sent[] = [];
  await page.route('**/api/v1/**', (route: Route) => {
    const req = route.request();
    const url = new URL(req.url());
    const hit = rows.find(([m, re]) => m === req.method() && re.test(url.pathname));
    if (!hit) return route.fallback();
    const raw = req.postData();
    const s: Sent = { method: req.method(), url, body: raw ? (JSON.parse(raw) as unknown) : undefined };
    sent.push(s);
    const r = typeof hit[2] === 'function' ? hit[2](s) : hit[2];
    if (r.body === undefined) return route.fulfill({ status: r.status });
    return route.fulfill({ status: r.status, contentType: 'application/json', body: JSON.stringify(r.body) });
  });
  return sent;
}

export function apiError(status: number, code: string, message: string, details?: unknown): Reply {
  return { status, body: { code, message, details } };
}
