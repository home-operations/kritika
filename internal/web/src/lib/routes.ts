// Pure, rune-free route parsing/serialization for the hash router. Kept out
// of router.svelte.ts, which needs the .svelte.ts extension because of its
// `$state` rune. Tooling that does not go through Svelte's compiler can then
// import these functions, for example a plain Playwright test.
//
//   #/                                        overview (account picker / landing)
//   #/signin                                  sign-in page
//   #/admin[/<page>]                          instance administration: its accounts, or a ConsolePage
//   #/pulls[?<filter>]                       pull requests across accounts
//   #/queue[?<filter>]                       the queue of every account
//   #/analytics[?days=1|7|90]                analytics across accounts
//   #/usage[?<filter>]                       usage/cost across accounts
//   #/settings                                the viewer's own settings
//   #/a/<slug>                              account overview (slug is <forge>/<name>)
//   #/a/<slug>/analytics[?days=1|7|90]       account analytics
//   #/a/<slug>/repos[?<filter>]              account's repo list
//   #/a/<slug>/repos/<owner>/<repo>           one repo
//   #/a/<slug>/pulls[?<filter>]               account's pull list (filter is a PullFilter)
//   #/a/<slug>/pulls/<owner>/<repo>/<n>       one pull request
//   #/a/<slug>/reviews/<id>[/<tab>]           one review, optional tab
//   #/a/<slug>/reviews/<id>?finding=<id>      one review, at one of its findings
//   #/a/<slug>/findings[?<filter>]            account's findings (filter is a FindingFilter)
//   #/a/<slug>/rules                          the files reviews read
//   #/a/<slug>/queue[?<filter>]              run queue
//   #/a/<slug>/usage[?<filter>]              usage/cost dashboard
//   #/a/<slug>/followups                      follow-up tracker
//   #/a/<slug>/admin[/<section>]              an account's settings: its configuration or audit log
//
// Segments round-trip through encodeURIComponent/decodeURIComponent, so a
// slug/owner/repo/id/section containing a literal "/" or other reserved
// character survives href() -> parse(). A single trailing slash is
// tolerated: "#/a/<slug>/repos/" parses exactly like "#/a/<slug>/repos".
// href() never produces one, but a bookmark or typed URL can. Any other
// malformation falls back to that account's overview once a slug is parsed,
// and to the global overview otherwise. That includes when the malformation
// is what prevents the slug itself from being parsed (for example,
// "#/a//acme"). The other malformations are an empty non-trailing segment
// (for example, "#/a//repos"), more than one trailing slash, and an undecodable
// percent-escape. Extra trailing segments beyond what a route shape accepts
// are also malformed.

import type { DismissSource, FindingStatus, ReviewStatus, Severity, Category, UsageGroup } from './types';
import { SEVERITIES, CATEGORIES } from './format';

export const REVIEW_TABS = ['summary', 'diff', 'activity', 'conversation', 'timeline', 'raw', 'usage'] as const;

// The instance administration's pages beside its accounts, #/admin itself.
export const CONSOLE_PAGES = ['connections', 'users', 'settings', 'audit'] as const;
export type ConsolePage = (typeof CONSOLE_PAGES)[number];
export type ReviewTab = (typeof REVIEW_TABS)[number];

function isReviewTab(v: string | undefined): v is ReviewTab {
  return v !== undefined && (REVIEW_TABS as readonly string[]).includes(v);
}

// A pull request's last review is never a skipped one, so skipped is not an outcome to filter by.
export const PULL_OUTCOMES: readonly ReviewStatus[] = ['running', 'prepared', 'completed', 'superseded', 'capped', 'failed', 'canceled'];

// PullFilter is the pull list's filters, carried in the hash's query so a
// filtered list can be linked and comes back with Back. A field is present
// only when it differs from the default: open pulls, any last review
// outcome, every repository and author, no search. is narrows to those
// with automatic reviews paused, or a P0 finding in the last review.
export interface PullFilter {
  state?: 'closed' | 'all';
  outcome?: ReviewStatus;
  is?: 'paused' | 'p0';
  repo?: string;
  author?: string;
  q?: string;
}

// pullFilter drops the fields of f that are a default, so each filter has
// one Route and one URL. It returns undefined when nothing is left.
export const PULL_IS = ['paused', 'p0'] as const;

