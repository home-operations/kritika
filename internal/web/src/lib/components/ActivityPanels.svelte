<script lang="ts">
  // What last happened, a short list for each kind of thing, in one account or
  // in every account the viewer can see (no slug).
  import type { Snippet } from 'svelte';
  import { href } from '../router.svelte';
  import { Resource } from '../resource.svelte';
  import { accountApi, pullKey, pullRoute, repoRoute } from '../links';
  import { indexTone, reviewTone, wholeNumber } from '../format';
  import type { Activity } from '../types';
  import type { Route } from '../routes';
  import StateView from './StateView.svelte';
  import ActivityRow from './ActivityRow.svelte';
  import Pill from './Pill.svelte';
  import SeverityCounts from './SeverityCounts.svelte';

  // children are further panels of the grid.
  let { slug, children }: { slug?: string; children?: Snippet } = $props();

  // A split review ends in a burst of events, and one read answers them all.
  const res = Resource.live<Activity>(() => `${slug ? accountApi(slug) : '/api/v1'}/activity`, 1000);
  $effect(() => {
    void res.load();
  });

  const pulls = (filter?: { state: 'all' }): Route => (slug ? { name: 'pulls', slug, filter } : { name: 'instancePulls', filter });
  const indexJobs = $derived<Route>(slug ? { name: 'queue', slug, filter: { kind: 'index' } } : { name: 'instanceQueue', filter: { kind: 'index' } });
</script>

{#snippet panel(id: string, title: string, empty: string, rows: Snippet<[Activity]>, count: (a: Activity) => number, all?: { route: Route; label: string })}
  <section class="panel" aria-labelledby={id}>
    <header class="panel-head"><h2 {id}>{title}</h2>{#if all}<a href={href(all.route)}>{all.label} →</a>{/if}</header>
    <StateView {res} retry={() => res.load()} isEmpty={(a) => count(a) === 0} {empty}>
      {#snippet children(a)}<ul class="activity-list">{@render rows(a)}</ul>{/snippet}
    </StateView>
  </section>
{/snippet}

{#snippet reviews(a: Activity)}
  {#each a.reviews as v (v.id)}
    <ActivityRow href={href({ name: 'review', slug: v.account, id: v.id })} title={v.pull.title || pullKey(v.pull)} detail={v.error ? `${pullKey(v.pull)} · ${v.error}` : pullKey(v.pull)} at={v.finishedAt}>
      <Pill tone={reviewTone[v.status]} label={v.status} /><SeverityCounts counts={v.findings} />
    </ActivityRow>
  {/each}
{/snippet}

{#snippet indexRuns(a: Activity)}
  {#each a.indexRuns as x (x.id)}
    <ActivityRow href={href(repoRoute(x.account, x.repository))} title={x.repository} detail={x.error || `${x.mode} · ${wholeNumber(x.chunkCount)} chunks`} at={x.finishedAt}>
      <Pill tone={indexTone[x.status]} label={x.status} />
    </ActivityRow>
  {/each}
{/snippet}

{#snippet findings(a: Activity)}
  {#each a.findings as f (f.id)}
    <ActivityRow href={href({ name: 'review', slug: f.account, id: f.reviewId, finding: f.id })} title={f.title} detail={`${pullKey(f.pull)} · ${f.path}`} at={f.firstSeenAt}>
      <span class="sev sev-{f.severity}">{f.severity}</span>
    </ActivityRow>
  {/each}
{/snippet}

{#snippet opened(a: Activity)}
  {#each a.pulls as p (`${p.account}/${pullKey(p.pull)}`)}
    <ActivityRow href={href(pullRoute(p.account, p.pull))} title={p.pull.title || pullKey(p.pull)} detail={`${pullKey(p.pull)} by ${p.author}`} at={p.openedAt}>
      {#if p.draft}<Pill label="draft" />{/if}
    </ActivityRow>
  {/each}
{/snippet}

<div class="activity-grid">
  {@render panel('recent-reviews', 'Recent reviews', 'No review has finished yet.', reviews, (a) => a.reviews.length, { route: pulls({ state: 'all' }), label: 'View all pull requests' })}
  {@render panel('recent-index-runs', 'Embedding jobs', 'No embedding job has finished yet.', indexRuns, (a) => a.indexRuns.length, { route: indexJobs, label: 'View queue' })}
  {@render panel('recent-findings', 'New findings', 'No new open findings this week.', findings, (a) => a.findings.length, slug ? { route: { name: 'findings', slug }, label: 'View all findings' } : undefined)}
  {@render panel('recent-pulls', 'New pull requests', 'No open pull requests.', opened, (a) => a.pulls.length, { route: pulls(), label: 'View open pull requests' })}
  {@render children?.()}
</div>
