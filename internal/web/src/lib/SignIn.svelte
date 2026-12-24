<script lang="ts">
  import { onMount } from 'svelte';
  import Logo from './Logo.svelte';
  import Wordmark from './Wordmark.svelte';
  import { basePath } from './base';
  import { getJSON, sendJSON, signinState, ApiError } from './api.svelte';
  import { session } from './session.svelte';
  import { hold, release, reloadTo } from './autosignin';
  import { describe } from './manage';
  import Icon from './Icon.svelte';
  import { mdiLogin, githubIcon, gitlabIcon } from './icons';
  import type { Me, SignInProvider } from './types';

  // auto lets the page leave for a provider unasked. It is off while
  // the session check failed for a reason that signing in does not fix.
  let { auto = true }: { auto?: boolean } = $props();

  let providers = $state<SignInProvider[]>([]);
  let error = $state<string | undefined>(undefined);
  let loading = $state(true);
  let leavingFor = $state<string | undefined>(undefined);

  const local = $derived(providers.find((p) => p.type === 'local'));
  const redirects = $derived(providers.filter((p) => p.type !== 'local'));

  let user = $state('');
  let password = $state('');
  let signingIn = $state(false);
  let localError = $state<string | undefined>(undefined);

  let mounted = true;
  onMount(() => {
    void load();
    return () => { mounted = false; };
  });

  // shown resolves once the tab is visible. The server and a proxy in front
  // of it each forget a login that nobody completes within minutes, so one
  // that a background tab starts is often dead by the time its user is back.
  function shown(): Promise<void> {
    return new Promise((resolve) => {
      const check = (): void => {
        if (document.hidden) return;
        document.removeEventListener('visibilitychange', check);
        resolve();
      };
      document.addEventListener('visibilitychange', check);
      check();
    });
  }

  // The tab can be hidden again during the request, so each way of leaving
  // the page waits once more, and takes its one turn only then.
  async function load(): Promise<void> {
    await shown();
    try {
      providers = await getJSON<SignInProvider[]>('/auth/providers');
    } catch (err) {
      // kritika lists its providers to anyone, so a 401 is from a proxy in
      // front of it whose own login ended. Only a page load renews that.
      if (err instanceof ApiError && err.status === 401) {
        await shown();
        if (!mounted) return;
        if (hold('proxy')) {
          reloadTo(signinState.returnTo);
          return;
        }
      }
      error = describe(err);
      loading = false;
      return;
    }
    release('proxy');
    const to = providers.find((p) => p.auto);
    if (auto && to) {
      await shown();
      if (!mounted) return;
      if (hold('provider')) {
        leavingFor = to.displayName;
        // Not a history entry, so that "back" does not land here and leave again.
        location.replace(loginHref(to));
        return;
      }
    }
    loading = false;
  }

  function iconFor(type: SignInProvider['type']): string {
    switch (type) {
      case 'github':
        return githubIcon;
      case 'gitlab':
        return gitlabIcon;
    }
    return mdiLogin;
  }

  function loginHref(p: SignInProvider): string {
    const returnTo = signinState.returnTo || '#/';
    return `${basePath}/auth/login/${encodeURIComponent(p.name)}?return_to=${encodeURIComponent(returnTo)}`;
  }

  // The shell sends a signed-in user back to where the 401 bounced them
  // from, so loading the session is all a successful sign-in needs.
  async function signIn(e: SubmitEvent): Promise<void> {
    e.preventDefault();
    signingIn = true;
    localError = undefined;
    try {
      await sendJSON<void>('POST', '/auth/local', { user, password });
      session.me = await getJSON<Me>('/api/v1/me');
    } catch (err) {
      password = '';
      if (err instanceof ApiError && err.code === 'invalid_credentials') localError = 'Wrong username or password.';
      else if (err instanceof ApiError && err.code === 'too_many_attempts') localError = 'Too many failed attempts. Try again later.';
      else localError = describe(err);
    } finally {
      signingIn = false;
    }
  }
</script>

<svelte:head><title>Sign in · kritika</title></svelte:head>

<div class="signin flex items-center justify-center min-h-dvh bg-canvas">
  <div class="signin-card flex flex-col items-center gap-1.5 w-[min(320px,_90vw)] py-8 px-7 bg-panel border border-solid border-line rounded-[10px] text-center">
    <div class="brand flex flex-col items-center gap-1.5">
      <Logo size={40} />
      <h1 aria-label="kritika"><Wordmark /></h1>
    </div>
    <p class="signin-sub mt-0 mx-0 mb-3 text-muted text-ui-md">Sign in to continue</p>

    {#if loading}
      <p class="signin-empty m-0 text-muted text-ui-md" role="status">{leavingFor ? `Signing in with ${leavingFor}…` : 'Loading sign-in options…'}</p>
    {:else if error !== undefined}
      <p class="signin-error mt-0 mx-0 mb-2 text-ui-md text-danger" role="alert">{error}</p>
      <button class="btn" onclick={() => reloadTo(signinState.returnTo)}>Reload</button>
    {:else if providers.length === 0}
      <p class="signin-empty m-0 text-muted text-ui-md">No sign-in providers configured.</p>
    {:else}
      {#if local}
        <form class="signin-local flex flex-col gap-2.5 w-full text-left" aria-label="{local.displayName} sign-in" onsubmit={signIn}>
          <label class="field flex flex-col gap-1 text-ui-sm min-w-0">
            <span>Username</span>
            <input autocomplete="username" required bind:value={user} />
          </label>
          <label class="field flex flex-col gap-1 text-ui-sm min-w-0">
            <span>Password</span>
            <input type="password" autocomplete="current-password" required bind:value={password} />
          </label>
          <div aria-live="assertive">{#if localError}<p class="signin-error m-0 text-ui-md text-danger" role="alert">{localError}</p>{/if}</div>
          <button class="btn btn-primary signin-provider justify-center py-2" type="submit" disabled={signingIn}>
            {signingIn ? 'Signing in…' : 'Sign in'}
          </button>
        </form>
      {/if}
      {#if redirects.length > 0}
        {#if local}<p class="signin-or my-1.5 mx-0 text-muted text-ui-sm">or</p>{/if}
        <div class="signin-providers flex flex-col gap-2 w-full">
          {#each redirects as p (p.name)}
            <a class="btn signin-provider justify-center py-2" href={loginHref(p)}>
              <Icon path={iconFor(p.type)} size={16} />
              {p.displayName}
            </a>
          {/each}
        </div>
      {/if}
    {/if}
  </div>
</div>
