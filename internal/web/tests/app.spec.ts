import { test, expect, DEFAULT_ME, DEFAULT_PROVIDERS } from './fixtures';

test.describe('signed-out shell', () => {
  // The dashboard has no public content: a 401 from /api/v1/me on the bare
  // root, the same as on any other route, shows the sign-in page rather
  // than a public overview shell.
  test('a 401 at the bare root bounces to sign-in with providers', async ({ page, mockProviders }) => {
    await mockProviders();
    await page.route('**/api/v1/me', (route) =>
      route.fulfill({
        status: 401,
        contentType: 'application/json',
        body: JSON.stringify({ code: 'unauthorized', message: 'no session' }),
      }),
    );
    await page.goto('/');
    await expect(page).toHaveURL(/#\/signin$/);
    await expect(page.locator('.signin-card h1')).toHaveText('kritika');

    const link = page.getByRole('link', { name: 'GitHub', exact: true });
    await expect(link).toHaveAttribute('href', /return_to=%23%2F$/);
  });

  test('a 401 from the API bounces to sign-in and remembers the return path', async ({ page, mockProviders }) => {
    await mockProviders();
    await page.route('**/api/v1/me', (route) =>
      route.fulfill({
        status: 401,
        contentType: 'application/json',
        body: JSON.stringify({ code: 'unauthorized', message: 'no session' }),
      }),
    );
    await page.goto('/#/a/github/acme/repos');
    await expect(page).toHaveURL(/#\/signin$/);
    await expect(page.locator('.signin-card h1')).toHaveText('kritika');

    const link = page.getByRole('link', { name: 'GitHub', exact: true });
    await expect(link).toHaveAttribute('href', /return_to=%23%2Fa%2Fgithub%2Facme%2Frepos/);
  });

  // "#/signin/" parses as the sign-in route, so a 401 there must neither
  // loop nor record the sign-in page itself as the place to return to.
  test('a 401 on #/signin/ stays on sign-in and returns to the overview', async ({ page, mockProviders }) => {
    await mockProviders();
    await page.route('**/api/v1/me', (route) =>
      route.fulfill({
        status: 401,
        contentType: 'application/json',
        body: JSON.stringify({ code: 'unauthorized', message: 'no session' }),
      }),
    );
    await page.goto('/#/signin/');
    await expect(page.locator('.signin-card h1')).toHaveText('kritika');

    const link = page.getByRole('link', { name: 'GitHub', exact: true });
    await expect(link).toHaveAttribute('href', /return_to=%23%2F$/);
  });
});

test.describe('sign-in page', () => {
  test.beforeEach(async ({ page }) => {
    await page.route('**/api/v1/me', (route) => route.fulfill({ status: 401, json: { code: 'unauthenticated', message: 'Sign in' } }));
  });
  test('lists providers with a login link carrying the return path', async ({ page, mockProviders }) => {
    await mockProviders();
    await page.goto('/#/signin');
    const link = page.getByRole('link', { name: 'GitHub', exact: true });
    await expect(link).toContainText('GitHub');
    await expect(link).toHaveAttribute('href', /\/auth\/login\/github\?return_to=/);
  });

  test('shows an empty state when no providers are configured', async ({ page, mockProviders }) => {
    await mockProviders([]);
    await page.goto('/#/signin');
    await expect(page.locator('.signin-empty')).toHaveText('No sign-in providers configured.');
  });

  test('the admin signs in with a password and returns to where they were', async ({ page, mockProviders }) => {
    await mockProviders([{ name: 'local', type: 'local', displayName: 'Admin' }, ...DEFAULT_PROVIDERS]);
    let signedIn = false;
    await page.route('**/api/v1/me', (route) =>
      signedIn
        ? route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ ...DEFAULT_ME, admin: true }) })
        : route.fulfill({ status: 401, contentType: 'application/json', body: JSON.stringify({ code: 'unauthenticated' }) }),
    );
    let sent: unknown;
    await page.route('**/auth/local', async (route) => {
      sent = route.request().postDataJSON();
      expect(route.request().headers()['x-kritika']).toBe('1');
      signedIn = true;
      await route.fulfill({ status: 204 });
    });
    await page.goto('/#/admin');
    await expect(page).toHaveURL(/#\/signin$/);
    const form = page.getByRole('form', { name: 'Admin sign-in' });
    await form.getByLabel('Username').fill('admin');
    await form.getByLabel('Password').fill('hunter2');
    await form.getByRole('button', { name: 'Sign in' }).click();
    await expect(page).toHaveURL(/#\/admin$/);
    expect(sent).toEqual({ user: 'admin', password: 'hunter2' });
  });

  test('a wrong password says so and clears the field', async ({ page, mockProviders }) => {
    await mockProviders([{ name: 'local', type: 'local', displayName: 'Admin' }]);
    await page.route('**/auth/local', (route) =>
      route.fulfill({ status: 401, contentType: 'application/json', body: JSON.stringify({ code: 'invalid_credentials' }) }),
    );
    await page.goto('/#/signin');
    await page.getByLabel('Username').fill('admin');
    await page.getByLabel('Password').fill('wrong');
    await page.getByRole('button', { name: 'Sign in' }).click();
    await expect(page.getByRole('alert')).toHaveText('Wrong username or password.');
    await expect(page.getByLabel('Password')).toHaveValue('');
    await expect(page.locator('a.signin-provider')).toHaveCount(0);
  });

  test('shows an error state when the providers request fails', async ({ page }) => {
    await page.route('**/auth/providers', (route) =>
      route.fulfill({ status: 500, contentType: 'application/json', body: '{}' }),
    );
    await page.goto('/#/signin');
    await expect(page.locator('.signin-error')).toBeVisible();
  });
});

