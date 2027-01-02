# warmrunners

[![CI](https://github.com/sarataha/warmrunners/actions/workflows/ci.yml/badge.svg)](https://github.com/sarataha/warmrunners/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/sarataha/warmrunners)](https://github.com/sarataha/warmrunners/releases)
[![Go](https://img.shields.io/github/go-mod/go-version/sarataha/warmrunners)](go.mod)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

A Kubernetes operator that keeps self-hosted GitHub Actions runners warm only
when they will be needed. Sits on top of [ARC](https://github.com/actions/actions-runner-controller)
or [GARM](https://github.com/cloudbase/garm) and patches their warm-floor field
(`minRunners` / `minIdleRunners`) so multi-stage pipelines skip the downstream
cold-start and idle runners don't burn money overnight.

## How it works

![Two timelines of a build followed by a deploy. Without warmrunners, a runner starts after the build and the deploy waits for it. With warmrunners, the runner starts during the build and the deploy begins right after it.](docs/images/prewarm.gif)

The longer your runners take to start, the more this saves. If they already start
in a few seconds, you probably don't need it.

One CRD, `WarmRunnerPolicy`, per backend pool. The floor is the max of three
signals; the strongest wins.

* **Schedule**: time windows like `Mon–Fri 09:00–18:00 base 3`.
* **Predictor**: reads each active `workflow_run`'s YAML at `head_sha` and pre-warms downstream pools while upstream jobs are still running. The only GHA autoscaler that does this; reactive ones see `needs:`-blocked jobs only after upstream completes.
* **Activity**: while the repo has non-bot CI activity in the last 15 min, the floor matches the matrix fanout of the triggered workflows. Quiet repo, floor drops to 0.

By default, the controller checks GitHub every 30 seconds. With a
[`GitHubApp`](docs/webhook.md), pushes and queued jobs request an immediate
reconciliation of matching policies. This can save up to one polling interval.
Actual startup time depends on GitHub delivery, API response times and runner
boot time. A push alone supplies no runner labels, so a cold pool may still
wait for workflow data or a queued job.

Decreases are rate-limited by a cooldown. The controller never deletes runners.

See [example policies](examples/) and the [architecture guide](docs/architecture.md)
for how the controller combines these signals.

## Install

```sh
helm install warmrunners oci://ghcr.io/sarataha/charts/warmrunners \
  --version 0.5.1 --namespace warmrunners-system --create-namespace
```

Then create a `Secret` with a GitHub token and a `WarmRunnerPolicy` (see [`examples/`](examples/)).
The token needs `actions:read` and `contents:read` on the policy's repository.

Other methods (raw YAML, Flux, Argo CD, source) and a verification walkthrough
live in [`docs/installation.md`](docs/installation.md).

## Backends

* **ARC**: patches `AutoscalingRunnerSet.spec.minRunners`.
* **GARM**: patches `Pool.spec.minIdleRunners`.

Helm serves authenticated Prometheus metrics over HTTPS on port 8443 at `/metrics`. See [`docs/metrics.md`](docs/metrics.md)
for the full list.

## Security

Releases are signed with [cosign](https://github.com/sigstore/cosign) (keyless OIDC)
and ship an attested SPDX SBOM. See [`docs/security.md`](docs/security.md) for
verification commands. Report vulnerabilities via [SECURITY.md](SECURITY.md).

## Roadmap

* **next**: validating admission webhook (cross-policy conflict detection); richer queue rules.
* **later**: extended predictor mechanisms (`workflow_run` chains, `environment` approval gates); forecasting from historical job data.

## Contributing

Issues and PRs welcome. Open an [issue](https://github.com/sarataha/warmrunners/issues)
to report a bug, propose a feature, or ask a question.

## License

MIT, see [LICENSE](LICENSE).
