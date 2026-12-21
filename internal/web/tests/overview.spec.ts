import { test, expect } from './fixtures';
import * as g from './golden';
import type { Activity, InstanceJob, InstanceQueue, JobArgs, Problem } from '../src/lib/types';

const beta = 'github/beta';
const calm = { failed: 0, capped: 0, p0: 0, paused: 0 };
const pullOf = (repository: string, number: number, title: string) => ({ ...g.activity.reviews[0]!.pull, repository, number, title });

// busy is an instance with enough going on to fill every panel.
const busy: Activity = {
  reviews: [
    ...g.activity.reviews,
    { ...g.activity.reviews[0]!, account: beta, id: 'rev-2', pull: pullOf('beta/site', 12, 'Move the asset pipeline to the new bundler and drop the old loader'), status: 'failed', error: 'the runner ended before it submitted a review', findings: { p0: 0, p1: 0, p2: 0 } },
    { ...g.activity.reviews[0]!, id: 'rev-3', pull: pullOf('alpha/one', 8, 'Update dependencies'), status: 'capped', error: "today's 50 reviews are done", findings: { p0: 0, p1: 0, p2: 0 } },
  ],
  indexRuns: [
    ...g.activity.indexRuns,
    { ...g.activity.indexRuns[0]!, account: beta, id: 'ix-2', repository: 'beta/site', status: 'failed', error: 'embed: 429 too many requests' },
  ],
  findings: [...g.activity.findings, { ...g.activity.findings[0]!, id: 'f-2', severity: 'p2', title: 'Name says less than it does' }],
  pulls: [...g.activity.pulls, { ...g.activity.pulls[0]!, account: beta, pull: pullOf('beta/site', 12, 'Move the asset pipeline to the new bundler'), author: 'grace', draft: true }],
};

const config: Problem = { account: beta, kind: 'config', error: 'the file is ignored: yaml: line 4: did not find expected key', count: 1, at: null, repository: 'beta/site' };
const poll: Problem = { account: beta, kind: 'poll', error: '401 Bad credentials', count: 1, at: g.problem.at };
const unanswered: Problem = { account: g.SLUG, kind: 'followup', error: 'model timed out', count: 1, at: g.problem.at, pull: g.problem.pull, commentId: 77 };

const quietQueue: InstanceQueue = { jobs: [], slots: [] };

test('the overview lists what last happened across the accounts, each row leading to it', async ({ page }) => {
  const seen = await g.mockApi(page, [[/\/api\/v1\/me$/, { ...g.me, admin: false }], [/\/api\/v1\/activity$/, busy], ...g.defaultApi()]);
  await page.goto('/#/');
  const panel = (name: string) => page.getByRole('region', { name, exact: true });
  const reviews = panel('Recent reviews').getByRole('listitem');
  await expect(reviews).toHaveCount(3);
  await expect(reviews.first()).toContainText('completed');
  await expect(reviews.first().getByRole('link')).toHaveAttribute('href', `#/a/${g.SLUG}/reviews/rev-1`);
  await expect(reviews.nth(1)).toContainText('beta/site#12 · the runner ended before it submitted a review');
  const index = panel('Embedding jobs').getByRole('listitem');
  await expect(index.first()).toContainText('full · 1,200 chunks');
  await expect(index.nth(1)).toContainText('embed: 429 too many requests');
  await expect(index.nth(1).getByRole('link')).toHaveAttribute('href', `#/a/${beta}/repos/beta/site`);
  await expect(panel('New findings').getByRole('listitem').first().getByRole('link')).toHaveAttribute('href', `#/a/${g.SLUG}/reviews/rev-1?finding=f-1`);
  await expect(panel('New pull requests').getByRole('listitem').nth(1)).toContainText('beta/site#12 by grace');
  await expect(panel('Embedding jobs').getByRole('link', { name: /View queue/ })).toHaveAttribute('href', '#/queue?kind=index');
  // A member is not shown, nor asks for, who signed in.
  await expect(panel('Sign-ins')).toHaveCount(0);
  expect(seen.filter((u) => u.pathname.includes('/admin/'))).toEqual([]);
});

test('an admin also sees who signed in last', async ({ page }) => {
  const never = { ...g.adminUser, id: 'u-2', displayName: 'Never Signed In', lastSignInAt: null };
  await g.mockApi(page, [[/\/api\/v1\/admin\/users$/, [g.adminUser, never]], ...g.defaultApi()]);
  await page.goto('/#/');
  const rows = page.getByRole('region', { name: 'Sign-ins', exact: true }).getByRole('listitem');
  await expect(rows).toHaveCount(1);
  await expect(rows).toContainText('Ada Lovelace');
  await expect(rows).toContainText('github: ada');
  // The account's overview is about the account, whoever reads it.
  await page.goto(`/#/a/${g.SLUG}`);
  await expect(page.getByRole('region', { name: 'Recent reviews', exact: true })).toBeVisible();
  await expect(page.getByRole('region', { name: 'Sign-ins', exact: true })).toHaveCount(0);
});

