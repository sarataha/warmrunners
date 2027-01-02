---
name: run-warmrunners
description: Runs warmrunners in a throwaway Kubernetes cluster on GitHub Actions and checks that it moves minRunners on a live runner set. Use when asked to run, verify, exercise or try the operator on a cluster, or when a change affects what the controller, chart, CRDs, RBAC or image do once deployed. Needs the branch pushed.
---

Unit tests and envtest don't catch wiring bugs. v0.2.0 passed CI while every
predictor call to GitHub returned 404. This runs the built image against a real
API server and the real GitHub API.

It runs on GitHub Actions, not on this machine: don't start kind or Docker locally
unless asked.

## Make the run cover the change

A green run only proves what the specs check, so find the spec that would fail
without your change. If there is none, add one before running.

| Changed | Workflow | What it checks |
| --- | --- | --- |
| Schedule, cooldown, caps, dry run, ARC writes, demand errors | `e2e.yml` | `floorSpecs` in `test/e2e/floor_test.go` |
| CRDs, RBAC, image, flags | `e2e.yml` | The same specs, installed with Kustomize |
| Helm chart | `chart.yml` | The chart installs and the controller starts, not that it can write a floor |
| Predictor, activity, GARM, webhook, tunnel | None yet | Unit and envtest only |

For the last row, add a spec if a public repo or a CRD is enough to trigger the
behaviour. The webhook path needs GitHub App secrets, which only the maintainer has:
ask them to run `test/e2e/webhook_livetest.sh`, and report that path as not verified
until they have.

When adding a spec:

- Read `minRunners` from the runner set with `liveFloor`. The policy's status is only
  the controller's own account.
- To show that nothing is written, first wait for a status change that proves the
  controller has seen the new state, then use `Consistently`.
- Each spec starts from the floor the previous one left.

## Run it

1. Commit, then push the branch. Ask before pushing unless you were already told to.
2. Run `"${CLAUDE_SKILL_DIR}/scripts/run.sh"`, or the same with `chart.yml` as its
   argument, in the background: it takes up to ten minutes. It refuses to run if
   GitHub doesn't have your exact commit. It needs `gh`, signed in.
3. On failure it prints the failed specs and the path of the full log, which has the
   controller log, the policy and the runner set. Fix the cause. Don't loosen a spec or a timeout to get a pass.

## Report

Give the run's URL and commit, the specs that cover the change with the `minRunners`
values they logged, and what was not verified. This does not replace the release
exercise in `AGENTS.md`, which uses the live test repository.
