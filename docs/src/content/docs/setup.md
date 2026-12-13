---
title: Setup
---

This guide gets kritika from a fresh installation to its first GitHub review.
You do not need a `.kritika.yaml` in your repositories. In place of the App,
declare:

- A bot for a Forgejo instance, as [Git forges](/forges/#forgejo) describes.
- A service account for a GitLab instance, as
  [Git forges](/forges/#gitlab) describes.
- A bot user for a Gitea instance, as [Git forges](/forges/#gitea)
  describes.

## Before you start

Have these ready:

- A Kubernetes cluster and Helm.
- [Postgres with VectorChord and two database roles](/database/).
- An HTTPS address, such as `https://kritika.example.com`, reachable by GitHub.
- A model provider credential. The example below uses OpenRouter.

Install kritika in its own namespace. Keep the chart's admission policy enabled.
Configure its NetworkPolicy for your DNS and database. Where available, use a
sandboxed runtime for runners, the Kubernetes Jobs that run reviews. See
[deployment security](/security/#hardening-an-install).

## Register the GitHub App

In your GitHub account or organization's **Developer settings**, create a GitHub App.

1. Enable its webhook at `https://kritika.example.com/hooks/github`.
   The final path segment must match the name under `config.apps`.
2. Set a random webhook secret.
3. Give it the permissions below. Subscribe to the listed events.
4. Generate a private key. Save the App's **client ID**.

| Permission             | Access                                                                                                          |
| ---------------------- | --------------------------------------------------------------------------------------------------------------- |
| Contents               | Read-only. Read and write for the bot to resolve finding threads, or to apply suggested fixes (`review.apply`). |
| Metadata               | Read-only.                                                                                                      |
| Pull requests          | Read and write.                                                                                                 |
| Issues                 | Read-only. Read and write for reactions on pull requests and conversation comments.                             |
| Checks                 | Read-only, optional. Show check results in reviews of pull requests from the same repository.                   |
| Commit statuses        | Read and write.                                                                                                 |
| Members (organization) | Read-only, only for GitHub sign-in that uses organization role mappings.                                        |

Subscribe to **Pull request**, **Pull request review comment**,
**Pull request review thread**, **Issue comment**, **Push** and **Repository**.
Installation events arrive automatically.

With **Checks** access, the controller reads the first page of check runs
for the reviewed commit. It sends the runner only the app name, check name
and result or current status of runs GitHub links to this pull request at
that commit. The runner token gains no permissions. Reviews proceed without
checks if the lookup fails. They neither wait for CI nor update when it
finishes.

Contents write access also permits pushing code. kritika pushes only to apply
suggested fixes, where `review.apply` is on
([applied fixes](/repository-config/#applied-fixes)). To apply fixes to files
under `.github/workflows/`, also give the App write access to **Workflows**.
If you change permissions later, each installation must approve them.

Unless you intend to serve several accounts, allow installation only on your
account. Anyone can install a public App. kritika reviews only the accounts
listed in `apps` and ignores any other installation. An admin can uninstall
such an installation from the dashboard's Connections section.

## Deploy

Create a namespace for kritika. Provision these Secrets there with your usual
secret management tool. Do not commit their values.

| Secret in this example         | Keys                                                                                           |
| ------------------------------ | ---------------------------------------------------------------------------------------------- |
| `kritika-postgres-credentials` | `uri`: owner database connection string.                                                       |
| `kritika-postgres-app`         | `uri`: application database connection string.                                                 |
| `kritika-credentials`          | `ADMIN_PASSWORD`, `OPENROUTER_API_KEY`, `GITHUB_APP_PRIVATE_KEY`, `GITHUB_APP_WEBHOOK_SECRET`. |
| `kritika-tls`                  | TLS certificate and key for your public hostname.                                              |

The [database guide](/database/#secrets-and-connection-uris) explains the connection
strings. Owner and application connections need direct or session-mode access.
kritika does not support transaction-mode pooling.

Create Helm values like these. Replace the hostname, account, client ID and
`vendor/large-model` with your own values. Adapt the configuration of the
ingress, DNS and database network to your cluster.

```yaml
config:
  webUrl: https://kritika.example.com
  auth:
    admin:
      password: { env: ADMIN_PASSWORD }
  apps:
    github:
      accounts: [your-org]
      clientId: Iv1.example
      privateKey: { env: GITHUB_APP_PRIVATE_KEY }
      webhookSecret: { env: GITHUB_APP_WEBHOOK_SECRET }
  providers:
    openrouter:
      type: openrouter
      apiKey: { env: OPENROUTER_API_KEY }
  review:
    model: openrouter/vendor/large-model

database:
  owner:
    existingSecret: kritika-postgres-credentials
  app:
    existingSecret: kritika-postgres-app

envFrom:
  - secretRef:
      name: kritika-credentials

ingress:
  enabled: true
  hosts:
    - host: kritika.example.com
      paths: [{ path: / }]
  tls:
    - hosts: [kritika.example.com]
      secretName: kritika-tls
```

The chart's NetworkPolicies, on by default, expect Postgres in the release
namespace, standard cluster DNS, and forges (such as GitHub) and models on
port 443. If yours differ, set
[`networkPolicy.postgres`](/database/#secrets-and-connection-uris),
[`networkPolicy.dns`](/security/#name-lookups) and
`networkPolicy.egressPorts`. In `networkPolicy.extraEgress`, allow what
kritika serve reaches in the cluster, such as an S3 bucket or a model
server. If the cluster reaches the internet only through a forward proxy,
see [Behind an outbound proxy](/security/#behind-an-outbound-proxy).

`networkPolicy.type: auto` renders Cilium's or Calico's own policies where
the cluster serves their API, and standard NetworkPolicies otherwise. Argo CD
passes the cluster's APIs to `helm template` for it, but plain
`helm template` needs `--api-versions` or a type set.

Install the chart using your values file:

```sh
helm upgrade --install kritika oci://ghcr.io/home-operations/charts/kritika \
  --namespace kritika --create-namespace --values my-values.yaml
```

When `config` changes, the chart restarts pods. Changes to external Secrets or
ConfigMaps need a restart or a controller such as Reloader.

## Install the App

Install the GitHub App on each account listed under `config.apps.github.accounts`.
Choose all repositories or selected repositories.

Installing the App grants access. Newly discovered repositories still need to
be enabled in the dashboard.

## Sign in

Open your public URL and sign in as `admin` with the password you supplied.

1. Open **All accounts → Accounts**. Read the setup checklist.
2. Select your account. Open **Repositories**.
3. Enable a repository that you want reviewed.

You can add [GitHub, Forgejo, Gitea, GitLab or OIDC sign-in](/configuration/#auth)
later.
[Embedding](/models/#the-embedder) is optional: it adds similar-code search
but is not needed for the first review.

## Check that it works

Open a pull request in the enabled repository. Or, as a user with write
access, comment `@<app-slug> review` on an existing one. Look for a running
review in the dashboard, then a summary comment on GitHub.

If nothing happens, go through these questions:

1. Is the repository enabled? Look at the account's Repositories page.
2. Was the webhook delivered? Open the GitHub App's recent webhook deliveries.
3. Did the job fail, or is it waiting? Open the dashboard's Queue and expand its error.

| Webhook response | Meaning                                                                 |
| ---------------- | ----------------------------------------------------------------------- |
| `202`            | Accepted. The account and repository must still be enabled for reviews. |
| `204`            | Ping received.                                                          |
| `400`, `413`     | Invalid or oversized delivery.                                          |
| `401`            | Webhook secret missing or different from GitHub's.                      |
| `404`            | App name in the URL is wrong.                                           |
| `500`            | kritika failed to queue the delivery.                                   |

For everyday use, see [reviews and commands](/reviews/).

## Without webhooks

Polling catches missed pull request updates every 10 minutes by default.
Set `config.pollInterval` to change the interval, or `0s` to disable it.
While an embedder is configured, polls also ask for the default branch of
every indexed repository that has no index job queued or running, and catch
its code index up when the branch moved, so a missed push or a failed index job does not leave the index
behind. Each ask is one API request per indexed repository. While the
connection's webhooks arrive, a poll asks once an hour: on GitHub, with 100
indexed repositories, that is 100 requests an hour against the installation's
limit of 5,000 or more. Once no webhook has arrived for `config.pollLookback`
(24h unless set), it asks at every interval, up to 600 requests an hour at
the default interval. A newly elected leader asks after its initial repository
listing, which can wait up to a minute per forge connection. These asks run
beside the pull request polls, on the same interval but a schedule of their
own, so a slow branch lookup neither holds back a pull request nor delays
the next poll. A round of asks stops at the forge's rate limit, or at the end
of its interval, and the next round past the limit's wait resumes at the
repository it stopped at. A 429 from any forge counts as its rate limit, as
do GitHub's primary and secondary limits. The next round waits until a
GitHub primary limit resets. For a GitLab 429 it waits until the later of
the `Ratelimit-Reset` still to come and the answer's `Retry-After`. For a
GitHub secondary limit, another GitHub 429, or a Forgejo or Gitea 429, it
waits for the answer's `Retry-After`. A 429 that names neither waits a
minute. A GitLab, Forgejo or Gitea connection's accounts share one credential,
so its rate limit holds back the asks of every account on that connection; a
GitHub limit holds back only the installation that hit it. Rounds
go through the repositories by name, and the round that reaches the last one
ends the sweep that the hourly ask counts from, however many rounds it took.
A round that runs out of time starts the next with the accounts it did not
reach, so one slow account does not keep the others from their turn. A
repository whose last index job ended within the hour without leaving its
index at the branch, because it failed or the repository's `.kritika.yaml`
sets `enabled: false`, is left until the hour is up. A repository whose `.kritika.yaml` turned indexing off
is asked for even at the indexed commit, so a force push back to it is not
missed.
The leader is the replica that runs the polls. A newly elected leader polls
at once, so a restart catches up on the pull requests opened, pushed to or
closed while kritika was down.

Reviews must wait for a poll, and mentions are never answered without webhooks.
Shorter intervals use more GitHub API requests.
