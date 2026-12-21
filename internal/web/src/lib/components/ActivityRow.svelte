<script lang="ts">
  // One row of a list of recent activity: what it was, where, and when, with
  // its status (children) before the time. The whole row is the link.
  import type { Snippet } from 'svelte';
  import Time from './Time.svelte';

  let { href, title, detail, at, children }: { href: string; title: string; detail: string; at: string | null; children?: Snippet } = $props();
</script>

<li>
  <a class="activity-row" {href}>
    <span class="min-w-0">
      <strong class="block truncate font-semibold" {title}>{title}</strong>
      <span class="block truncate text-muted text-ui-sm" title={detail}>{detail}</span>
    </span>
    <span class="flex items-center gap-1.5">{@render children?.()}</span>
    <Time iso={at} />
  </a>
</li>
