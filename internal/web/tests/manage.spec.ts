import { test, expect } from './fixtures';
import type { Page } from '@playwright/test';
import * as g from './golden';
import type * as T from '../src/lib/types';

const S = g.SLUG;
const API = `/api/v1/accounts/${S}`;
const ADMIN = `#/a/${S}/admin`;

const adminMe: T.Me = { ...g.me, admin: true };
const memberMe: T.Me = { ...g.me, admin: false, accounts: [S] };

test('most used tools graph shows executions and switches period', async ({ page }) => {
  const seen = await setup(page, adminMe);
  await page.goto('/#/admin/settings');
  const panel = page.getByRole('region', { name: 'Most used tools', exact: true });
  await expect(panel).toContainText('60 executions');
  await expect(panel).toContainText('12 recorded runs');
  const rows = panel.locator('tbody tr');
  await expect(rows).toHaveCount(2);
  await expect(rows.first()).toContainText('rg');
  await expect(rows.first()).toContainText('40');
  const bars = panel.locator('.tool-bar');
  const width = async (index: number) => (await bars.nth(index).boundingBox())!.width;
  expect(await width(0)).toBeGreaterThan(0);
  expect(await width(0) / await width(1)).toBeCloseTo(2, 1);
  for (const days of [7, 90]) {
    await panel.getByRole('radio', { name: `${days} days`, exact: true }).click();
    await expect.poll(() => {
      const from = seen.filter((u) => u.pathname.endsWith('/admin/tools')).at(-1)?.searchParams.get('from');
      return from ? Math.round((Date.now() - Date.parse(from)) / 86_400_000) : 0;
    }).toBe(days);
    await expect(panel.getByRole('table')).toHaveAccessibleName(`Most used tools by executions in the last ${days} days`);
  }
});

test('most used tools graph distinguishes empty history and read failures', async ({ page }) => {
  await setup(page, adminMe, [[/\/api\/v1\/admin\/tools$/, { ...g.toolUsage, tools: [], totalExecutions: 0, recordedRuns: 0 }]]);
  await page.goto('/#/admin/settings');
  const panel = page.getByRole('region', { name: 'Most used tools', exact: true });
  await expect(panel).toContainText('No tool executions recorded in this period.');
  await expect(panel.locator('.tool-bar')).toHaveCount(0);
  await page.route('**/api/v1/admin/tools?*', (route) => route.fulfill({
    status: 500, contentType: 'application/json', body: JSON.stringify({ code: 'internal', message: 'Could not read tool usage' }),
  }));
  await panel.getByRole('radio', { name: '7 days', exact: true }).click();
  await expect(panel.getByRole('alert')).toContainText('Could not read tool usage');
  await expect(panel).not.toContainText('No tool executions recorded');
  await page.unroute('**/api/v1/admin/tools?*');
  await panel.getByRole('button', { name: 'Retry', exact: true }).click();
  await expect(panel).toContainText('No tool executions recorded in this period.');
});

async function setup(page: Page, who: T.Me, rows: [RegExp, unknown][] = []): Promise<URL[]> {
  return g.mockApi(page, [[/\/api\/v1\/me$/, who], ...rows, ...g.defaultApi()]);
}