export function pullFilter(f: { state?: string; outcome?: string; is?: string; repo?: string; author?: string; q?: string }): PullFilter | undefined {
  const out: PullFilter = {};
  if (f.state === 'closed' || f.state === 'all') out.state = f.state;
  const outcome = PULL_OUTCOMES.find((o) => o === f.outcome);
  if (outcome) out.outcome = outcome;
  const is = PULL_IS.find((i) => i === f.is);
  if (is) out.is = is;
  if (f.repo) out.repo = f.repo;
  if (f.author) out.author = f.author;
  if (f.q) out.q = f.q;
  return Object.keys(out).length ? out : undefined;
}

// FindingFilter is the findings list's filters, in the hash's query like a
// PullFilter's. A field is present only when it narrows the list.
// dismissed narrows to the findings that source dismissed, and path to those
// under a path. pr narrows to those whose pull request stands so, and is to
// those whose comment drew a 👎.
export interface FindingFilter {
  severity?: Severity;
  category?: Category;
  status?: FindingStatus;
  dismissed?: DismissSource;
  repo?: string;
  rule?: string;
  agent?: string;
  path?: string;
  pr?: FindingPull;
  is?: 'downvoted';
  q?: string;
}

// FindingPull is how a finding's pull request stands: open, merged, or
// closed without merging.
export type FindingPull = 'open' | 'merged' | 'closed';

export const FINDING_STATUSES: readonly FindingStatus[] = ['open', 'addressed', 'dismissed'];
export const DISMISS_SOURCES: readonly DismissSource[] = ['command', 'resolved', 'conceded'];
export const FINDING_PULLS: readonly FindingPull[] = ['open', 'merged', 'closed'];
export const FINDING_IS = ['downvoted'] as const;

// findingFilter drops the fields of f that match everything. It returns
// undefined when nothing is left.
export function findingFilter(f: {
  severity?: string;
  category?: string;
  status?: string;
  dismissed?: string;
  repo?: string;
  rule?: string;
  agent?: string;
  path?: string;
  pr?: string;
  is?: string;
  q?: string;
}): FindingFilter | undefined {
  const out: FindingFilter = {};
  const severity = SEVERITIES.find((s) => s === f.severity);
  if (severity) out.severity = severity;
  const category = CATEGORIES.find((c) => c === f.category);
  if (category) out.category = category;
  const status = FINDING_STATUSES.find((s) => s === f.status);
  if (status) out.status = status;
  const dismissed = DISMISS_SOURCES.find((s) => s === f.dismissed);
  if (dismissed) out.dismissed = dismissed;
  if (f.repo) out.repo = f.repo;
  if (f.rule) out.rule = f.rule;
  if (f.agent) out.agent = f.agent;
  if (f.path) out.path = f.path;
  const pr = FINDING_PULLS.find((p) => p === f.pr);
  if (pr) out.pr = pr;
  const is = FINDING_IS.find((i) => i === f.is);
  if (is) out.is = is;
  if (f.q) out.q = f.q;
  return Object.keys(out).length ? out : undefined;
}

export interface UsageFilter {
  days?: '1' | '7' | '30' | '90';
  group?: UsageGroup;
  metric?: 'cost' | 'tokens';
  billing?: 'all' | 'chatgpt';
  repo?: string;
  model?: string;
}

export function usageFilter(f: Record<string, string | undefined>, instance = false): UsageFilter | undefined {
  const out: UsageFilter = {};
  if (f.days === '1' || f.days === '7' || f.days === '90') out.days = f.days;
  const groups: UsageGroup[] = ['hour', 'week', 'model', 'repo', 'role', 'review', 'account'];
  const group = groups.find((g) => g === f.group && (instance || g !== 'account'));
  if (group) out.group = group;
  if (f.metric === 'tokens') out.metric = f.metric;
  if (f.billing === 'chatgpt') out.billing = f.billing;
  if (f.repo !== undefined) out.repo = f.repo;
  if (f.model !== undefined) out.model = f.model;
  return Object.keys(out).length ? out : undefined;
}

