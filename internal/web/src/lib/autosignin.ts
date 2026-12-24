// What the sign-in page does without being asked: leave for the provider
// that the server marks auto, and reload past a proxy that wants its own
// login first. Each happens once per tab until a session starts, so neither
// can loop. All of it is in sessionStorage, since both load a new page.
// Without storage, nothing happens unasked.
import { parse, replace } from './router.svelte';

export type Unasked = 'provider' | 'proxy';

const holdKey = (what: Unasked): string => `kritika-signin-hold-${what}`;
const RETURN_KEY = 'kritika-signin-return';

// hold keeps the page from doing what unasked. It reports whether this call
// is what did so, which makes it the caller's one turn to do it.
export function hold(what: Unasked): boolean {
  try {
    if (sessionStorage.getItem(holdKey(what))) return false;
    sessionStorage.setItem(holdKey(what), '1');
    return true;
  } catch {
    return false;
  }
}

export function release(...whats: Unasked[]): void {
  try {
    for (const what of whats) sessionStorage.removeItem(holdKey(what));
  } catch {
    // Without storage nothing is held.
  }
}

// reloadTo loads the page again at the route hash names. A login that a
// proxy interposes can lose the fragment, so the tab remembers it too.
export function reloadTo(hash: string): void {
  const to = parse(hash || '#/');
  if (to.name !== 'signin') {
    try {
      sessionStorage.setItem(RETURN_KEY, hash);
    } catch {
      // The fragment alone then has to survive the login.
    }
    replace(to);
  }
  location.reload();
}

// restoreRoute goes back to the route a reloadTo was for, unless the URL
// still names one.
export function restoreRoute(): void {
  let hash: string | null = null;
  try {
    hash = sessionStorage.getItem(RETURN_KEY);
    sessionStorage.removeItem(RETURN_KEY);
  } catch {
    // Without storage there is nothing to go back to.
  }
  if (hash && !location.hash) replace(parse(hash));
}
