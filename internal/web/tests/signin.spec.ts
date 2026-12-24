import type { Page } from '@playwright/test';
import { test, expect, DEFAULT_ME } from './fixtures';
import type { SignInProvider } from '../src/lib/types';

const SSO: SignInProvider[] = [{ name: 'oidc', type: 'oidc', displayName: 'Authentik', auto: true }];
const REPOS = '#/a/github/acme/repos';

// A backend of a kritika with one provider. login counts the trips to the
// provider, each of which lands back on the page it was asked to.
async function backend(page: Page, opts: { signedIn?: boolean; grants?: boolean } = {}) {
  const state = { signedIn: opts.signedIn ?? false, logins: [] as string[] };
  await page.route('**/api/v1/me', (route) =>
    state.signedIn ? route.fulfill({ json: DEFAULT_ME }) : route.fulfill({ status: 401, json: { code: 'unauthenticated' } }),
  );
  await page.route('**/auth/logout', (route) => { state.signedIn = false; return route.fulfill({ status: 204 }); });
  await page.route('**/auth/login/**', (route) => {
    const returnTo = new URL(route.request().url()).searchParams.get('return_to')!;
    state.logins.push(returnTo);
    state.signedIn = opts.grants ?? true;
    return route.fulfill({ status: 302, headers: { location: `/${returnTo}` } });
  });
  return state;
}

// HTTP/2 has no reason phrase, which the mocked HTTP/1.1 responses do have.
async function http2(page: Page): Promise<void> {
  await page.addInitScript(() => Object.defineProperty(Response.prototype, 'statusText', { get: () => '' }));
}

test.describe('automatic sign-in', () => {
  test('the only provider signs in by itself and returns to the page', async ({ page, mockProviders }) => {
    await mockProviders(SSO);
    const state = await backend(page);
    await page.goto(`/${REPOS}`);
    await expect(page.locator('.account-button')).toBeVisible();
    await expect(page).toHaveURL(new RegExp(`${REPOS}$`));
    expect(state.logins).toEqual([REPOS]);
  });

  test('a session that ends in an open tab signs in again', async ({ page, mockProviders }) => {
    await mockProviders(SSO);
    const state = await backend(page, { signedIn: true });
    await page.route('**/api/v1/accounts/**', (route) =>
      state.signedIn ? route.fallback() : route.fulfill({ status: 401, json: { code: 'unauthenticated' } }),
    );
    await page.goto('/');
    // Twice, since signing in once must not use up the tab's only turn.
    for (const [i, to] of [REPOS, '#/a/github/acme/queue'].entries()) {
      await expect(page.locator('.account-button')).toBeVisible();
      state.signedIn = false;
      await page.evaluate((hash) => { location.hash = hash; }, to);
      await expect.poll(() => state.logins).toHaveLength(i + 1);
      await expect(page).toHaveURL(new RegExp(`${to}$`));
    }
    expect(state.logins).toEqual([REPOS, '#/a/github/acme/queue']);
  });

  test('a sign-in that leaves no session is not tried again', async ({ page, mockProviders }) => {
    await mockProviders(SSO);
    const state = await backend(page, { grants: false });
    await page.goto('/');
    await expect(page.getByRole('link', { name: 'Authentik' })).toBeVisible();
    await page.waitForTimeout(500);
    expect(state.logins).toHaveLength(1);
  });

  test('signing out stays signed out, across a reload too', async ({ page, mockProviders }) => {
    await mockProviders(SSO);
    const state = await backend(page, { signedIn: true });
    await page.goto('/');
    await page.locator('.user-button').click();
    await page.getByRole('button', { name: 'Sign out' }).click();
    await expect(page.getByRole('link', { name: 'Authentik' })).toBeVisible();
    await page.reload();
    await expect(page.getByRole('link', { name: 'Authentik' })).toBeVisible();
    expect(state.logins).toEqual([]);
  });

  test('an only provider the server does not mark waits for a click', async ({ page, mockProviders }) => {
    await mockProviders([{ ...SSO[0]!, auto: undefined }]);
    const state = await backend(page);
    await page.goto('/');
    await expect(page.getByRole('link', { name: 'Authentik' })).toBeVisible();
    await page.waitForTimeout(300);
    expect(state.logins).toEqual([]);
  });

  // The server forgets a sign-in nobody completes within minutes, so one that
  // a background tab starts has often expired by the time its user is back.
  test('a hidden tab waits until it is shown', async ({ page, mockProviders }) => {
    await mockProviders(SSO);
    const state = await backend(page);
    await page.addInitScript(() => {
      Object.defineProperty(document, 'hidden', { configurable: true, get: () => !sessionStorage.getItem('test-shown') });
    });
    await page.goto('/');
    await expect(page.locator('.signin-card')).toBeVisible();
    await page.waitForTimeout(300);
    expect(state.logins).toEqual([]);
    await page.evaluate(() => {
      sessionStorage.setItem('test-shown', '1');
      document.dispatchEvent(new Event('visibilitychange'));
    });
    await expect(page.locator('.account-button')).toBeVisible();
    expect(state.logins).toHaveLength(1);
  });
});

