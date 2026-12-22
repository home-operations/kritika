---
title: Confidence and approvals
---

These features are optional and off by default:

- **Confidence scoring** asks a second model how ready a pull request is to merge.
- **Gating** fails the commit status when the score is too low.
- **Automatic approval** posts an approval on the forge when the review meets your policy.

Scoring can run without gating or approvals. Approvals can also work without
a score. This example enables all three: it requires at least 4 out of 5 and
approves changes rated at most medium risk:

```yaml
review:
  approve:
    risk: medium
confidence:
  model: openrouter/other-vendor/model
  threshold: 4
  gate: true
```

Use a model from a provider you configured. This configuration belongs under
Helm's `config`, or at the root of the application configuration file.

## The score

The scorer reads:

- The pull request description and diff
- The versions the change moves
- The findings and the review summary
- kritika's record of the review's run: the sources it read, the commands it
  ran or failed to run, and the parts of a split review that went unreviewed

It returns the risk of the change, whether it has a concern of its own, how
much depends on each dependency the change moves, and a reason. A model from
a different vendor can provide a second opinion. kritika derives the score,
from **0 to 5**, from the findings and that answer:

- If the scorer says the change must not merge in any form, the score is **0**.
- Otherwise, several **P0** findings, or one in a change the scorer rates critical, set it to **1**. A floor from `confidence.floors` raises the risk only, never the score.
- Otherwise, a **P0** finding sets it to **2**.
- Otherwise, a **P1** finding sets it to **3**.
- Otherwise, a concern of the scorer's own sets it to **4**.
- Otherwise it is **5**. **P2** findings do not reduce it by themselves.
- Dismissed findings stop counting at the next review.

When evidence backs a concern, the scorer can raise it. Two things do not
count as a concern by themselves: what the summary says merging sets off,
and post-deployment checks. kritika lists for the scorer the versions the
change moves that none of the sources the review recorded names, by the
version or by the dependency. Such a version is not shown read: if neither
the description carries its release notes nor a checked line covers what
its step changes, that is a prerequisite nothing shows was met. A line that
moves no dependency, such as an address, needs none.

Scoring uses tokens and adds cost. The scorer has no tools and sees only the
supplied prompt. Since there are no tool outputs to leave room for, the
prompt can take twice the agent's `agent.prompt` budget. It is capped at
96,000 tokens, but is never less than the `agent.prompt` budget itself. A
diff cut to fit names the files it does not show. kritika tells the scorer
to rate those files by their paths and say so.