export interface QueueFilter {
  state?: 'attention' | 'running' | 'waiting' | 'finished';
  // kind narrows the queue to index jobs, or to the runs: reviews,
  // follow-ups and thread changes.
  kind?: 'index' | 'runs';
  q?: string;
}
export function queueFilter(f: Record<string, string | undefined>): QueueFilter | undefined {
  const out: QueueFilter = {};
  if (f.state === 'attention' || f.state === 'running' || f.state === 'waiting' || f.state === 'finished') out.state = f.state;
  if (f.kind === 'index' || f.kind === 'runs') out.kind = f.kind;
  if (f.q) out.q = f.q;
  return Object.keys(out).length ? out : undefined;
}

export interface RepoFilter { type?: 'forks' | 'public' | 'archived' | 'unreachable'; q?: string }
export function repoFilter(f: Record<string, string | undefined>): RepoFilter | undefined {
  const out: RepoFilter = {};
  if (f.type === 'forks' || f.type === 'public' || f.type === 'archived' || f.type === 'unreachable') out.type = f.type;
  if (f.q) out.q = f.q;
  return Object.keys(out).length ? out : undefined;
}

export interface AnalyticsFilter { days?: '1' | '7' | '90' }
export function analyticsFilter(f: Record<string, string | undefined>): AnalyticsFilter | undefined {
  return f.days === '1' || f.days === '7' || f.days === '90' ? { days: f.days } : undefined;
}

export type Route =
  | { name: 'overview' }
  | { name: 'signin' }
  | { name: 'console'; page?: ConsolePage }
  | { name: 'instancePulls'; filter?: PullFilter }
  | { name: 'analytics'; slug: string; filter?: AnalyticsFilter }
  | { name: 'instanceQueue'; filter?: QueueFilter }
  | { name: 'instanceAnalytics'; filter?: AnalyticsFilter }
  | { name: 'instanceUsage'; filter?: UsageFilter }
  | { name: 'preferences' }
  | { name: 'account'; slug: string }
  | { name: 'repos'; slug: string; filter?: RepoFilter }
  | { name: 'repo'; slug: string; owner: string; repo: string }
  | { name: 'pulls'; slug: string; filter?: PullFilter }
  | { name: 'pull'; slug: string; owner: string; repo: string; number: number; run?: string; tab?: ReviewTab; finding?: string }
  // finding is the id of the finding the summary scrolls to.
  | { name: 'review'; slug: string; id: string; tab?: ReviewTab; finding?: string }
  | { name: 'findings'; slug: string; filter?: FindingFilter }
  | { name: 'rules'; slug: string }
  | { name: 'queue'; slug: string; filter?: QueueFilter }
  | { name: 'usage'; slug: string; filter?: UsageFilter }
  | { name: 'followups'; slug: string }
  | { name: 'admin'; slug: string; section?: string };

const PULL_NUMBER = /^\d+$/;

