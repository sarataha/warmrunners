# Predicting downstream runner demand

GitHub can omit a job from the jobs listing until its dependencies finish.
For a pipeline with a build followed by four test jobs, waiting for all four
to queue leaves runner startup on the critical path. The predictor uses the
workflow definition to spot that demand while the build is still running.

## How a run contributes

The [workflow graph](../../internal/predictor/workflow_needs_graph.go) lists
active runs, deduplicates run IDs and examines up to 50 by default. For each
run it loads the workflow at the run's `head_sha` and lists jobs GitHub has
already exposed. Using the run's revision keeps a later edit to the default
branch from changing the prediction.

A job contributes if it is absent from the listing and every job in its
`needs` list is present. Presence is enough. Waiting for success would lose
the lead time. This approximation can reserve capacity for a downstream job
that a failed build or a condition later skips. The comparison uses API job
names and YAML job IDs, so custom display names can affect the result.

The [parser](../../internal/predictor/workflow/) expands static matrices.
Each combination contributes one job to the same normalized label set.
A literal runner group adds a `group:<name>` label. Local reusable workflows
have cycle and depth guards. Remote workflows, dynamic labels and expression
matrices are skipped when their demand cannot be resolved statically.

## Cost and failures

The predictor reuses the job listings that the demand poller read in the same
reconcile. It reads the run listings itself, all at once, so that a run that
changes status meanwhile is not missed. They are conditional requests, which
reuse the cached response when GitHub returns 304. The predictor and activity sampler
share an in-memory workflow fetcher. It fetches a file once per commit,
because a file at a commit SHA cannot change. All caches are kept apart by
token. See [API usage](../rate-limits.md) for the resulting cost.
The controller does not currently apply `workflowRefreshInterval` as a
separate refresh timer.

A failed read sets `PredictorAvailable` to False and keeps the floor from
dropping, because the count may be too low. If a run listing fails, nothing is
predicted. If the jobs or workflow file of a single run fails, the other runs
still count and can raise the floor. `floor.max` and the backend maximum still
apply.

A 401, 403, 429 or 5xx response and a network error are failed reads. A read
that keeps failing holds the floor up until it succeeds, or until you set
`spec.predictor.enabled` to `false`. A workflow file that returns 404 or can't
be parsed counts as no demand, so one broken workflow can't hold the floor up.

Check `PredictorAvailable`, `status.predictedFloor` and
`status.predictedLabelSets`. The status list shows up to eight label sets.
All matching sets count toward the floor before that display limit.
