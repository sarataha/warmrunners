# Warmrunners contributor guide for coding agents

Keep shared instructions here. Claude Code and Gemini CLI import this file
through `CLAUDE.md` and `GEMINI.md`. Keep personal settings and credentials
out of version control.

## Find the code

Warmrunners is a Go Kubernetes operator that keeps self-hosted GitHub Actions
runners warm. Start with the package relevant to the change.

- `api/v1alpha1/` defines the namespaced `WarmRunnerPolicy` and cluster-scoped
  `GitHubApp` resources. `cmd/main.go` wires controllers and event sources.
- `internal/controller/` reconciles policies. It combines the schedule,
  predicted downstream jobs and recent activity by taking the maximum.
- `internal/scheduler/` handles schedules and cooldowns. `internal/demand/`
  reads queue data. `internal/predictor/` parses workflow YAML deterministically.
  Keep forecasting and ML out of the predictor.
- `internal/webhook/` receives GitHub events. `internal/activity/` tracks job
  labels and samples recent workflow runs. See [webhook setup](docs/webhook.md).
- `internal/adapter/` reads and writes runner pools. Use Kubernetes
  `unstructured.Unstructured` for ARC and GARM. Do not import their operator
  packages, even transitively.

## Protect runner pools

- Change only ARC `AutoscalingRunnerSet.spec.minRunners` or GARM
  `Pool.spec.minIdleRunners`. Never delete runners. Let the backend drain them.
- Respect `floor.max`, the backend cap and cooldowns on decreases.
- Never write during dry-run. Hold the floor when a demand or backend read
  fails. Never lower it when a predictor or activity read fails, except to
  meet `floor.max` or the backend maximum.
- Keep the reconciler independent of concrete backends. Preserve
  `adapter.Adapter`, `scheduler.Scheduler` and `demand.Source`. Amend the
  relevant [design document](docs/architecture.md) before changing these
  contracts or renaming public types such as `Decision`, `Snapshot` or `Ref`.

## Develop and verify

1. Start with the code and tests. Use the [architecture guide](docs/architecture.md)
   to find the relevant design. For substantial changes, agree on behavior,
   trade-offs and verification first. Update the feature document under
   `docs/design/` to reflect what ships. Keep implementation checklists
   local in the ignored `docs/superpowers/plans/` directory or track shared
   tasks in an issue. Use generic examples and keep edits focused.
2. For behavior changes, write and run a failing regression test first.
   Implement the smallest fix, run it again, then refactor. Use `httptest`
   for GitHub, `client/fake` for unit tests and `envtest` for API server behavior.
   A focused test command is `go test ./internal/scheduler/... -v`.
3. After API or RBAC marker changes, run `make manifests generate`. Review the
   generated diff. For intentional policy schema changes, update
   `api/v1alpha1/testdata/golden_crd.yaml` from the generated policy CRD.
   Keep `dist/chart/` aligned with `config/crd/bases/` and `config/rbac/role.yaml`.
   Where available, run `bash hack/sync-chart.sh` followed by
   `bash hack/check-chart.sh`. Keep binaries, coverage and local build output
   out of commits.
4. For code changes, run `make test` (generation, formatting, vet, race tests
   and envtest), `make lint` and `go build ./...`. For chart changes also run
   `helm lint dist/chart` and verify a clean install in a disposable kind
   cluster. Check controller readiness and both CRDs.
5. Review `git status` and `git diff --check`. Keep unrelated edits intact.

Pin dependencies, tools, base images and GitHub Actions to the latest stable
versions. Explain exceptions in the commit message. The Go directive in
`go.mod` tracks the newest version supported by the full toolchain. Keep
the Docker builder and CI compatible with it. Check `Makefile` for tool pins.

## Submit changes

Use a topic branch based on current `main`. Group signed commits by component.
Use a lower-case imperative Conventional Commit subject such as
`fix(controller): retry failed backend reads`. Omit the scope for changes
spanning components. In the PR, summarize the behavior change, list checks
and report any validation that remains outstanding.

Keep `[Unreleased]` in `CHANGELOG.md` current in each PR. To cut a release:

1. On a branch, run `make release-prep VERSION=x.y.z`. It moves the
   `[Unreleased]` entries under the dated version and points the install docs
   at it. Open a PR and merge it.
2. Exercise the merged `main` in a fresh kind cluster against the live test
   repository.
3. Sign and push the `vx.y.z` tag on that commit. The tag starts the
   [release workflow](.github/workflows/release.yml).