// A tab can be hidden while its provider list is still loading.
for (const [name, status, body] of [
  ['the provider', 200, SSO],
  ['the proxy reload', 401, { code: 'unknown' }],
] as const) {
  test(`a tab hidden during the request does not leave for ${name} until it is shown`, async ({ page }) => {
    const state = await backend(page);
    let documents = 0;
    await page.route((url) => url.pathname === '/', (route) => { documents++; return route.fallback(); });
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    let refused = false;
    await page.route('**/auth/providers', async (route) => {
      await gate;
      if (refused) return route.fulfill({ json: SSO });
      refused = true;
      return route.fulfill({ status, json: body });
    });
    const pending = page.waitForRequest('**/auth/providers');
    const answered = page.waitForResponse('**/auth/providers');
    await page.goto('/');
    await pending;
    const setHidden = (hidden: boolean) => page.evaluate((h) => {
      Object.defineProperty(document, 'hidden', { configurable: true, get: () => h });
      document.dispatchEvent(new Event('visibilitychange'));
    }, hidden);
    await setHidden(true);
    release();
    await answered;
    await page.waitForTimeout(300);
    expect(state.logins).toEqual([]);
    expect(documents).toBe(1);
    await setHidden(false);
    await expect(page.locator('.account-button')).toBeVisible();
    expect(state.logins).toHaveLength(1);
  });
}

test.describe('a provider list that fails to load', () => {
  test('is an error, never "no providers", when the response names no reason', async ({ page }) => {
    await http2(page);
    await backend(page);
    await page.route('**/auth/providers', (route) => route.fulfill({ status: 500, json: { code: 'internal' } }));
    await page.goto('/');
    await expect(page.locator('.signin-error')).toHaveText('request failed (500)');
    await expect(page.getByText('No sign-in providers configured.')).toHaveCount(0);
    await expect(page.getByRole('button', { name: 'Reload' })).toBeVisible();
  });

  // An authenticating proxy answers a fetch with 401 once its own session
  // ends, and logs in again on a page load, which drops the URL's fragment.
  test('reloads through the proxy that refused it, and returns to the page', async ({ page }) => {
    await http2(page);
    const state = await backend(page, { signedIn: true });
    let proxied = false;
    await page.route(/\/api\/v1\/me$|\/auth\/providers$/, (route) =>
      proxied ? route.fallback() : route.fulfill({ status: 401, contentType: 'text/plain', body: 'OAuth flow failed.' }),
    );
    let documents = 0;
    await page.route((url) => url.pathname === '/', (route) => {
      if (++documents === 1) return route.fallback();
      if (proxied) return route.fallback();
      proxied = true;
      return route.fulfill({ contentType: 'text/html', body: '<script>location.replace("/?back")</script>' });
    });
    await page.goto(`/${REPOS}`);
    await expect(page.locator('.account-button')).toBeVisible();
    await expect(page).toHaveURL(new RegExp(`${REPOS}$`));
    expect(state.logins).toEqual([]);
  });

  test('reloads only once while the proxy keeps refusing', async ({ page }) => {
    await http2(page);
    await page.route(/\/api\/v1\/me$|\/auth\/providers$/, (route) => route.fulfill({ status: 401, contentType: 'text/plain', body: 'OAuth flow failed.' }));
    let documents = 0;
    await page.route((url) => url.pathname === '/', (route) => { documents++; return route.fallback(); });
    await page.goto('/');
    await expect(page.getByRole('button', { name: 'Reload' })).toBeVisible();
    await page.waitForTimeout(500);
    expect(documents).toBe(2);
    await expect(page.locator('.signin-error')).toHaveText('request failed (401)');
  });
});
