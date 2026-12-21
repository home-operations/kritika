// Shared review alerts for the account and instance overviews.
import type { Attention, Job, MonthUsage, Problem } from './types';
import type { PullFilter } from './routes';
import { wholeNumber, type Tone } from './format';

// The open pull requests that want a look, by why, each with the pull
// request list's filter that shows exactly them.
export const WANTS: readonly { key: keyof Attention; tone: Tone; label: string; why: string; filter: PullFilter }[] = [
  { key: 'failed', tone: 'danger', label: 'failed', why: 'whose last review failed', filter: { outcome: 'failed' } },
  { key: 'capped', tone: 'warn', label: 'capped', why: 'whose last review hit a limit', filter: { outcome: 'capped' } },
  { key: 'p0', tone: 'danger', label: 'P0', why: 'whose last review found a P0', filter: { is: 'p0' } },
  { key: 'paused', tone: 'muted', label: 'paused', why: 'whose automatic reviews are paused', filter: { is: 'paused' } },
];

// JOBS_SHOWN is how many jobs an overview lists before its queue has the rest.
export const JOBS_SHOWN = 5;

// PROBLEM_POLL_MS is how often the overviews read the problems again: a poll
// that fails, or works again, sends no event.
export const PROBLEM_POLL_MS = 60_000;

// unlisted is problems without the unanswered comments whose job is among
// jobs, the ones that the page shows. A comment's id is only its forge's, so
// the job must be of the same pull request. An account's own queue names no
// account.
export function unlisted(problems: Problem[], jobs: (Job & { account?: string })[]): Problem[] {
  const answers = (j: Job & { account?: string }, p: Problem) =>
    j.kind === 'followup' && (j.account ?? p.account) === p.account && j.args.repository === p.pull?.repository && j.args.number === p.pull.number && j.args.commentId === p.commentId;
  return problems.filter((p) => p.kind !== 'followup' || !jobs.some((j) => answers(j, p)));
}

// A cap is close from nine tenths of it, where the Spend page's meter
// turns red.
const NEAR = 0.9;

// nearCaps says each of the account's caps that is close or reached.
export function nearCaps(u: MonthUsage): string[] {
  const out: string[] = [];
  if (u.tokensPerMonth && u.tokens >= u.tokensPerMonth * NEAR) {
    out.push(`${Math.floor((u.tokens / u.tokensPerMonth) * 100)}% of the month's tokens are spent`);
  }
  if (u.reviewsPerDay && u.reviewsToday >= u.reviewsPerDay * NEAR) {
    out.push(`${wholeNumber(u.reviewsToday)} of today's ${wholeNumber(u.reviewsPerDay)} reviews are done`);
  }
  return out;
}
