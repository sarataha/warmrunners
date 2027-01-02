# Keeping a pool warm between runs

A developer often pushes again shortly after CI finishes. The activity
signal estimates the size of the next burst from recent workflows, including
completed runs. The [predictor](predictive-scaling.md) looks ahead within
active runs. The controller uses the larger contribution so the same
workflow does not reserve capacity twice.

## Sampling window

The policy schema refers to this window as §3.4.

The [REST sampler](../../internal/activity/workflow_runs_sampler.go) lists runs
created in the preceding `activity.windowSeconds` (900 seconds by default,
60–7200 allowed). It scans up to 50 runs by default. Each sample recomputes
the window from GitHub data, so a manager restart needs no persisted timer.

The query rounds the start of the window down to five minutes, then the
sampler drops runs created before the exact start. Consecutive samples
therefore send the same URL, and GitHub can answer 304 when nothing changed.

## Event and actor filters

Pushes, pull requests, pull request target events, review comments and
manual or repository dispatches qualify. Scheduled and chained runs do not.
The [actor filter](../../internal/activity/activity.go) checks the actor and
triggering actor types, the `[bot]` login suffix and a built-in denylist.
Policy entries in `activity.botLoginDenylist` extend the built-in list.
These checks describe REST sampling. Queued-job webhooks use a separate
[event path](webhook-prewarming.md).

## Counting jobs

For each qualifying run the sampler reads workflow YAML at its head SHA,
counts static jobs and matrix combinations, then adds the counts by runner
label set across sampled runs. Two qualifying runs with three matching
matrix combinations each contribute six before caps. The sampler skips
reusable workflows and dynamic labels or matrices. It does not traverse
the dependency graph.

The controller includes label sets containing every label requested by
the policy. `status.activityFloor` includes all matches, while
`status.activityLabelSets` shows up to eight. As runs age out, the signal
can fall to zero. Other signals and cooldown can keep the applied floor up.

If the run listing or a workflow file can't be read, `ActivityAvailable` is
False and the floor can rise but not drop. The
[predictor](predictive-scaling.md#cost-and-failures) describes which errors
count. A read that keeps failing holds the floor up until it succeeds, or until
you set `spec.activity.enabled` to `false`.
