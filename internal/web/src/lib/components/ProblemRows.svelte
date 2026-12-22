<script lang="ts" module>
  import type { ProblemKind } from '../types';
  import type { Tone } from '../format';

  const KINDS: Record<ProblemKind, { label: string; tone: Tone }> = {
    inline_comments: { label: 'Comments', tone: 'danger' },
    commit_status: { label: 'Commit status', tone: 'danger' },
    approval: { label: 'Approval', tone: 'danger' },
    fixes: { label: 'Fixes', tone: 'danger' },
    summary: { label: 'Summary', tone: 'warn' },
    threads: { label: 'Threads', tone: 'warn' },
    poll: { label: 'Poll failed', tone: 'danger' },
    repository_sync: { label: 'Sync failed', tone: 'danger' },
    followup: { label: 'No reply', tone: 'danger' },
    config: { label: 'Config', tone: 'warn' },
    unserved: { label: 'Config', tone: 'warn' },
  };

  // SHOWN is how many problems show before the rest are asked for, so a forge
  // that refuses everything does not push the page away.
  const SHOWN = 6;
</script>

<script lang="ts">
  // The rows of a Needs attention panel for what kritika could not do, or
  // could not take of a configuration.
  import { href } from '../router.svelte';
  import { pullKey, pullRoute, repoRoute } from '../links';
  import { wholeNumber } from '../format';
  import type { Problem } from '../types';
  import type { Route } from '../routes';
  import Pill from './Pill.svelte';
  import Time from './Time.svelte';

  // slug is the account whose page this is, unset on the instance's.
  let { problems, slug }: { problems: Problem[]; slug?: string } = $props();

  let all = $state(false);
  const shown = $derived(all ? problems : problems.slice(0, SHOWN));

  // target is where a problem is looked into: nowhere further for an account's
  // own on that account's page.
  function target(p: Problem): { route: Route; label: string } | undefined {
    if (p.kind === 'unserved') return { route: { name: 'console', page: 'connections' }, label: 'View connections' };
    if (p.kind === 'followup') return { route: { name: 'followups', slug: p.account }, label: 'View follow-ups' };
    if (p.reviewId) return { route: { name: 'review', slug: p.account, id: p.reviewId }, label: 'View review' };
    if (p.pull) return { route: pullRoute(p.account, p.pull), label: 'View pull request' };
    if (p.repository) return { route: repoRoute(p.account, p.repository), label: 'View repository' };
    return slug ? undefined : { route: { name: 'account', slug: p.account }, label: 'View account' };
  }
</script>

{#snippet content(p: Problem)}
  <Pill tone={KINDS[p.kind].tone} label={KINDS[p.kind].label} />
  <span class="min-w-0">
    <strong>{p.pull ? pullKey(p.pull) : (p.repository ?? p.account)}</strong>
    <span class="muted text-ui-sm line-clamp-2 wrap-anywhere" title={p.error}>{p.error}</span>
    {#if p.at}<span class="muted text-ui-sm">{p.count > 1 ? `${wholeNumber(p.count)} times, last ` : ''}<Time iso={p.at} /></span>{/if}
  </span>
{/snippet}

{#each shown as p, i (i)}
  {const to = $derived(target(p))}
  {#if to}
    <a class="attention-item" href={href(to.route)}>{@render content(p)}<span class="attention-action text-accent text-ui-sm">{to.label} →</span></a>
  {:else}
    <div class="attention-item">{@render content(p)}</div>
  {/if}
{/each}
{#if shown.length < problems.length}
  <div class="attention-item"><button class="btn btn-small justify-self-start" onclick={() => (all = true)}>Show {wholeNumber(problems.length - shown.length)} more</button></div>
{/if}