test.describe('signed-in shell', () => {
  test('shows the scope switcher, the scope\'s navigation and the user menu', async ({ page, signIn }) => {
    await signIn({ ...DEFAULT_ME, admin: true });
    await page.goto('/');

    await expect(page.locator('.account-button')).toHaveText('All accounts');
    await page.locator('.account-button').click();
    const scopes = page.getByRole('navigation', { name: 'Scope' });
    await expect(scopes.getByRole('link')).toHaveText(['All accounts', /^\s*github\/acme\s+github\.com$/]);
    // The forge's host tells accounts of one name on two forges apart.
    await expect(scopes.locator('.account-host')).toHaveText(['github.com']);
    await expect(scopes.getByRole('link', { name: 'All accounts' })).toHaveAttribute('aria-current', 'true');
    await page.keyboard.press('Escape');
    await expect(scopes).toBeHidden();

    // Instance destinations never lead into an account.
    const instance = page.locator('.topbar').getByRole('navigation', { name: 'Instance' }).getByRole('link');
    await expect(instance).toHaveText(['Overview', 'Pull requests', 'Queue', 'Analytics', 'Usage & costs', 'Accounts', 'Connections', 'Users', 'Settings', 'Audit log']);
    await expect(instance.first()).toHaveAttribute('aria-current', 'page');
    await expect(page.locator('.topbar').getByRole('navigation', { name: 'Sections' })).toHaveCount(0);
    for (const href of await instance.evaluateAll((els) => els.map((e) => e.getAttribute('href')))) expect(href).not.toContain('/a/');

    // An account's sections replace them once the scope is that account.
    await page.locator('.account-button').click();
    await scopes.getByRole('link', { name: 'github/acme' }).click();
    const tabs = page.locator('.topbar').getByRole('navigation', { name: 'Sections' }).locator('.section-tab');
    await expect(tabs).toHaveText(['Overview', 'Pull requests', 'Queue', 'Repositories', 'Analytics', 'Usage & costs', 'Follow-ups', 'Findings', 'Rules', 'Audit log']);
    await expect(tabs.first()).toHaveAttribute('href', '#/a/github/acme');
    await expect(page.locator('.topbar').getByRole('navigation', { name: 'Instance' })).toHaveCount(0);
    await page.goto('/');
    await expect(page.locator('.account-button')).toHaveText('All accounts');
    const bar = await page.locator('.topbar').boundingBox();
    const main = await page.locator('main.page').boundingBox();
    expect(bar && main && bar.x + bar.width <= main.x).toBe(true);
    await expect(page.locator('.user-button')).toHaveAttribute('title', DEFAULT_ME.user.displayName);

    await page.locator('.user-button').click();
    await expect(page.locator('.user-name')).toHaveText(DEFAULT_ME.user.displayName);
    await expect(page.locator('.user-email')).toHaveText(DEFAULT_ME.user.email);
  });

  test('repositories are a direct destination for members', async ({ page, signIn }) => {
    await signIn(DEFAULT_ME);
    await page.goto('/#/a/github/acme/repos');
    const nav = page.getByRole('navigation', { name: 'Sections' });
    await expect(nav.locator('[aria-current="page"]')).toHaveText('Repositories');
    await expect(nav.getByRole('link', { name: 'Audit log' })).toHaveCount(0);
    await expect(nav.getByRole('link', { name: 'Settings', exact: true })).toHaveCount(0);
  });

  test('admin settings stay distinct from account operations', async ({ page, signIn }) => {
    await signIn({ ...DEFAULT_ME, admin: true });
    await page.goto('/#/a/github/acme/repos');
    await expect(page.getByRole('navigation', { name: 'Sections' }).getByRole('link', { name: 'Audit log' })).toBeVisible();
    await page.goto('/#/admin');
    await expect(page.locator('.account-button')).toHaveText('All accounts');
    await expect(page.getByRole('navigation', { name: 'Settings sections' })).toHaveCount(0);
    // Each administration page is a tab of its own, the one shown alone current.
    for (const [hash, tab] of [['#/admin', 'Accounts'], ['#/admin/connections', 'Connections'], ['#/admin/users', 'Users'], ['#/admin/settings', 'Settings'], ['#/admin/audit', 'Audit log']]) {
      await page.goto(`/${hash}`);
      await expect(page.locator('.sections .section-tab.active')).toHaveText(tab!);
      await expect(page.locator('main h1')).toHaveText(tab!);
    }
  });

  test('global pull and queue navigation stays consistent as accounts are added', async ({ page, signIn }) => {
    const tabs = page.locator('.topbar').getByRole('navigation', { name: 'Instance' }).getByRole('link');
    await signIn(DEFAULT_ME);
    await page.goto('/');
    await expect(tabs).toHaveText(['Overview', 'Pull requests', 'Queue', 'Analytics', 'Usage & costs']);
    await signIn({ ...DEFAULT_ME, accounts: ['github/acme', 'github/globex'] });
    await page.reload();
    await expect(tabs).toHaveText(['Overview', 'Pull requests', 'Queue', 'Analytics', 'Usage & costs']);
    await expect(tabs.nth(2)).toHaveAttribute('href', '#/queue');
  });

  test('switching scope in the menu keeps the page', async ({ page, signIn }) => {
    await signIn({
      ...DEFAULT_ME,
      accounts: ['github/acme', 'github/globex'],
    });
    await page.goto('/#/a/github/acme/pulls');
    await expect(page.locator('.account-button')).toHaveText('github/acme');
    await page.locator('.account-button').click();
    await page.getByRole('navigation', { name: 'Scope' }).getByRole('link', { name: 'github/globex' }).click();
    await expect(page).toHaveURL(/#\/a\/github\/globex\/pulls$/);
    await expect(page.getByRole('navigation', { name: 'Scope' })).toBeHidden();
    await expect(page.locator('.account-button')).toHaveText('github/globex');

    // An account's queue leads to the instance's, and back to an account's.
    await page.goto('/#/a/github/globex/queue');
    await page.locator('.account-button').click();
    await page.getByRole('navigation', { name: 'Scope' }).getByRole('link', { name: 'All accounts' }).click();
    await expect(page).toHaveURL(/#\/queue$/);
    await page.locator('.account-button').click();
    await page.getByRole('navigation', { name: 'Scope' }).getByRole('link', { name: 'github/acme' }).click();
    await expect(page).toHaveURL(/#\/a\/github\/acme\/queue$/);
  });

  test('a signed-in visit to #/signin redirects to the overview', async ({ page, signIn, mockProviders }) => {
    await signIn();
    await mockProviders();
    await page.goto('/#/signin');
    await expect(page).toHaveURL(/#\/$/);
    await expect(page.locator('.signin-card')).toHaveCount(0);
    await expect(page.locator('.account-button')).toBeVisible();
  });

  test('signing out clears the shell and returns to sign-in', async ({ page, signIn }) => {
    await signIn();
    await page.route('**/auth/logout', (route) => route.fulfill({ status: 204 }));
    await page.goto('/');

    await page.locator('.user-button').click();
    await page.getByRole('button', { name: 'Sign out' }).click();

    await expect(page).toHaveURL(/#\/signin$/);
    await expect(page.locator('.account-button')).toHaveCount(0);
  });
});

test.describe('theme toggle', () => {
  test('cycles auto -> light -> dark -> auto and persists the choice', async ({ page, signIn }) => {
    await signIn();
    await page.route('**/api/v1/me/settings', (r) => r.fulfill({ status: 204 }));
    await page.goto('/');
    await page.locator('.user-button').click();
    const button = page.getByRole('button', { name: /^Theme: / });
    const currentClass = () => page.evaluate(() => document.documentElement.className);
    const stored = () => page.evaluate(() => localStorage.getItem('kritika-theme'));

    // auto, resolved against a light-scheme test environment
    await expect.poll(currentClass).toBe('light');

    await button.click();
    await expect.poll(stored).toBe('light');
    await expect.poll(currentClass).toBe('light');

    await button.click();
    await expect.poll(stored).toBe('dark');
    await expect.poll(currentClass).toBe('dark');

    await button.click();
    await expect.poll(stored).toBe('auto');
  });

  // The first paint can happen before the bundle runs, so the class
  // must not depend on it.
  test('applies the OS or stored theme without the bundle', async ({ page }) => {
    await page.route('**/assets/*.js', (route) => route.abort());
    const currentClass = () => page.evaluate(() => document.documentElement.className);
    await page.emulateMedia({ colorScheme: 'dark' });
    await page.goto('/');
    expect(await currentClass()).toBe('dark');

    await page.addInitScript(() => localStorage.setItem('kritika-theme', 'light'));
    await page.reload();
    expect(await currentClass()).toBe('light');
  });
});

test.describe('keyboard shortcuts', () => {
  test.beforeEach(async ({ signIn }) => { await signIn(); });
  test('"?" opens the help overlay; Escape closes it', async ({ page }) => {
    await page.goto('/');
    await expect(page.locator('.account-button')).toBeVisible();
    await page.keyboard.press('?');
    await expect(page.locator('.help-card h2')).toHaveText('Keyboard shortcuts');
    await expect(page.locator('.help-keys dd')).toContainText(['go to a page', 'toggle this help', 'move down or up a list', 'open the row', 'search the list', 'select a pull request']);
    await page.keyboard.press('Escape');
    await expect(page.locator('.help-card')).toHaveCount(0);
  });

  test('Ctrl/Cmd+K opens the command palette; typing filters; Enter navigates', async ({ page, signIn }) => {
    await signIn({ ...DEFAULT_ME, admin: true });
    await page.goto('/');
    await expect(page.locator('.account-button')).toBeVisible();
    await page.keyboard.press('ControlOrMeta+k');
    await expect(page.locator('.palette-input input')).toBeFocused();

    await page.keyboard.type('console');
    // The administration's sections match too, after its pages.
    await expect(page.locator('.row-title').first()).toHaveText('Accounts');

    await page.keyboard.press('Enter');
    await expect(page).toHaveURL(/#\/admin$/);
    await expect(page.locator('.palette')).toHaveCount(0);
  });

  test('the palette shows an empty state when nothing matches', async ({ page }) => {
    await page.goto('/');
    await expect(page.locator('.account-button')).toBeVisible();
    await page.keyboard.press('ControlOrMeta+k');
    await page.keyboard.type('xyz-nothing-matches');
    await expect(page.locator('.palette-empty')).toBeVisible();
  });
});

test('a stream the server refuses for a dead session sends the tab to sign-in', async ({ page, mockProviders }) => {
  await mockProviders();
  let meCalls = 0;
  await page.route('**/api/v1/me', (route) => {
    meCalls++;
    return meCalls === 1
      ? route.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify(DEFAULT_ME) })
      : route.fulfill({ status: 401, contentType: 'application/json', body: JSON.stringify({ code: 'unauthenticated', message: 'no session' }) });
  });
  let streams = 0;
  await page.route('**/api/events', (route) => {
    streams++;
    return route.fulfill({ status: 401, contentType: 'application/json', body: '{"code":"unauthenticated"}' });
  });
  await page.goto('/#/a/github/acme/repos');
  await expect(page).toHaveURL(/#\/signin$/, { timeout: 10_000 });
  await expect(page.getByRole('link', { name: 'GitHub', exact: true })).toHaveAttribute('href', /return_to=%23%2Fa%2Fgithub%2Facme%2Frepos/);
  const after = streams;
  await page.waitForTimeout(2_500);
  expect(streams).toBe(after);
});

test('the topbar says when live updates are down, and when they are back', async ({ page, signIn }) => {
  await signIn();
  let up = false;
  await page.route('**/api/events', (route) =>
    up ? route.fulfill({ status: 200, contentType: 'text/event-stream', body: '' }) : route.fulfill({ status: 503, body: '' }),
  );
  await page.goto('/');
  const live = page.locator('.topbar .live');
  await expect(live).toHaveText('Live updates on');
  await expect(live).toHaveText('Reconnecting…');
  await expect(live).toHaveAttribute('title', /^Live updates stopped at .+; this page may be out of date\.$/);

  up = true;
  // The next attempt waits out the reconnect backoff, a few seconds by now.
  await expect(live).toHaveText('Live updates on', { timeout: 10_000 });
});

test('a 401 from a page while signed in stays on sign-in', async ({ page, signIn, mockProviders }) => {
  await signIn();
  await mockProviders();
  await page.route('**/api/v1/accounts/github/acme/repos**', (route) =>
    route.fulfill({ status: 401, contentType: 'application/json', body: JSON.stringify({ code: 'unauthenticated', message: 'no session' }) }),
  );
  await page.goto('/#/a/github/acme/repos');
  await expect(page).toHaveURL(/#\/signin$/);
  await page.waitForTimeout(500);
  await expect(page).toHaveURL(/#\/signin$/);
  await expect(page.locator('.account-button')).toHaveCount(0);
});

test('the wordmark takes a review pass on load and on hover, then rests, and holds still under reduced motion', async ({ page, signIn }) => {
  await signIn();
  await page.goto('/');
  const mark = page.locator('.brand .wordmark');
  await expect(mark).toHaveText('kritika');
  await expect(mark).toHaveClass(/playing/);
  await expect(mark).not.toHaveClass(/playing/, { timeout: 3000 });
  const last = mark.locator('.letter').last();
  await page.locator('.brand').hover();
  await expect(mark).toHaveClass(/playing/);
  expect(await last.evaluate((el) => getComputedStyle(el).animationName)).toBe('letter-review');
  expect(await mark.evaluate((el) => getComputedStyle(el, '::after').animationName)).toBe('review-sweep');
  expect(await page.locator('.brand .logo').evaluate((el) => getComputedStyle(el).animationName)).toBe('logo-peek');
  await expect(mark).not.toHaveClass(/playing/, { timeout: 3000 });
  await expect(mark).toHaveText('kritika');
  await page.emulateMedia({ reducedMotion: 'reduce' });
  await page.reload();
  await expect(mark).toHaveText('kritika');
  await page.waitForTimeout(400);
  await expect(mark).not.toHaveClass(/playing/);
  await page.locator('.brand').hover();
  await page.waitForTimeout(200);
  await expect(mark).not.toHaveClass(/playing/);
});

test('the sign-in card carries the brand review pass, logo included, and keeps the name on phones', async ({ page, mockProviders }) => {
  await mockProviders();
  await page.route('**/api/v1/me', (route) =>
    route.fulfill({
      status: 401,
      contentType: 'application/json',
      body: JSON.stringify({ code: 'unauthorized', message: 'no session' }),
    }),
  );
  await page.goto('/');
  const mark = page.locator('.signin-card .brand .wordmark');
  await expect(mark).toHaveText('kritika');
  // One snapshot of the class and the animations it drives, so a slow runner
  // cannot read the styles after the pass has already rested.
  await expect
    .poll(() =>
      page.locator('.signin-card .brand').evaluate((brand) => ({
        playing: brand.querySelector('.wordmark')?.classList.contains('playing'),
        logo: getComputedStyle(brand.querySelector('.logo')!).animationName,
        line: getComputedStyle(brand.querySelector('.logo .line')!).animationName,
      })),
    )
    .toEqual({ playing: true, logo: 'logo-peek', line: 'line-read' });
  await expect(mark).not.toHaveClass(/playing/, { timeout: 3000 });
  await expect(page.locator('.signin-card h1')).toHaveText('kritika');
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(mark).toBeVisible();
  expect(await page.locator('.signin-card .brand .logo').evaluate((el) => el.getBoundingClientRect().width)).toBe(40);
});

test('the wordmark stays idle on phones and recovers when hidden mid-animation', async ({ page, signIn }) => {
  await signIn();
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto('/');
  const mark = page.locator('.brand .wordmark');
  await expect(mark).toBeHidden();
  await page.waitForTimeout(400);
  await expect(mark).not.toHaveClass(/playing/);
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.locator('.brand').hover();
  await expect(mark).toHaveClass(/playing/);
  await page.setViewportSize({ width: 390, height: 844 });
  await expect(mark).not.toHaveClass(/playing/);
  await page.mouse.move(380, 800);
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.locator('.brand').hover();
  await expect(mark).toHaveClass(/playing/);
  await expect(mark).not.toHaveClass(/playing/);
});