test('an account overview reads its own activity and problems', async ({ page }) => {
  const seen = await g.mockApi(page, [[/\/problems$/, [{ ...poll, account: g.SLUG }, g.problem]], ...g.defaultApi()]);
  await page.goto(`/#/a/${g.SLUG}`);
  await expect(page.getByRole('region', { name: 'New findings', exact: true }).getByRole('link', { name: /View all findings/ })).toHaveAttribute('href', `#/a/${g.SLUG}/findings`);
  const attention = page.getByRole('region', { name: 'Needs attention', exact: true });
  await expect(attention).toContainText('401 Bad credentials');
  // The account's own problem leads nowhere further from the account's page.
  await expect(attention.getByRole('link', { name: /Poll failed/ })).toHaveCount(0);
  await expect(attention.getByRole('link', { name: /Comments/ })).toHaveAttribute('href', `#/a/${g.SLUG}/reviews/rev-1`);
  for (const path of ['activity', 'problems']) {
    expect(seen.filter((u) => u.pathname.endsWith(`/${path}`)).map((u) => u.pathname)).toEqual([`/api/v1/accounts/${g.SLUG}/${path}`]);
  }
});

test('what kritika could not do needs attention, with why and where', async ({ page }) => {
  await g.mockApi(page, [
    [/\/api\/v1\/problems$/, [config, g.problem, poll, unanswered, { account: 'github/gone', kind: 'unserved', error: 'no connection serves this account', count: 1, at: null }]],
    [/\/api\/v1\/queue$/, quietQueue],
    [/\/api\/v1\/accounts$/, [{ ...g.accountSummary, attention: calm }]],
    ...g.defaultApi(),
  ]);
  await page.goto('/#/');
  const attention = page.getByRole('region', { name: 'Needs attention', exact: true });
  const row = (text: string) => attention.getByRole('link').filter({ hasText: text });
  await expect(attention.getByRole('link')).toHaveCount(5);
  await expect(row('alpha/one#7').filter({ hasText: 'Comments' })).toContainText('inline review not posted: 403');
  await expect(row('alpha/one#7').filter({ hasText: 'Comments' })).toContainText('2 times, last');
  await expect(row('the file is ignored')).toHaveAttribute('href', `#/a/${beta}/repos/beta/site`);
  await expect(row('401 Bad credentials')).toHaveAttribute('href', `#/a/${beta}`);
  await expect(row('model timed out')).toHaveAttribute('href', `#/a/${g.SLUG}/followups`);
  await expect(row('github/gone')).toHaveAttribute('href', '#/admin/connections');
  await expect(attention).not.toContainText('All clear');
});

test.describe('an unanswered comment and the job that failed to answer it', () => {
  const queued = g.instanceQueue.jobs[0]!;
  const failed = (id: number, over: Partial<InstanceJob> = {}, args: Partial<JobArgs> = {}): InstanceJob => ({
    ...queued, id, kind: 'followup', state: 'discarded', recentFailure: true, lastError: 'worker: model timed out', ...over,
    args: { ...queued.args, repository: unanswered.pull!.repository, number: unanswered.pull!.number, commentId: unanswered.commentId!, ...args },
  });
  const others = Array.from({ length: 5 }, (_, i) => failed(i + 1, {}, { commentId: 1000 + i }));
  for (const [name, jobs, listed] of [
    ['are listed once, with why', [failed(1)], false],
    ['of another account are two things', [failed(1, { account: beta })], true],
    ['of another pull request are two things', [failed(1, {}, { number: 8 })], true],
    ['of another kind of job are two things', [failed(1, { kind: 'thread' })], true],
    ['are still listed when the job is past those shown', [...others, failed(9)], true],
  ] as const) {
    test(name, async ({ page }) => {
      await g.mockApi(page, [[/\/api\/v1\/problems$/, [unanswered]], [/\/api\/v1\/queue$/, { ...quietQueue, jobs }], ...g.defaultApi()]);
      await page.goto('/#/');
      const attention = page.getByRole('region', { name: 'Needs attention', exact: true });
      await expect(attention.getByRole('link', { name: /Failed job/ }).first()).toContainText('worker: model timed out');
      await expect(attention.getByRole('link', { name: /Failed job/ })).toHaveCount(Math.min(jobs.length, 5));
      await expect(attention.getByRole('link', { name: /No reply/ })).toHaveCount(listed ? 1 : 0);
    });
  }
});

