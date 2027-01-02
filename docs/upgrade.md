# Upgrade guide

## v0.5.x → next release

**Before you upgrade, check that every policy's GitHub token has `contents:read`
as well as `actions:read`.** Earlier install guides asked only for `actions:read`.

The predictor and activity signals are on by default and read workflow files,
which needs `contents:read` on a private repository. A refused file used to be
skipped silently. It now counts as a failed read, and a failed read keeps the
floor from dropping.

### Check

Run this for each policy. `<key>` is the policy's `auth.secretRef.key`.

```sh
TOKEN=$(kubectl -n <namespace> get secret <auth.secretRef.name> -o jsonpath='{.data.<key>}' | base64 -d)
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOKEN" \
  https://api.github.com/repos/<owner>/<repository>/contents/.github/workflows
```

`200` means the token can read workflow files. `403` or `404` means that it can't,
or that the repository has no workflows on its default branch.

### If the permission is missing

- The floor rises with demand but does not drop, apart from `floor.max` and the
  backend maximum.
- `PredictorAvailable` and `ActivityAvailable` are False, with a message that ends
  in `403 Forbidden, the token may lack contents:read (see docs/runbook.md)`.
- If GitHub answers 404 instead, the floor can still drop and the conditions stay
  True, but those workflows are not counted.

### Fix

- Fine-grained token or GitHub App: set **Contents** to read-only. For a classic
  token, add the `repo` scope. If the token itself changes, update the Secret. The
  next poll uses it, and the floor can drop again.
- If you can't grant it, set `spec.predictor.enabled` and `spec.activity.enabled`
  to `false`. The schedule alone then sets the floor.

## v0.3.x → v0.4.0

No CRD-breaking change. Three operator-visible changes:

| Change | Action |
|---|---|
| `spec.dryRun` field added (default `false`) | Opt-in only. Existing policies behave identically. |
| Leader election default flipped to `true` | If you ran the controller as a single replica with `--leader-elect=false` baked in, no change. If you customized `args` to remove `--leader-elect`, drop that override — the flag is now on by default. |
| New metrics: `warmrunners_dry_run_skipped_patches_total`, `warmrunners_github_rate_limit_{remaining,reset_seconds}` | Pure addition. Existing dashboards keep working; update them to surface the new gauges. See [`docs/metrics.md`](metrics.md). |

### Helm

```sh
helm upgrade warmrunners oci://ghcr.io/sarataha/charts/warmrunners \
  --version 0.4.0 \
  --namespace warmrunners-system
```

### Raw manifests

```sh
kubectl apply -f https://github.com/sarataha/warmrunners/releases/download/v0.4.0/install.yaml
```

### GitOps (Flux / Argo CD)

Bump `version` / `targetRevision` to `"0.4.0"` and commit. The chart reconciles automatically.

### Verify

```sh
kubectl -n warmrunners-system rollout status deploy/warmrunners-controller-manager
kubectl get wrp -A -o custom-columns=NAME:.metadata.name,DESIRED:.status.desiredFloor,APPLIED:.status.appliedFloor,DRYRUN:.status.dryRun
```

`DRYRUN` should show `<none>` for existing policies (omitted in spec = `false`).

### Rollback

```sh
helm rollback warmrunners
```

The CRD is annotated `helm.sh/resource-policy: keep`, so a rollback never deletes existing `WarmRunnerPolicy` objects.
