# GitHub API rate limits

Each reconcile of a `WarmRunnerPolicy` reads GitHub with the token in
`spec.github.auth.secretRef`. A policy reconciles once per
`spec.queueRule.pollInterval` (30s by default, or 5 minutes when it sets
`spec.githubAppRef`), and also when a matching webhook arrives.

| Request | Read by | Used for |
|---|---|---|
| Runs with status `queued` and `in_progress` | Demand poller, predictor | Queue depth, predicted floor |
| Jobs of each of those runs | Demand poller, predictor | Queue depth, predicted floor |
| Runs with status `pending`, `requested` and `waiting`, and their jobs | Predictor | Predicted floor |
| Runs created in the activity window | Activity sampler | Activity floor |
| Workflow file at a run's commit | Predictor, activity sampler | Predicted and activity floors |

Queue depth is reported in `status.lastQueueDepth` and
`warmrunners_queue_depth`. It does not change the floor, but a failed demand
read stops the controller from changing the floor.

The activity sampler makes no requests while a policy's webhook events supply
the activity signal. Setting `spec.predictor.enabled` or
`spec.activity.enabled` to `false` removes that reader's requests.

## Quotas

| Token type | Requests per hour |
|---|---|
| Personal access token (classic or fine-grained) | 5,000, shared by all of the user's tokens |
| GitHub App installation | 5,000, rising with repositories and users to 12,500 |
| GitHub App installation on GitHub Enterprise Cloud | 15,000 |
| Unauthenticated | 60 (do not use) |

See [GitHub's rate limits](https://docs.github.com/en/rest/using-the-rest-api/rate-limits-for-the-rest-api).

## What warmrunners costs

With the predictor and activity sampler enabled, a reconcile sends:

- 7 run listings, one per status, with `queued` and `in_progress` read twice
- 1 listing of recently created runs
- 1 jobs request per active run, or 2 for a run that starts during the reconcile
- 1 workflow file request per commit and file that is not in the cache for that
  token

The demand poller and the predictor share the jobs responses. The predictor
reads `queued` and `in_progress` again, because a run that changes status during
the reconcile would otherwise be missed. It sends the ETag that the demand
poller has just received, so an unchanged listing is free.

Listings return up to 100 entries. The demand poller requests further pages of
`queued` and `in_progress` runs, and of their jobs, when a page is full.

Not every request uses quota. Listings are conditional requests, and GitHub
[does not count](https://docs.github.com/en/rest/using-the-rest-api/best-practices-for-using-the-rest-api)
an authorized request that returns `304 Not Modified` against the primary rate
limit. So a policy pays for what changed since its last reconcile, plus one
listing of recent runs every 5 minutes, when the start of that query moves.

Two kinds of workflow file are charged again although nothing changed:

- A file that can't be read, on every reconcile and for each active or recent run
  that uses it. Examples are a 403 because the token lacks `contents:read`, and a
  404 for a run that GitHub manages itself, such as CodeQL default setup, whose
  path may not be a file in the repository.
- A file pushed out of the cache, which holds 256 files for all policies.

At the default 30s interval:

| Policy | Requests per hour | Counted against the quota |
|---|---|---|
| No active runs | 960 | 12 |
| 3 active runs that do not change | 1,320 | 12 |

A busy repository costs more: each run that starts, finishes or changes
status changes the listings it appears in, and each job that starts or
finishes changes its run's jobs. If every response changed on every
reconcile, the quota cost would equal the request count.

Cached responses are kept in memory and apart by token. A restart, a changed
token or a second token reading the same repository starts with full requests.
Policies that share a token and a repository share the demand, listing and
workflow file caches, so an unchanged response is paid for once.

## When you are near the limit

The demand poller honors GitHub's retry headers: a `403` or `429` with
`Retry-After` waits that long, and one with `X-RateLimit-Remaining: 0` waits
until `X-RateLimit-Reset`. Workflow file requests honor `Retry-After` only.
The predictor's and activity sampler's own listings are not retried until the
next reconcile.

When the quota is exhausted the floor does not drop. A failed demand read stops
the controller from changing it at all. If only a predictor or activity read
fails, the floor can rise but not drop, apart from `floor.max` and the backend
maximum. A read that keeps failing therefore holds the floor up. See the
[runbook](runbook.md#predictoravailablefalse-or-activityavailablefalse).

## Observability

Two gauges record the last header values seen:

- `warmrunners_github_rate_limit_remaining{source}` — `source` is
  `demand` for the queue poller and `workflow` for the predictor and activity
  sampler.
- `warmrunners_github_rate_limit_reset_seconds{source}` — unix seconds.

Useful queries:

```promql
# Headroom by source
warmrunners_github_rate_limit_remaining

# Seconds until the quota window resets
warmrunners_github_rate_limit_reset_seconds - time()

# Alert: less than 500 requests left in the current window
min by (source) (warmrunners_github_rate_limit_remaining) < 500
```

## Tuning

If you run many policies against one token, lower the call rate before
raising the quota:

- Increase `spec.queueRule.pollInterval`. Going from 30s to 60s halves the
  requests sent. It saves less quota, because unchanged responses are free.
- Split the token: one GitHub App installation per organization or team. Each
  installation gets its own quota. Several personal access tokens of one user
  do not help, because they share a quota.

`spec.predictor.maxRunsPerPoll` has no effect yet. The predictor always reads
up to 50 runs.

If you cannot lower the rate, switch the policy's `auth.secretRef` to a
GitHub App installation token on a GitHub Enterprise Cloud account — the
quota is 15,000/hr there.