The scorer can also answer without a usable result. The answer can reach
[`tuning.worker.confidenceMaxOutputTokens`](/configuration/#tuningworker)
(8192), which cuts it off, or it can have the wrong form. kritika then asks
once more. That second call goes to `confidence.fallback` if you set it, and
to the confidence model otherwise. Both calls use tokens and add cost.

If retries, `confidence.fallback` and the second call fail, the review
remains unscored. The scorer gets two minutes for all its calls. That time
includes the wait for a model slot. Once the account's `tokensPerMonth` is
spent, the scorer is not called and the review remains unscored.

## The commit status

| Configuration             | Result after a completed review                             |
| ------------------------- | ----------------------------------------------------------- |
| No confidence model       | Success, regardless of findings.                            |
| Scoring enabled, gate off | Shows the score and passes.                                 |
| Scoring enabled, gate on  | Fails below the threshold. Errors if no score is available. |

A pull request that [`confidence.when`](#only-some-pull-requests) leaves out
is reviewed as if no confidence model were set: it is not scored, and the
gate does not hold it. A `when` block in place of `gate: true` gates only
the pull requests that one of its conditions holds for. Any other pull
request shows its score and passes.

To block merging, also make **Kritika / Review** a required check on the forge.
The risk reaches this check only through the score: a P0 finding in a change
the scorer rates critical scores 1. A high-risk change can pass its score gate
without receiving an automatic approval.

## Approvals

Set `review.approve: true` to enable approvals. A block enables them too,
and sets what an approval allows:

```yaml
review:
  approve:
    findings: none
    risk: medium
```

| Configuration        | Approves when…                                                                                                          |
| -------------------- | ----------------------------------------------------------------------------------------------------------------------- |
| No confidence model  | No open finding is more severe than `findings`.                                                                         |
| Confidence model set | The score meets `confidence.threshold`, the risk is at most `risk`, and no open finding is more severe than `findings`. |

`findings` is the most severe finding that a review can leave open and still
be approved. With `p2`, the default, P2 findings do not withhold approval.
With `none`, any open finding withholds it. P2 findings take nothing off the
score, so `none` applies with or without a confidence model. A finding stays
open until a later review finds it fixed or someone
[dismisses it](/reviews/#findings).

`risk` is the highest [risk](#risk) that a change can be rated and still be
approved, `low` unless set. Only a confidence score rates a risk, so without
a confidence model `risk` has no effect.

These reviews do not approve:

- an unscored review, when a confidence model is configured
- a split review whose parts did not all get reviewed
- a review of a head that the pull request moved on from while the review
  ran
- a review of a change to a file that configures kritika
- a review of a pull request that kritika committed suggested fixes to,
  unless `review.approve.applied` allows it and a confidence score passes
  ([applied fixes](/repository-config/#applied-fixes))

The files that configure kritika are these:

- `.kritika.yaml`
- the rule file directories, `.agents/rules` and `.claude/rules`
- the skill directories in `skills.paths`
- the rule files, the comment templates, the agent files and the context
  files that the configuration names

A review reads most of these files from the merge base. It reads the
context files from the head of the pull request. After the pull request
merges, its changes to these files apply to every later review. A person
must approve it. A rename counts by both of its names. No setting turns
this off.

A later review that no longer qualifies withdraws kritika's approval. That
includes a review that finds that a reviewer requested changes. On its own, a
change request withdraws nothing until that later review. Reviews of merged
or closed pull requests neither approve nor withdraw an approval.

The summary says **Approved** or **Not approved**. **Not approved** gives a
reason, and so does **Approved** when no confidence score decided it. A
[clean review](/reviews/#the-summary-comment) says "Approved" at the end of
its one line. A
repository's `.kritika.yaml` can turn approvals on or off, add
conditions of its own, and lower `findings` and `risk`.

The approval on the forge has no text of its own. A withdrawal gives its
reason on the forge. After kritika approves a pull request, what a later
head that qualifies gets depends on the forge:

| Forge             | A head that qualifies after an earlier approval                                                                                                                                                        |
| ----------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------ |
| GitHub            | The earlier approval stays while GitHub counts the pull request as approved. If the base branch dismisses stale approvals or requires approval of the most recent push, kritika approves the new head. |
| GitLab            | The earlier approval stays if the project keeps approvals after a push. Otherwise kritika approves the new head.                                                                                       |
| Forgejo and Gitea | kritika approves each head.                                                                                                                                                                            |

An approval that stays names an older commit. The commit status is on the
head that kritika last judged, and the summary names the last reviewed
commit.

### Only some pull requests

These configuration keys narrow scoring, the gate and approval to the pull
requests that one of their conditions holds for:

- `confidence.when` narrows scoring.
- A `when` block in place of `confidence.gate: true` narrows the gate.
- A `when` block in place of `review.approve: true` narrows approval.

Each is a list of conditions, as a [rule's](/repository-config/#rules) is:
an `expr` over [`pr`](/repository-config/#include-and-exclude-recipes) with
an optional `name`. To score every pull request, gate only Renovate's, and
approve only its small bumps:

```yaml
confidence:
  threshold: 4
  gate:
    when:
      - name: renovate
        expr: pr.headRef.startsWith("renovate/")
review:
  approve:
    when:
      - name: small bumps
        expr: pr.bot && pr.labels.exists(l, l.name in ["type/patch", "type/minor", "type/digest"])
```

To score Renovate's pull requests alone instead, move the condition to
`confidence.when` and write `gate: true`. This saves the scorer's calls on
the rest.

- kritika compiles and smoke-tests a condition when the configuration
  loads. One that fails to evaluate does not hold. These conditions cannot
  read `pr.lines`. Only trigger conditions and a `review.agents` entry's
  `when` can.
- A `gate` block must list at least one condition. An `approve` block must
  set `when`, `findings`, `risk` or `applied`, and none of them can be empty. `true` gates or approves every pull
  request the review allows, and `false` none.
- The gate's conditions, like `confidence.when`, are judged as the review
  starts.
- Approval's conditions are judged as the review is posted, so a label
  added while the review ran counts. A pull request they do not hold for is
  never approved, whatever its review found. kritika dismisses any approval
  that it gave that pull request. Otherwise, its summary says nothing about
  approval.
- `pr.bot` describes who opened the pull request, not who pushed to it.
  When the review allows it, a commit that someone else pushes onto a bot's
  branch is approved as the bot's own commit is.
- A repository's `confidence.gate` replaces the admin's, conditions and
  all, since a repository can already turn the gate off.
- A repository's `.kritika.yaml` adds conditions that must hold beside the
  admin's, and its `approve: true` keeps the admin's conditions, `findings`
  and `risk`. Take a
  pull request that the file's `confidence.when` alone leaves unscored.
  Where a confidence model is set, even a model that the file sets itself,
  kritika does not approve that pull request. The file can narrow scoring,
  but it can never lift the risk policy by doing so.
- If a pull request is closed by the time approval's conditions are judged,
  kritika neither approves it nor withdraws its approval.

## Risk

Risk describes the damage that a change can cause if something was missed.
It controls automatic approval, independently of the confidence score.

| Risk       | Typical impact                                                                                                                                                                                       |
| ---------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `low`      | Documentation, tests, formatting or small changes that leave behavior alone.                                                                                                                         |
| `medium`   | Routine application changes that a revert can undo.                                                                                                                                                  |
| `high`     | Breaking changes to something other systems depend on, expanded access, or a removed or weakened check on what runs or who gets in, such as signature verification or an authentication requirement. |
| `critical` | Data loss, exposed secrets, administrative access or outages a revert cannot quickly fix, that the change itself causes once it merges and deploys.                                                  |

The scorer rates what merging and deploying the change does, not what it
makes possible later. Damage that a later change, a later removal or a
person's deliberate action does as intended is the risk of that step. For
example, documentation that describes a destructive command, or a new
resource that removes nothing, is not critical for what could follow it. A
defect stays the change's own: an action that damages more than it says
rates by that damage, even if only an administrator runs it.

Dependency updates are rated by both the version step and the dependency's
reach. kritika reads the step from the versions the diff moves. The scorer
says what stops working when each dependency fails, not how many files name
it: only what the dependency serves, or only what is observed about the rest,
as monitoring and exporters are (`standalone`); other workloads (`shared`);
or the whole system, as the network layer, storage, DNS, the gateway, the
deployment pipeline and secrets are (`central`). If the line moves no
dependency, such as an address or a version in prose, the scorer says
`none`. The two set the least risk the change is rated:

| Step                                                                       | `standalone` | `shared` | `central` |
| -------------------------------------------------------------------------- | ------------ | -------- | --------- |
| major                                                                      | `medium`     | `high`   | `high`    |
| minor, or a new digest under a tag that names no version, such as `latest` | `low`        | `medium` | `medium`  |
| minor, under 1.0                                                           | `medium`     | `medium` | `medium`  |
| patch, or a new digest of the same version                                 | `low`        | `low`    | `medium`  |

The scorer rates the risk above that floor by what the update does. An
update whose release notes show no change in behavior that the repository
uses adds nothing above its floor, so it rates `low` where the floor is
`low`: the rollout or restart that every update causes never raises it by
itself. Breaking release notes raise the rating. A bot author or a description that calls the
update safe never lowers it below its step. If a step held the rating,
the summary names that step after the reason, unless a floor from
`confidence.floors` holds the rating higher still. The step is read from the
versions the scorer's list holds. If the list is cut, the scorer rates the
versions past its end in the risk it gives.

The scorer is also told how the last merged pull request that moved the
same dependency was rated: the step it moved by, the reach the scorer gave
it and, if that pull request moved that one version and nothing else, the
risk it rated, with its reason. It keeps that reach, and that risk for a
step no bigger, unless the release notes show something the rating did not
account for. kritika identifies a dependency by the file and the line that
moves it, with the version blanked, and by the `name:` line above it when
the diff shows one, so nothing is configured and a dependency's history
starts with its first merged update. Two lines of one file that name
nothing but a version, with no `name:` line in the diff's context above
them, share an identity: a change that moves both gets no history for them.
The history is read from reviews under the current instructions: changing
`confidence.instructions` starts it afresh.

Admins can add local guidance with `confidence.instructions`, for example:

```yaml
confidence:
  instructions: anything under db/migrations is critical
```

Repository configuration cannot change these instructions or raise the allowed risk.

The instructions guide the scorer. `confidence.floors` binds it. Each risk
level lists globs. A change that touches a matching path is rated at least
that level, whatever the scorer says. After the reason, the summary says
which path held the rating there:

```yaml
confidence:
  floors:
    critical: ["db/migrations/**"]
    high: ["charts/**", ".github/workflows/**"]
```

A floor never lowers a rating, and a change rated higher than its floor keeps
that rating. Floors apply to every path the change touches, deleted files
included, and to a renamed file by both of its names. They apply again to
the score an unchanged patch carries, so a floor set after a review holds
on the next rebase.

A repository's `.kritika.yaml` can list floors of its own, for the paths
that matter in its layout. They add to the admin's, and the higher level
holds for a path that both name. The file cannot lower or remove an admin's
floor. Its floors are read from the merge base, as the rest of the file is,
so a pull request cannot change the floors of its own review
([repository settings](/repository-config/#confidence)).

A later push normally keeps the earlier risk rating unless the change's impact
changes. The scorer is also told whether a review of the pull request has had
a concern of its own. A concern about a prerequisite outside the repository, one that nothing
in the pull request can show met, lowers the score once: later reviews name it
in the reason, but do not take the score to 4 for it again, unless the change
depends on more of it. These trigger a fresh rating:

- manual re-runs
- re-runs of the same commit
- changes to scoring instructions
- a rating a floor held

## Settings reference

| Key                       | Default                            | What                                                                                                                                                                                                                 | From a `.kritika.yaml`                     |
| ------------------------- | ---------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- | ------------------------------------------ |
| `confidence.model`        | none: nothing is scored            | the model that scores, a `<provider>/<model>` held to the same providers as `review.model`                                                                                                                           | replaces                                   |
| `confidence.fallback`     | none                               | the model that takes the scorer's call when the confidence model fails ([fallback](/models/#fallback))                                                                                                               | replaces                                   |
| `confidence.effort`       | the provider's                     | how hard the scorer, and the fallback that takes its call, reasons ([effort](/models/#effort))                                                                                                                       | replaces                                   |
| `confidence.threshold`    | 5                                  | the score approvals need, and a gated commit status                                                                                                                                                                  | replaces, either way                       |
| `confidence.gate`         | off                                | `true` fails the commit status under the threshold, so it can be a required check. A `when` block gates only the pull requests one of its conditions holds for ([only some pull requests](#only-some-pull-requests)) | replaces, either way                       |
| `confidence.when`         | none: every pull request is scored | conditions, one of which a pull request must hold for to be scored ([only some pull requests](#only-some-pull-requests))                                                                                             | adds conditions that must hold as well     |
| `confidence.instructions` |                                    | the admin's guidance to the scorer on [rating risk](#risk) in your code                                                                                                                                              | the admin's alone                          |
| `confidence.floors`       | none                               | globs by risk level: a change touching a matching path is rated at least that level, whatever the scorer says ([risk](#risk))                                                                                        | adds floors. The higher level holds        |
| `review.approve.findings` | `p2`                               | the most severe finding that a review can leave open and still be approved: `p2` or `none` ([approvals](#approvals))                                                                                                 | can only lower it. A higher one is dropped |
| `review.approve.risk`     | `low`                              | the highest [risk](#risk) that a change can be rated and still be approved ([approvals](#approvals))                                                                                                                 | can only lower it. A higher one is dropped |
| `review.approve.applied`  | off                                | `true` approves a pull request that kritika committed suggested fixes to, where a confidence score passes as well ([applied fixes](/repository-config/#applied-fixes))                                               | can only turn it off                       |