test('many problems show the newest first and the rest when asked', async ({ page }) => {
  const many = Array.from({ length: 9 }, (_, i) => ({ ...g.problem, pull: { ...g.problem.pull!, number: i + 1 } }));
  await g.mockApi(page, [[/\/api\/v1\/problems$/, many], ...g.defaultApi()]);
  await page.goto('/#/');
  const comments = page.getByRole('region', { name: 'Needs attention', exact: true }).getByRole('link', { name: /Comments/ });
  await expect(comments).toHaveCount(6);
  await page.getByRole('button', { name: 'Show 3 more' }).click();
  await expect(comments).toHaveCount(9);
});

for (const path of ['/#/', `/#/a/${g.SLUG}`]) {
  test(`an empty overview says so in each panel at ${path}`, async ({ page }) => {
    await g.mockApi(page, [
      [/\/activity$/, { reviews: [], indexRuns: [], findings: [], pulls: [] } satisfies Activity],
      [/\/api\/v1\/queue$/, quietQueue],
      [/\/queue$/, []],
      [/\/api\/v1\/accounts$/, [{ ...g.accountSummary, attention: calm }]],
      ...g.defaultApi(),
    ]);
    await page.goto(path);
    await expect(page.locator('.activity-grid')).toContainText(/No review has finished yet.*No embedding job has finished yet.*No new open findings this week.*No open pull requests/s);
    await expect(page.getByRole('region', { name: 'Needs attention', exact: true })).toContainText('All clear');
  });

  test(`problems that cannot be read never read as all clear at ${path}`, async ({ page }) => {
    await g.mockApi(page, [
      [/\/api\/v1\/queue$/, quietQueue],
      [/\/queue$/, []],
      [/\/api\/v1\/accounts$/, [{ ...g.accountSummary, attention: calm }]],
      ...g.defaultApi(),
    ]);
    let down = true;
    await page.route(/\/(problems|activity)$/, (route) => (down ? route.fulfill({ status: 500, contentType: 'application/json', body: JSON.stringify(g.golden('error')) }) : route.fallback()));
    await page.goto(path);
    const attention = page.getByRole('region', { name: 'Needs attention', exact: true });
    const retry = attention.getByRole('button', { name: 'Retry problems' });
    await expect(retry).toBeVisible();
    await expect(attention).not.toContainText('All clear');
    const reviews = page.getByRole('region', { name: 'Recent reviews', exact: true });
    await expect(reviews.getByRole('alert')).toBeVisible();
    down = false;
    await retry.click();
    await expect(attention).toContainText('All clear');
    await reviews.getByRole('button', { name: 'Retry' }).click();
    await expect(reviews.getByRole('listitem')).toHaveCount(1);
  });
}

for (const [name, width, theme] of [['desktop', 1440, 'light'], ['desktop-dark', 1440, 'dark'], ['phone', 390, 'light']] as const) {
  test(`the overview fits its screen: ${name}`, async ({ page }, testInfo) => {
    await page.setViewportSize({ width, height: 1000 });
    await page.emulateMedia({ colorScheme: theme, reducedMotion: 'reduce' });
    await g.mockApi(page, [
      [/\/api\/v1\/activity$/, busy],
      [/\/api\/v1\/problems$/, [config, g.problem, poll]],
      ...g.defaultApi(),
    ]);
    await page.goto('/#/');
    await expect(page.getByRole('region', { name: 'Sign-ins', exact: true }).getByRole('listitem')).toHaveCount(1);
    await expect(page.getByRole('region', { name: 'New findings', exact: true }).getByRole('listitem')).toHaveCount(2);
    expect(await page.locator('main').evaluate((el) => el.scrollWidth - el.clientWidth)).toBeLessThanOrEqual(1);
    const boxes = await page.locator('.activity-grid > .panel').evaluateAll((panels) => panels.map((p) => Math.round(p.getBoundingClientRect().left)));
    expect(new Set(boxes).size).toBe(width > 1100 ? 2 : 1);
    // Each row's status is beside its text, or above it, never over it.
    const overlaps = await page.locator('.overview-attention > .attention-item').evaluateAll((rows) => rows.filter((row) => {
      const [status, text] = [row.children[0]!.getBoundingClientRect(), row.children[1]!.getBoundingClientRect()];
      return status.right > text.left && status.bottom > text.top;
    }).length);
    expect(overlaps).toBe(0);
    await page.evaluate(() => document.fonts.ready);
    await page.setViewportSize({ width, height: await page.locator('.page-inner').evaluate((el) => el.scrollHeight + 140) });
    await page.screenshot({ path: testInfo.outputPath(`overview-${name}.png`) });
  });
}