test('an account member cannot open the audit log', async ({ page }) => {
  await setup(page, memberMe);
  await page.goto(`/${ADMIN}/audit`);
  await expect(page.getByRole('alert')).toContainText('Only an admin');
  await expect(page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Audit log' })).toHaveCount(0);
});

test('the audit log pages and expands detail', async ({ page }) => {
  const older: T.AuditEvent = { ...g.auditEvent, id: '6', action: 'review.rerun', target: 'rev-1', detail: {} };
  const seen = await setup(page, adminMe, [
    [new RegExp(`${API}/audit$`), (u: URL) => (u.searchParams.get('cursor') ? g.pageOf([older]) : g.pageOf([g.auditEvent], 'c1'))],
  ]);
  await page.goto(`/${ADMIN}/audit`);
  const rows = page.locator('table.audit tbody > tr');
  await expect(rows).toHaveCount(1);
  await expect(rows.first()).toContainText(g.auditEvent.action);
  await rows.first().getByRole('button', { name: /^Detail of/ }).click();
  await expect(page.locator('table.audit .row-preview .detail-json')).toContainText('jobId');
  await page.getByRole('button', { name: 'Load more' }).click();
  await expect(rows.filter({ hasNot: page.locator('.detail-json') })).toHaveCount(2);
  expect(seen.some((u) => u.pathname.endsWith('/audit') && u.searchParams.get('cursor') === 'c1')).toBe(true);
  await expect(page.getByRole('button', { name: 'Load more' })).toHaveCount(0);
});

test('an audit row with detail is as tall as one without, and opens its detail beneath', async ({ page }) => {
  const plain: T.AuditEvent = { ...g.auditEvent, id: '6', action: 'review.rerun', target: 'rev-1', detail: {} };
  await setup(page, adminMe, [[new RegExp(`${API}/audit$`), g.pageOf([g.auditEvent, plain])]]);
  await page.goto(`/${ADMIN}/audit`);
  const rows = page.locator('table.audit tbody > tr');
  await expect(rows).toHaveCount(2);
  const height = async (i: number) => (await rows.nth(i).boundingBox())!.height;
  expect(await height(0)).toBe(await height(1));
  await expect(rows.nth(1).getByRole('button')).toHaveCount(0);
  await rows.first().getByRole('button', { name: /^Detail of/ }).click();
  await expect(rows).toHaveCount(3);
  await expect(rows.nth(1)).toHaveClass(/row-preview/);
  await expect(rows.nth(1).locator('.detail-json')).toBeVisible();
  expect(await height(0)).toBe(await height(2));
});

test.describe('actions', () => {
  test('an admin picks pull requests and re-runs them together', async ({ page }) => {
    const second = { ...g.pull, number: 9, title: 'Second', url: g.pull.url.replace(/\d+$/, '9') };
    await setup(page, adminMe, [[new RegExp(`${API}/pulls$`), g.pageOf([g.pull, second])]]);
    const sent = await g.mockWrites(page, [
      ['POST', new RegExp(`${API}/pulls/alpha/one/7/rerun$`), { status: 202, body: g.accepted }],
      ['POST', new RegExp(`${API}/pulls/alpha/one/9/rerun$`), g.apiError(409, 'already_queued', 'a review of this head is already queued or running')],
    ]);
    await page.goto(`/#/a/${S}/pulls`);
    await expect(page.getByRole('group', { name: 'Selected pull requests' })).toHaveCount(0);
    await page.getByRole('checkbox', { name: `Select ${g.pull.repository}#7` }).check();
    await expect(page.getByRole('checkbox', { name: 'Select every pull request shown' })).toBeChecked({ indeterminate: true });
    // Space picks the row the keyboard is on.
    await page.locator('main h1').click();
    await page.keyboard.press('j');
    await page.keyboard.press('j');
    await page.keyboard.press(' ');
    const bulk = page.getByRole('group', { name: 'Selected pull requests' });
    await expect(bulk).toContainText('2 selected');
    await expect(page.getByRole('checkbox', { name: 'Select every pull request shown' })).toBeChecked();

    await bulk.getByRole('button', { name: 'Re-run…' }).click();
    const dialog = page.getByRole('dialog', { name: 'Re-run 2 pull requests?' });
    await dialog.getByRole('button', { name: 'Re-run' }).click();
    await expect.poll(() => sent.length).toBe(2);
    await expect(page.getByRole('status')).toContainText('Re-run queued for 1 pull request, 1 already queued or running');
    await expect(bulk).toHaveCount(0);

    // A pick holds under its filter only.
    await page.getByRole('checkbox', { name: `Select ${g.pull.repository}#7` }).check();
    await expect(bulk).toContainText('1 selected');
    await page.getByRole('radio', { name: 'All' }).click();
    await expect(bulk).toHaveCount(0);
    await expect(page.getByRole('checkbox', { name: `Select ${g.pull.repository}#7` })).not.toBeChecked();
  });

  test('a member has no picking on the pull list', async ({ page }) => {
    await setup(page, memberMe);
    await page.goto(`/#/a/${S}/pulls`);
    await expect(page.locator('.pull-rows .pull-row')).toHaveCount(1);
    await expect(page.getByRole('checkbox')).toHaveCount(0);
  });

  test('re-run and cancel on a review, re-run on a pull, reindex on a repository', async ({ page }) => {
    const running: T.ReviewDetail = { ...g.reviewDetail, review: { ...g.reviewDetail.review, status: 'running' } };
    await setup(page, adminMe, [[new RegExp(`${API}/reviews/rev-1$`), running]]);
    const sent = await g.mockWrites(page, [
      [
        'POST',
        new RegExp(`${API}/pulls/alpha/one/7/rerun$`),
        () =>
          sent.filter((s) => s.url.pathname.endsWith('/rerun')).length <= 1
            ? { status: 202, body: g.accepted }
            : g.apiError(409, 'already_queued', 'review job #42 failed attempt 2 of 5 and will run again: GitHub did not answer'),
      ],
      ['POST', new RegExp(`${API}/reviews/rev-1/cancel$`), g.apiError(409, 'not_cancelable', 'the review is not running')],
      ['POST', new RegExp(`${API}/repos/alpha/one/reindex$`), g.apiError(409, 'already_queued', 'a reindex is already queued for this repository')],
    ]);

    await page.goto(`/#/a/${S}/reviews/rev-1`);
    await page.getByRole('button', { name: 'Re-run' }).click();
    const dialog = page.getByRole('dialog', { name: 'Re-run the review?' });
    await expect(dialog).toBeVisible();
    // Tab stays inside the dialog, and Escape hands focus back to what opened it.
    await page.keyboard.press('Tab');
    await page.keyboard.press('Tab');
    await page.keyboard.press('Tab');
    expect(await dialog.evaluate((el) => el.contains(document.activeElement))).toBe(true);
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    await expect(page.getByRole('button', { name: 'Re-run' })).toBeFocused();
    expect(sent).toHaveLength(0);
    await page.getByRole('button', { name: 'Re-run' }).click();
    await dialog.getByRole('button', { name: 'Re-run' }).click();
    await expect(page.getByRole('status')).toContainText(`Re-run queued, job #${g.accepted.jobId}`);

    await page.getByRole('button', { name: 'Cancel review' }).click();
    const cancelDialog = page.getByRole('alertdialog');
    await expect(cancelDialog.getByRole('button', { name: 'Keep as is' })).toBeFocused();
    await cancelDialog.getByRole('button', { name: 'Cancel review' }).click();
    await expect(page.getByRole('status')).toContainText('no longer running');

    await page.goto(`/#/a/${S}/pulls/alpha/one/7`);
    await page.getByRole('button', { name: 'Re-run' }).click();
    await page.getByRole('dialog').getByRole('button', { name: 'Re-run' }).click();
    await expect.poll(() => sent.filter((s) => s.url.pathname.endsWith('/rerun')).length).toBe(2);
    await expect(page.getByRole('status')).toContainText('already queued or running');
    await expect(page.getByRole('status')).toContainText('review job #42 failed attempt 2 of 5 and will run again: GitHub did not answer');

    await page.goto(`/#/a/${S}/repos/alpha/one`);
    await page.getByRole('button', { name: 'Reindex' }).click();
    await page.getByRole('dialog').getByRole('button', { name: 'Reindex' }).click();
    // The same reindex already queued is news, not a failure.
    await expect(page.getByRole('status')).toContainText('A reindex of this repository is already queued');
  });

  test('offer a re-run of a merged or closed pull request on its page alone, and say what it does', async ({ page }) => {
    const merged: T.Pull = { ...g.pull, state: 'closed', merged: true };
    const closed: T.Pull = { ...g.pull, number: 8, url: g.pull.url.replace(/\d+$/, '8'), state: 'closed' };
    const open: T.Pull = { ...g.pull, number: 9, url: g.pull.url.replace(/\d+$/, '9') };
    await setup(page, adminMe, [
      [new RegExp(`${API}/pulls$`), g.pageOf([merged, closed, open])],
      [new RegExp(`${API}/pulls/alpha/one/7$`), { ...g.pullDetail, pull: merged }],
      [new RegExp(`${API}/reviews/rev-1$`), { ...g.reviewDetail, review: { ...g.reviewDetail.review, pullState: 'closed', pullMerged: true } }],
    ]);
    await page.goto(`/#/a/${S}/pulls?state=all`);
    const rows = page.locator('.pull-rows tr');
    await expect(rows).toHaveCount(3);
    await expect(rows.nth(0).getByRole('checkbox')).toHaveCount(0);
    await expect(rows.nth(0).getByTitle('Merged: reviewed again only when asked, from its page')).toBeVisible();
    await expect(rows.nth(1).getByTitle('Closed: reviewed only when asked, from its page')).toBeVisible();
    await page.getByRole('checkbox', { name: 'Select every pull request shown' }).check();
    await expect(page.getByRole('group', { name: 'Selected pull requests' })).toContainText('1 selected');

    const lookBack = 'Queue a look back at alpha/one#7, merged, at its last head. It sets no commit status and approves nothing.';
    for (const path of ['pulls/alpha/one/7', 'reviews/rev-1']) {
      await page.goto(`/#/a/${S}/${path}`);
      await expect(page.locator('.no-more-reviews')).toHaveText('Merged: reviewed again only when asked.');
      await page.getByRole('button', { name: 'Re-run' }).click();
      await expect(page.getByRole('dialog', { name: 'Re-run the review?' })).toContainText(lookBack);
      await page.keyboard.press('Escape');
    }
  });

  test('offer no reindex of a repository that is off', async ({ page }) => {
    await setup(page, adminMe, [[new RegExp(`${API}/repos/alpha/one$`), { ...g.repoDetail, enabled: false }]]);
    await page.goto(`/#/a/${S}/repos/alpha/one`);
    await expect(page.getByRole('button', { name: 'Repository settings', exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Reindex' })).toHaveCount(0);
  });

  test('say that a repository is no longer reached', async ({ page }) => {
    await setup(page, adminMe, [[new RegExp(`${API}/repos/alpha/one$`), { ...g.repoDetail, reached: false, enabled: false }]]);
    await page.goto(`/#/a/${S}/repos/alpha/one`);
    await page.getByRole('button', { name: 'Repository settings', exact: true }).click();
    await expect(page.getByText('no longer reached on the forge')).toBeVisible();
    await expect(page.getByRole('button', { name: 'Reindex' })).toHaveCount(0);
  });

  test('are hidden from an account member', async ({ page }) => {
    await setup(page, memberMe);
    await page.goto(`/#/a/${S}/reviews/rev-1`);
    await expect(page.locator('.page-head h1')).toBeVisible();
    await expect(page.getByRole('button', { name: 'Re-run' })).toHaveCount(0);
    await page.goto(`/#/a/${S}/repos/alpha/one`);
    await expect(page.getByRole('button', { name: 'Repository settings', exact: true })).toBeVisible();
    await expect(page.getByRole('button', { name: 'Reindex' })).toHaveCount(0);
  });
});

test.describe('configuration page', () => {
  test('shows what setup still lacks, each with what to set in the configuration', async ({ page }) => {
    const fresh: T.SetupStatus = { ...g.setupStatus, connections: [], reviewModel: '', embedding: false };
    await setup(page, adminMe, [
      [/\/api\/v1\/admin\/setup$/, fresh],
      [/\/api\/v1\/admin\/accounts$/, []],
      [/\/api\/v1\/admin\/audit$/, g.pageOf([])],
    ]);
    await page.goto('/#/admin');
    const panel = page.locator('#op-setup').locator('../..');
    await expect(panel).toContainText('0 of 4 done');
    await expect(panel.getByRole('listitem')).toHaveText([
      /A forge is connected Declare a GitHub App under apps/,
      /A repository is enabled Install the App.*then turn on a repository/,
      /A review model is set Set review.model/,
      /An embedder is set \(optional\) Set embedding/,
    ]);
    await expect(panel.locator('li.done')).toHaveCount(0);
    await expect(panel.locator('input, select, textarea')).toHaveCount(0);
  });

  test('guides an installed account with no enabled repositories to enable one', async ({ page }) => {
    await setup(page, adminMe, [
      [/\/api\/v1\/admin\/accounts$/, [{ ...g.adminAccount, live: true, repositories: 0 }]],
    ]);
    await page.goto('/#/admin');
    const step = page.locator('#op-setup').locator('../..').getByRole('listitem').filter({ hasText: 'A repository is enabled' });
    await expect(step).not.toHaveClass(/done/);
    await expect(step).toContainText('turn on a repository on its Repositories page');
  });

  test('marks each step done as the configuration covers it', async ({ page }) => {
    await setup(page, adminMe, [
      [/\/api\/v1\/admin\/accounts$/, [{ ...g.adminAccount, live: true, conflict: undefined }]],
      [/\/api\/v1\/admin\/audit$/, g.pageOf([])],
    ]);
    await page.goto('/#/admin');
    const panel = page.locator('#op-setup').locator('../..');
    await expect(panel).toContainText('Complete · 3 of 4 done');
    await panel.getByRole('button', { name: 'Steps', exact: true }).click();
    await expect(panel.locator('li.done')).toHaveCount(3);
    await expect(panel.getByRole('listitem').last()).toContainText('Set embedding');
  });

  test("lists an App's installations and uninstalls it from an account nobody serves", async ({ page }) => {
    const conn = g.golden<T.AccountDetail>('account_detail').connection;
    const path = `/api/v1/admin/connections/${conn.name}/installations`;
    const served: T.AppInstallation = { ...g.appInstallation, id: 1, account: 'alpha', accountType: 'Organization', allRepositories: true, served: true };
    let reads = 0;
    await setup(page, adminMe, [
      [/\/api\/v1\/admin\/audit$/, g.pageOf([])],
      [new RegExp(`${path}$`), () => (reads++ === 0 ? [served, g.appInstallation] : [served])],
    ]);
    const sent = await g.mockWrites(page, [['DELETE', new RegExp(`${path}/${g.appInstallation.id}$`), { status: 204 }]]);
    await page.goto('/#/admin/connections');
    const panel = page.locator('#op-connections').locator('../..');
    await expect(panel.getByRole('row').filter({ hasText: conn.name })).toContainText(conn.accounts[0]);
    await panel.getByRole('button', { name: 'Installations' }).click();
    const table = panel.getByRole('table', { name: `Installations of ${conn.name}` });
    const stranger = table.getByRole('row').filter({ hasText: g.appInstallation.account });
    await expect(stranger).toContainText('not served');
    await expect(table.getByRole('button', { name: 'Uninstall from alpha' })).toHaveCount(0);
    await stranger.getByRole('button', { name: `Uninstall from ${g.appInstallation.account}` }).click();
    const dialog = page.getByRole('alertdialog', { name: 'Uninstall the App?' });
    await expect(dialog.getByRole('button', { name: 'Keep it' })).toBeFocused();
    await page.locator('.overlay').click({ position: { x: 2, y: 2 } });
    await expect(dialog).toBeVisible();
    await dialog.getByRole('button', { name: 'Keep it' }).click();
    await expect(dialog).toBeHidden();
    expect(sent).toHaveLength(0);
    const opener = stranger.getByRole('button', { name: `Uninstall from ${g.appInstallation.account}` });
    await expect(opener).toBeFocused();
    await opener.click();
    await page.keyboard.press('Escape');
    await expect(dialog).toBeHidden();
    await expect(opener).toBeFocused();
    await opener.click();
    await dialog.getByRole('button', { name: 'Uninstall' }).click();
    await expect.poll(() => sent.length).toBe(1);
    await expect(page.getByRole('status')).toContainText(`Uninstalled from ${g.appInstallation.account}`);
    await expect(stranger).toHaveCount(0);
  });

  test("flags an App whose webhooks arrive unsigned", async ({ page }) => {
    const conn = g.golden<T.AccountDetail>('account_detail').connection;
    const later = new Date(Date.parse(conn.lastWebhookAt!) + 60_000).toISOString();
    await setup(page, adminMe, [
      [/\/api\/v1\/admin\/audit$/, g.pageOf([])],
      [/\/api\/v1\/admin\/connections$/, [{ ...conn, lastUnsignedWebhookAt: later }]],
    ]);
    await page.goto('/#/admin/connections');
    const row = page.locator('#op-connections').locator('../..').getByRole('row').filter({ hasText: conn.name });
    await expect(row).toContainText('unsigned');
    await expect(row).not.toContainText('receiving');
  });

  test('lists the instance settings read-only with their sources', async ({ page }) => {
    await setup(page, adminMe, [[/\/api\/v1\/admin\/audit$/, g.pageOf([])]]);
    await page.goto('/#/admin/settings');
    const panel = page.locator('#op-instance').locator('../..');
    const row = panel.getByRole('row').filter({ hasText: g.instanceSetting.key });
    await expect(row).toContainText(g.instanceSetting.value);
    await expect(row).toContainText('config file');
    await expect(row.locator('input, select, textarea, button')).toHaveCount(0);
    await panel.getByRole('searchbox', { name: 'Search configuration' }).fill('no matching setting');
    await expect(row).toHaveCount(0);
    await expect(panel).toContainText('No settings match these filters.');
    await panel.getByRole('button', { name: 'Clear filters' }).click();
    await panel.getByRole('combobox', { name: 'Configuration section' }).selectOption(g.instanceSetting.section);
    await expect(row).toBeVisible();
  });

  test('lists an account no connection serves without a link, and why', async ({ page }) => {
    await setup(page, adminMe, [
      [/\/api\/v1\/admin\/audit$/, g.pageOf([])],
      [/\/api\/v1\/admin\/accounts$/, [{ ...g.adminAccount, live: true, conflict: undefined }, { ...g.adminAccount, slug: 'github/beta', connection: '' }]],
    ]);
    await page.goto('/#/admin');
    const live = page.getByRole('row').filter({ hasText: S });
    await expect(live).toHaveCount(1);
    await expect(live.getByRole('link', { name: S })).toBeVisible();
    await expect(live).toContainText(g.adminAccount.connection);
    const unserved = page.getByRole('row').filter({ hasText: 'github/beta' });
    await expect(unserved).toContainText(g.adminAccount.conflict!);
    await expect(unserved.getByRole('link')).toHaveCount(0);
  });
});

test.describe('users page', () => {
  test('lists who signed in, how, and what their session reads', async ({ page }) => {
    const u = g.adminUser;
    const op: T.AdminUser = { ...u, id: 'u-2', displayName: 'Op', email: '', signIns: [{ provider: 'oidc', login: '' }], access: { admin: true, allAccounts: false, accounts: [] }, sessions: 1 };
    const gone: T.AdminUser = { ...u, id: 'u-3', displayName: 'Gone', access: null, sessions: 0, lastSignInAt: null };
    await setup(page, adminMe, [[/\/api\/v1\/admin\/users$/, [u, op, gone]]]);
    await page.goto('/#/admin/users');
    const rows = page.locator('#op-users').locator('../..').locator('tbody tr');
    await expect(rows).toHaveCount(3);
    await expect(rows.nth(0)).toContainText(u.displayName);
    await expect(rows.nth(0)).toContainText(u.email);
    await expect(rows.nth(0)).toContainText(`${u.signIns[0]!.provider}: ${u.signIns[0]!.login}`);
    await expect(rows.nth(0)).toContainText(u.access!.accounts[0]!);
    await expect(rows.nth(1).locator('.pill')).toHaveText('admin');
    await expect(rows.nth(1)).toContainText('oidc');
    await expect(rows.nth(2)).toContainText('no active session');
    await expect(rows.nth(2).getByRole('button', { name: 'Sign Gone out everywhere' })).toBeDisabled();
  });

  test('signs a user out everywhere once confirmed', async ({ page }) => {
    const u = g.adminUser;
    let signedOut = false;
    await setup(page, adminMe, [[/\/api\/v1\/admin\/users$/, () => [{ ...u, sessions: signedOut ? 0 : u.sessions, access: signedOut ? null : u.access }]]]);
    const sent = await g.mockWrites(page, [['DELETE', new RegExp(`/api/v1/admin/users/${u.id}/sessions$`), () => {
      signedOut = true;
      return { status: 204 };
    }]]);
    await page.goto('/#/admin/users');
    const button = page.getByRole('button', { name: `Sign ${u.displayName} out everywhere` });
    await button.click();
    const dialog = page.getByRole('alertdialog', { name: 'Sign out everywhere?' });
    await expect(dialog).toContainText(`every session of ${u.displayName}`);
    await expect(dialog).not.toContainText('That includes yours');
    await dialog.getByRole('button', { name: 'Keep them' }).click();
    expect(sent).toHaveLength(0);
    await button.click();
    await dialog.getByRole('button', { name: 'Sign out' }).click();
    await expect.poll(() => sent.length).toBe(1);
    await expect(page.getByRole('status')).toContainText(`Signed ${u.displayName} out everywhere`);
    await expect(page.locator('#op-users').locator('../..').locator('tbody tr').first()).toContainText('no active session');
  });

  test("lists every user's tokens with their owners, and revokes one", async ({ page }) => {
    const t = g.apiToken;
    let revoked = false;
    await setup(page, adminMe, [[/\/api\/v1\/admin\/tokens$/, () => (revoked ? [] : [t])]]);
    const sent = await g.mockWrites(page, [['DELETE', new RegExp(`/api/v1/admin/tokens/${t.id}$`), () => {
      revoked = true;
      return { status: 204 };
    }]]);
    await page.goto('/#/admin/users');
    const panel = page.getByRole('region', { name: 'API tokens' });
    const row = panel.locator('tbody tr');
    await expect(row).toContainText(t.name);
    await expect(row).toContainText(t.owner!.displayName);
    await row.getByRole('button', { name: `Revoke ${t.name}` }).click();
    await page.getByRole('alertdialog', { name: 'Revoke the token?' }).getByRole('button', { name: 'Revoke' }).click();
    await expect.poll(() => sent.length).toBe(1);
    await expect(page.getByRole('status')).toContainText(`Revoked ${t.name}`);
    await expect(panel).toContainText('No one has created a token.');
  });

  test('warns an admin that signing themselves out everywhere ends their own session', async ({ page }) => {
    const self: T.AdminUser = { ...g.adminUser, id: adminMe.user.id };
    await setup(page, adminMe, [[/\/api\/v1\/admin\/users$/, [self]]]);
    await page.goto('/#/admin/users');
    await page.getByRole('button', { name: `Sign ${self.displayName} out everywhere` }).click();
    await expect(page.getByRole('alertdialog', { name: 'Sign out everywhere?' })).toContainText('That includes yours');
  });
});

test.describe('settings search', () => {
  test('the palette finds a section of an administration page only when searching, and focuses it on its page', async ({ page }) => {
    await setup(page, adminMe, [[/\/api\/v1\/admin\/audit$/, g.pageOf([])]]);
    await page.goto('/#/');
    await page.keyboard.press('ControlOrMeta+k');
    await expect(page.locator('.palette-row').filter({ hasText: 'Admin audit log' })).toHaveCount(0);
    await page.keyboard.type('installations');
    await expect(page.locator('.palette-row')).toHaveCount(1);
    await expect(page.locator('.palette-row')).toContainText('configuration');
    await page.keyboard.press('Enter');
    await expect(page).toHaveURL(/#\/admin\/connections$/);
    await expect(page.locator('#op-connections')).toBeFocused();
  });

  test('a search names a page and the section of the same name on it apart', async ({ page }) => {
    await setup(page, adminMe, [[/\/api\/v1\/admin\/audit$/, g.pageOf([])]]);
    const errors: string[] = [];
    page.on('pageerror', (e) => errors.push(e.message));
    await page.goto('/#/');
    await page.keyboard.press('ControlOrMeta+k');
    await page.keyboard.type('connections');
    const rows = page.locator('.palette-row').filter({ hasText: 'Connections' });
    await expect(rows).toHaveCount(2);
    await expect(rows.filter({ hasText: 'configuration' })).toHaveCount(1);
    await rows.filter({ hasText: 'configuration' }).click();
    await expect(page).toHaveURL(/#\/admin\/connections$/);
    await expect(page.locator('#op-connections')).toBeFocused();
    expect(errors).toEqual([]);
  });

  test("a repository's settings filter to what matches", async ({ page }) => {
    await setup(page, adminMe);
    await page.goto(`/#/a/${S}/repos/alpha/one`);
    await page.getByRole('button', { name: 'Repository settings', exact: true }).click();
    const settings = page.locator('#repo-settings').locator('../..');
    await expect(settings.getByText('Review model')).toBeVisible();
    await settings.getByLabel('Filter settings').fill('delta');
    await expect(settings.locator('dt')).toHaveText(['Max delta files']);
    await expect(page.locator('#repo-agent').locator('../..').locator('dt')).toHaveCount(0);
    await settings.getByLabel('Filter settings').fill('vendor/');
    await expect(settings.locator('dt')).toHaveText(['Ignore']);
    await settings.getByLabel('Filter settings').fill('nothing-like-it');
    await expect(settings).toContainText('No setting matches');
  });
});

test.describe('repository switches', () => {
  const REPOS = `#/a/${S}/repos`;
  const second: T.Repository = { ...g.repoPage.items[0]!, id: 'repo-2', fullName: 'alpha/two', enabled: false };
  const repos = [new RegExp(`${API}/repos$`), g.pageOf([g.repoPage.items[0]!, second])] as [RegExp, unknown];

  test('a member sees whether a repository is on, and nothing to change it', async ({ page }) => {
    await setup(page, memberMe, [repos]);
    await page.goto(`/${REPOS}`);
    await expect(page.locator('tbody tr')).toHaveCount(2);
    await expect(page.getByRole('switch')).toHaveCount(0);
    await expect(page.getByRole('checkbox')).toHaveCount(0);
  });

  // turnable serves the repository list with each switch's last PUT applied,
  // as the server's list reflects a choice at once.
  async function turnable(page: Page, list: T.Repository[]) {
    const rows = list.map((r) => ({ ...r }));
    await setup(page, adminMe, [[new RegExp(`${API}/repos$`), () => g.pageOf(rows)]]);
    return g.mockWrites(page, [
      [
        'PUT',
        /\/turned-on$/,
        (s) => {
          const name = decodeURIComponent(s.url.pathname.split('/repos/')[1]!.replace(/\/turned-on$/, ''));
          const r = rows.find((x) => x.fullName === name)!;
          const on = (s.body as T.TurnOnRequest).on;
          Object.assign(r, { turnedOn: on, enabled: on && !r.archived });
          return { status: 204 };
        },
      ],
      ['POST', /\/reindex$/, { status: 202, body: { jobId: 9 } }],
    ]);
  }

  test('a switch turns the repository on or off, one request each', async ({ page }) => {
    const sent = await turnable(page, [g.repoPage.items[0]!, second]);
    await page.goto(`/${REPOS}`);
    const one = page.getByRole('switch', { name: 'Review and index alpha/one' });
    await expect(one).toBeChecked();
    await one.uncheck();
    await expect(page.getByRole('status')).toContainText('1 repository turned off');
    await expect(one).not.toBeChecked();
    await page.getByRole('switch', { name: 'Review and index alpha/two' }).check();
    await expect.poll(() => sent.length).toBe(2);
    expect(sent.map((s) => `${s.method} ${s.url.pathname} ${JSON.stringify(s.body)}`)).toEqual([
      `PUT ${API}/repos/alpha/one/turned-on {"on":false}`,
      `PUT ${API}/repos/alpha/two/turned-on {"on":true}`,
    ]);
    await expect(page.getByRole('switch', { name: 'Review and index alpha/two' })).toBeChecked();
  });

  test("a row's switch leaves the other rows picked for a bulk action as they are", async ({ page }) => {
    await turnable(page, [g.repoPage.items[0]!, second]);
    await page.goto(`/${REPOS}`);
    await page.getByRole('checkbox', { name: 'Select alpha/one' }).check();
    await page.getByRole('switch', { name: 'Review and index alpha/two' }).check();
    await expect(page.getByRole('status')).toContainText('1 repository turned on');
    await expect(page.getByRole('checkbox', { name: 'Select alpha/one' })).toBeChecked();
    await expect(page.getByRole('checkbox', { name: 'Select every repository shown' })).toBeChecked({ indeterminate: true });
    await expect(page.getByRole('group', { name: 'Selected repositories' })).toContainText('1 selected');
  });

  test('a fork is turned on like any repository, and an archived repository cannot be', async ({ page }) => {
    const copy: T.Repository = { ...g.repoPage.items[0]!, id: 'repo-3', fullName: 'alpha/copy', fork: true, enabled: false };
    const old: T.Repository = { ...g.repoPage.items[0]!, id: 'repo-4', fullName: 'alpha/old', archived: true, enabled: false };
    const sent = await turnable(page, [copy, old]);
    await page.goto(`/${REPOS}`);
    await expect(page.getByRole('switch', { name: 'Review and index alpha/old' })).toBeDisabled();
    await expect(page.getByRole('checkbox', { name: 'Select alpha/old' })).toHaveCount(0);
    await page.getByRole('switch', { name: 'Review and index alpha/copy' }).check();
    await expect.poll(() => sent.length).toBe(1);
    expect(sent[0]!.url.pathname).toBe(`${API}/repos/alpha/copy/turned-on`);
    expect(sent[0]!.body).toEqual({ on: true });
  });

  test('a repository no longer reached cannot be turned on', async ({ page }) => {
    const gone: T.Repository = { ...g.repoPage.items[0]!, id: 'repo-5', fullName: 'alpha/gone', reached: false, enabled: false, turnedOn: true };
    await turnable(page, [gone]);
    await page.goto(`/${REPOS}?type=unreachable`);
    await expect(page.getByText('no longer reaches these on GitHub')).toBeVisible();
    await expect(page.getByRole('switch', { name: 'Review and index alpha/gone' })).toBeDisabled();
    await expect(page.getByRole('checkbox', { name: 'Select alpha/gone' })).toHaveCount(0);
    await expect(page.getByRole('checkbox', { name: 'Select every repository shown' })).toHaveCount(0);
  });

  test('the list shows forks, archived or unreachable repositories only when asked, and an admin can resync it', async ({ page }) => {
    // The resync finds that the connection no longer reaches alpha/two, and
    // that another account of the connection changed too.
    let gone = false;
    const listed = (u: URL) => {
      const unreachable = u.searchParams.get('type') === 'unreachable';
      const rows = [g.repoPage.items[0]!, gone ? { ...second, reached: false } : second];
      return g.pageOf(rows.filter((r) => r.reached !== unreachable));
    };
    const seen = await setup(page, adminMe, [[new RegExp(`${API}/repos$`), listed]]);
    const result: T.RegisterResult = { accounts: { [S]: { added: 2, disabled: 1 }, 'github/other': { added: 5, disabled: 5 } } };
    const sent = await g.mockWrites(page, [
      ['POST', /\/api\/v1\/admin\/connections\/[^/]+\/repositories$/, () => {
        gone = true;
        return { status: 200, body: result };
      }],
    ]);
    await page.goto(`/${REPOS}`);
    const lists = () => seen.filter((u) => u.pathname.endsWith('/repos')).map((u) => u.searchParams.get('type'));
    await expect.poll(lists).toEqual([null]);
    await page.getByRole('combobox', { name: 'Type' }).selectOption('forks');
    await expect.poll(() => lists().at(-1)).toBe('forks');
    await expect(page.getByText('A fork is only reviewed and indexed once turned on here.')).toBeVisible();
    await page.getByRole('combobox', { name: 'Type' }).selectOption('archived');
    await expect.poll(() => lists().at(-1)).toBe('archived');
    await page.getByRole('combobox', { name: 'Type' }).selectOption('');

    await page.getByRole('checkbox', { name: 'Select every repository shown' }).check();
    await expect(page.getByRole('group', { name: 'Selected repositories' })).toContainText('2 selected');
    await page.getByRole('button', { name: 'Resync from GitHub' }).click();
    await expect(page.getByRole('status')).toContainText('Resynced from GitHub: 2 repositories added, 1 repository no longer reached');
    const detail = g.golden<T.AccountDetail>('account_detail');
    expect(sent.map((s) => s.url.pathname)).toEqual([`/api/v1/admin/connections/${detail.connection.name}/repositories`]);
    // alpha/two left the list, and the selection with it.
    await expect(page.getByRole('link', { name: 'alpha/two' })).toHaveCount(0);
    await expect(page.getByRole('group', { name: 'Selected repositories' })).toContainText('1 selected');
    await page.getByRole('combobox', { name: 'Type' }).selectOption('unreachable');
    await expect.poll(() => lists().at(-1)).toBe('unreachable');
    await expect(page.getByRole('switch', { name: 'Review and index alpha/two' })).toBeDisabled();
  });

  test('selected repositories are turned off together, and the ones on reindexed', async ({ page }) => {
    const sent = await turnable(page, [g.repoPage.items[0]!, second]);
    await page.goto(`/${REPOS}`);
    await page.getByRole('checkbox', { name: 'Select every repository shown' }).check();
    const bulk = page.getByRole('group', { name: 'Selected repositories' });
    await expect(bulk).toContainText('2 selected');

    await bulk.getByRole('button', { name: 'Reindex…' }).click();
    const dialog = page.getByRole('dialog', { name: 'Reindex 1 repository?' });
    await expect(dialog).toContainText('1 repository that is off is skipped.');
    await dialog.getByRole('button', { name: 'Reindex' }).click();
    await expect(page.getByRole('status')).toContainText('Reindex queued for 1 repository');
    expect(sent.map((s) => `${s.method} ${s.url.pathname}`)).toEqual([`POST ${API}/repos/alpha/one/reindex`]);

    await page.getByRole('checkbox', { name: 'Select every repository shown' }).check();
    await bulk.getByRole('button', { name: 'Turn off' }).click();
    await expect(page.getByRole('status')).toContainText('2 repositories turned off');
    expect(sent.slice(1).map((s) => `${s.url.pathname} ${JSON.stringify(s.body)}`)).toEqual([
      `${API}/repos/alpha/one/turned-on {"on":false}`,
      `${API}/repos/alpha/two/turned-on {"on":false}`,
    ]);
    await expect(page.getByRole('switch', { name: 'Review and index alpha/one' })).not.toBeChecked();
  });
});

for (const backend of ['s3', 'filesystem', 'disabled']) {
  test(`download cache summary: ${backend}`, async ({ page }) => {
    const settings: T.InstanceSetting[] = [
      { section: 'file', key: 'gatewayCacheDir', value: backend === 'disabled' ? '' : '/var/cache/kritika', source: 'file' },
      { section: 'environment', key: 'KRITIKA_GATEWAY_CACHE_STORAGE', value: backend, source: 'env' },
      { section: 'file', key: 'gatewayCacheMaxEntrySize', value: '268435456', source: 'file' },
      { section: 'file', key: 'gatewayCacheMaxSize', value: '2147483648', source: 'file' },
      { section: 'file', key: 'gatewayCacheS3Bucket', value: 'cache-bucket', source: 'file' },
      { section: 'file', key: 'gatewayCacheS3Prefix', value: 'gateway/', source: 'file' },
    ];
    await setup(page, adminMe, [[/\/api\/v1\/admin\/instance$/, settings]]);
    await page.goto('/#/admin/settings');
    const panel = page.getByRole('region', { name: 'Download cache', exact: true });
    await expect(panel).toContainText(backend === 'disabled' ? 'Disabled' : 'Enabled');
    await expect(panel.locator('.tone-ok')).toHaveCount(0);
    if (backend === 's3') {
      await expect(panel).toContainText('cache-bucket');
      await expect(panel).toContainText('gateway/');
      await expect(panel).toContainText('managed externally');
    } else if (backend === 'filesystem') {
      await expect(panel).toContainText('private to each replica');
      await expect(panel).not.toContainText('cache-bucket');
    }
    if (backend !== 'disabled') {
      await expect(panel).toContainText('256');
      await expect(panel).toContainText('Storage availability is not tested');
    }
  });
}