// segments splits the part of the hash after "#/" on "/" and decodes each
// piece. A single trailing slash (exactly one trailing empty segment) is
// tolerated and dropped, so it decodes identically to the same hash without
// it. Any other malformation stops decoding right there: an empty
// non-trailing segment, more than one trailing slash, or an undecodable
// percent-escape. `ok` is then false and `parts` holds only what decoded
// cleanly before the bad segment. A caller can still recover a slug that was
// fully parsed before the malformation struck.
function segments(hash: string): { parts: string[]; ok: boolean } {
  const stripped = hash.replace(/^#\/?/, '');
  if (stripped === '') return { parts: [], ok: true };
  const raw = stripped.split('/');
  if (raw.length > 1 && raw[raw.length - 1] === '') raw.pop();
  const decoded: string[] = [];
  for (const part of raw) {
    if (part === '') return { parts: decoded, ok: false };
    try {
      decoded.push(decodeURIComponent(part));
    } catch {
      return { parts: decoded, ok: false };
    }
  }
  return { parts: decoded, ok: true };
}

// parseAccountRoute handles everything under #/a/<forge>/<name>/... , where
// the account's slug is "<forge>/<name>". Anything malformed past the slug,
// including an extra trailing segment, falls back to that account's overview
// rather than the global overview. A bad deep link still lands the user
// in-account.
function parseAccountRoute(slug: string, rest: string[], query: URLSearchParams): Route {
  const [section, ...tail] = rest;
  switch (section) {
    case undefined: {
      const filter = analyticsFilter(Object.fromEntries(query));
      return filter ? { name: 'analytics', slug, filter } : { name: 'account', slug };
    }
    case 'analytics':
      if (tail.length === 0) {
        const filter = analyticsFilter(Object.fromEntries(query));
        return { name: 'analytics', slug, ...(filter ? { filter } : {}) };
      }
      break;
    case 'repos':
      if (tail.length === 0) {
        const filter = repoFilter(Object.fromEntries(query));
        return { name: 'repos', slug, ...(filter ? { filter } : {}) };
      }
      if (tail.length === 2) return { name: 'repo', slug, owner: tail[0]!, repo: tail[1]! };
      break;
    case 'pulls':
      if (tail.length === 0) {
        const filter = pullFilter(Object.fromEntries(query));
        return filter ? { name: 'pulls', slug, filter } : { name: 'pulls', slug };
      }
      if (tail.length === 3 && PULL_NUMBER.test(tail[2]!)) {
        return { name: 'pull', slug, owner: tail[0]!, repo: tail[1]!, number: Number(tail[2]),
          ...(query.get('run') ? { run: query.get('run')! } : {}),
          ...(isReviewTab(query.get('tab') ?? undefined) ? { tab: query.get('tab') as ReviewTab } : {}),
          ...(query.get('finding') ? { finding: query.get('finding')! } : {}),
        };
      }
      break;
    case 'reviews':
      if (tail.length === 1) {
        const finding = query.get('finding');
        return finding ? { name: 'review', slug, id: tail[0]!, finding } : { name: 'review', slug, id: tail[0]! };
      }
      if (tail.length === 2) {
        const finding = query.get('finding');
        return { name: 'review', slug, id: tail[0]!, tab: isReviewTab(tail[1]) ? tail[1] : undefined, ...(finding ? { finding } : {}) };
      }
      break;
    case 'findings':
      if (tail.length === 0) {
        const filter = findingFilter(Object.fromEntries(query));
        return filter ? { name: 'findings', slug, filter } : { name: 'findings', slug };
      }
      break;
    case 'rules':
      if (tail.length === 0) return { name: 'rules', slug };
      break;
    case 'queue':
      if (tail.length === 0) {
        const filter = queueFilter(Object.fromEntries(query));
        return { name: 'queue', slug, ...(filter ? { filter } : {}) };
      }
      break;
    case 'usage':
      if (tail.length === 0) {
        const filter = usageFilter(Object.fromEntries(query));
        return filter ? { name: 'usage', slug, filter } : { name: 'usage', slug };
      }
      break;
    case 'followups':
      if (tail.length === 0) return { name: 'followups', slug };
      break;
    case 'admin':
      if (tail.length === 0) return { name: 'admin', slug };
      if (tail.length === 1) return { name: 'admin', slug, section: tail[0] };
      break;
  }
  return { name: 'account', slug };
}

export function parse(hash: string): Route {
  const q = hash.indexOf('?');
  const { parts, ok } = segments(q < 0 ? hash : hash.slice(0, q));
  const slug = parts[0] === 'a' && parts[1] !== undefined && parts[2] !== undefined ? `${parts[1]}/${parts[2]}` : undefined;
  if (!ok) {
    // The malformation struck before a slug was parsed: nothing to
    // fall back into but the global overview. Once a slug WAS parsed, the
    // malformation is downstream of it (a bad section, an empty segment,
    // extra segments, ...). Fall back to that account's own overview
    // instead.
    return slug ? { name: 'account', slug } : { name: 'overview' };
  }
  if (parts.length === 0) return { name: 'overview' };
  if (parts.length === 1 && parts[0] === 'signin') return { name: 'signin' };
  if (parts.length === 1 && parts[0] === 'admin') return { name: 'console' };
  if (parts.length === 2 && parts[0] === 'admin') {
    const page = CONSOLE_PAGES.find((p) => p === parts[1]);
    if (page) return { name: 'console', page };
  }
  if (parts.length === 1 && parts[0] === 'pulls') {
    const filter = pullFilter(Object.fromEntries(new URLSearchParams(q < 0 ? '' : hash.slice(q + 1))));
    return { name: 'instancePulls', ...(filter ? { filter } : {}) };
  }
  if (parts.length === 1 && parts[0] === 'queue') {
    const filter = queueFilter(Object.fromEntries(new URLSearchParams(q < 0 ? '' : hash.slice(q + 1))));
    return { name: 'instanceQueue', ...(filter ? { filter } : {}) };
  }
  if (parts.length === 1 && parts[0] === 'analytics') {
    const filter = analyticsFilter(Object.fromEntries(new URLSearchParams(q < 0 ? '' : hash.slice(q + 1))));
    return { name: 'instanceAnalytics', ...(filter ? { filter } : {}) };
  }
  if (parts.length === 1 && parts[0] === 'usage') {
    const filter = usageFilter(Object.fromEntries(new URLSearchParams(q < 0 ? '' : hash.slice(q + 1))), true);
    return { name: 'instanceUsage', ...(filter ? { filter } : {}) };
  }
  if (parts.length === 1 && parts[0] === 'settings') return { name: 'preferences' };
  if (slug) return parseAccountRoute(slug, parts.slice(3), new URLSearchParams(q < 0 ? '' : hash.slice(q + 1)));
  return { name: 'overview' };
}

// slugPath is an account slug, "<forge>/<name>", as two path segments.
export function slugPath(slug: string): string {
  const i = slug.indexOf('/');
  return i < 0 ? encodeURIComponent(slug) : `${encodeURIComponent(slug.slice(0, i))}/${encodeURIComponent(slug.slice(i + 1))}`;
}

function querySuffix(filter: object | undefined): string {
  const query = new URLSearchParams(Object.entries(filter ?? {})).toString();
  return query ? `?${query}` : '';
}

export function href(r: Route): string {
  const s = (v: string) => encodeURIComponent(v);
  switch (r.name) {
    case 'overview':
      return '#/';
    case 'signin':
      return '#/signin';
    case 'console':
      return r.page ? `#/admin/${r.page}` : '#/admin';
    case 'instancePulls':
      return `#/pulls${querySuffix(r.filter)}`;
    case 'analytics':
      return `#/a/${slugPath(r.slug)}/analytics${querySuffix(r.filter)}`;
    case 'instanceQueue':
      return `#/queue${querySuffix(r.filter)}`;
    case 'instanceAnalytics':
      return `#/analytics${querySuffix(r.filter)}`;
    case 'instanceUsage':
      return `#/usage${querySuffix(r.filter)}`;
    case 'preferences':
      return '#/settings';
    case 'account':
      return `#/a/${slugPath(r.slug)}`;
    case 'repos':
      return `#/a/${slugPath(r.slug)}/repos${querySuffix(r.filter)}`;
    case 'repo':
      return `#/a/${slugPath(r.slug)}/repos/${s(r.owner)}/${s(r.repo)}`;
    case 'pulls':
      return `#/a/${slugPath(r.slug)}/pulls${querySuffix(r.filter)}`;
    case 'pull':
      return `#/a/${slugPath(r.slug)}/pulls/${s(r.owner)}/${s(r.repo)}/${r.number}${querySuffix({ ...(r.run ? { run: r.run } : {}), ...(r.tab ? { tab: r.tab } : {}), ...(r.finding ? { finding: r.finding } : {}) })}`;
    case 'review':
      if (r.tab) return `#/a/${slugPath(r.slug)}/reviews/${s(r.id)}/${s(r.tab)}${r.finding ? `?finding=${s(r.finding)}` : ''}`;
      return `#/a/${slugPath(r.slug)}/reviews/${s(r.id)}${r.finding ? `?finding=${s(r.finding)}` : ''}`;
    case 'findings':
      return `#/a/${slugPath(r.slug)}/findings${querySuffix(r.filter)}`;
    case 'rules':
      return `#/a/${slugPath(r.slug)}/rules`;
    case 'queue':
      return `#/a/${slugPath(r.slug)}/queue${querySuffix(r.filter)}`;
    case 'usage':
      return `#/a/${slugPath(r.slug)}/usage${querySuffix(r.filter)}`;
    case 'followups':
      return `#/a/${slugPath(r.slug)}/followups`;
    case 'admin':
      return r.section ? `#/a/${slugPath(r.slug)}/admin/${s(r.section)}` : `#/a/${slugPath(r.slug)}/admin`;
  }
}
