# How Warmrunners sets the runner floor

Warmrunners sets the minimum number of idle runners for a pool. ARC or GARM
owns the runners and reacts to jobs that GitHub has already queued. Adding
queue depth to the minimum would reserve spare capacity for work the backend
is already handling.

## From policy to pool

A namespaced `WarmRunnerPolicy` identifies a GitHub repository, runner labels
and one backend object. A cluster-scoped `GitHubApp` supplies optional webhook
configuration. The [manager](../cmd/main.go) connects these resources to the
[policy reconciler](../internal/controller/warmrunnerpolicy_controller.go).

1. Read demand and the current pool floor. Queue depth appears in status.
   A demand error prevents a write.
2. Start with the largest matching schedule base and enforce `floor.min`.
   The [scheduler](../internal/scheduler/heuristic.go) evaluates each window
   in its own time zone. The start is inclusive and the end is exclusive.
   During cooldown after a decrease, the scheduler holds the current floor
   if it would otherwise lower it again.
3. Take the maximum of that result, [predicted jobs](design/predictive-scaling.md)
   and [recent activity](design/activity-scaling.md). The signals can describe
   the same jobs, so adding them would double count demand. If either read
   fails, the floor can rise but not drop.
4. Clamp to `floor.max` and the backend maximum when configured. These caps
   take precedence over cooldown. Write only when the floor changes and
   `dryRun` is false. The [adapters](../internal/adapter/) update ARC
   `AutoscalingRunnerSet.spec.minRunners` or GARM `Pool.spec.minIdleRunners`.
   The backend handles draining.

For example, a schedule of 2, a prediction of 4 and activity of 7 produce a
candidate of 7. A backend maximum of 5 reduces the desired floor to 5.
In dry-run mode a current floor of 2 stays at 2. Compare `status.desiredFloor`
with `status.appliedFloor` and inspect the conditions before enabling writes.

## Contracts and limits

The controller calls `demand.Source` for queue data, `scheduler.Scheduler` for
the base decision and `adapter.Adapter` for pool access. Changes to these
contracts should explain how errors, caps and dry-run behavior are tested.

- Use one policy per target pool. Two policies can overwrite each other's
  settings. Policies cover a single repository, even for shared runner pools.
- Use same-day schedule windows. A window such as 22:00–06:00 cannot match
  the scheduler's same-day comparison.
- A job matches every policy whose required labels it contains. Narrow label
  filters when two pools could reserve capacity for the same workload.

See [webhook design](design/webhook-prewarming.md) for event delivery,
[API usage](rate-limits.md) for polling costs and the [runbook](runbook.md)
for diagnosing unexpected floors.
