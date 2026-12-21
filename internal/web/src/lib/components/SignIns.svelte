<script lang="ts">
  // Who signed in last, for admins: the server refuses the list to anyone
  // else. It holds each user's latest sign-in, not every one.
  import { href } from '../router.svelte';
  import { Resource } from '../resource.svelte';
  import type { AdminUser } from '../types';
  import StateView from './StateView.svelte';
  import ActivityRow from './ActivityRow.svelte';

  const SHOWN = 6;
  const users = Resource.json<AdminUser[]>(() => '/api/v1/admin/users');
  $effect(() => {
    void users.load();
  });
  const signedIn = (list: AdminUser[]) => list.filter((u) => u.lastSignInAt).slice(0, SHOWN);
  const all = href({ name: 'console', page: 'users' });
</script>

<section class="panel" aria-labelledby="recent-sign-ins">
  <header class="panel-head"><h2 id="recent-sign-ins">Sign-ins</h2><a href={all}>View all users →</a></header>
  <StateView res={users} retry={() => users.load()} isEmpty={(list) => signedIn(list).length === 0} empty="No one has signed in yet.">
    {#snippet children(list)}
      <ul class="activity-list">
        {#each signedIn(list) as u (u.id)}
          <ActivityRow href={all} title={u.displayName || u.email} detail={u.signIns.map((s) => `${s.provider}: ${s.login}`).join(', ')} at={u.lastSignInAt} />
        {/each}
      </ul>
    {/snippet}
  </StateView>
</section>
