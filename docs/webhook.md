# Event-driven pre-warm (GitHub App webhook)

## What it does

A push or queued job wakes policies that reference the receiving GitHub App
and repository. Each policy counts jobs with matching runner labels in its
`activeWindowSeconds` window (default 600). For each label set, the controller
uses the highest job count from a single run. A new push cannot revive expired
jobs. Setting `activity.enabled: false` disables both activity sources.

A push contains no job labels. When no recent jobs match, the controller
checks GitHub for triggered workflows and reads their YAML at the run's
`head_sha`. If the run is still unavailable, the next queued job or poll
can supply the missing signal. GitHub delivery, API calls and runner boot
all affect how quickly jobs start.

## Prerequisites

- warmrunners v0.5.0 or newer.
- Either the cluster's ingress is reachable from the internet (ingress mode)
  or the cluster has outbound network access to a relay (tunnel mode).
- Permission to install a GitHub App on the target org or repository.

## Setup — ingress mode

1. Register the App via the maintainer-published install link:
   `https://github.com/apps/warmrunners`. Requested permissions:
   `Actions: Read-only`, `Contents: Read-only`, `Metadata: Read-only`; events
   `push`, `workflow_job`.
2. Install the App on the target org or repository. Download the private
   key, and note the App ID and installation ID.
3. Create the private-key Secret:

   ```sh
   kubectl create secret generic warmrunners-app-key \
     --namespace warmrunners-system \
     --from-file=private-key.pem=./key.pem
   ```

4. Create the webhook-secret Secret (use a 32-byte random value, e.g.
   `openssl rand -hex 32`):

   ```sh
   kubectl create secret generic warmrunners-app-webhook \
     --namespace warmrunners-system \
     --from-literal=secret=<32-byte random>
   ```

5. Apply a `GitHubApp` CR:

   ```yaml
   apiVersion: autoscaling.warmrunners.io/v1alpha1
   kind: GitHubApp
   metadata:
     name: warmrunners-app
   spec:
     appID: 123456
     privateKeyRef: {name: warmrunners-app-key, key: private-key.pem, namespace: warmrunners-system}
     webhookSecretRef: {name: warmrunners-app-webhook, key: secret, namespace: warmrunners-system}
     ingress:
       mode: ingress
       hostname: warmrunners.example.io
   ```

6. Point the App's webhook URL at `https://warmrunners.example.io/github/webhook`.
   Route only `/github/webhook` through the Ingress to HTTPS port 8443 on
   the metrics Service. The receiver authenticates deliveries with the App
   webhook secret. Kubernetes authentication still protects `/metrics`.

## Setup — tunnel mode

> **Dev/kind only.** Tunnel mode subscribes to a smee.io-compatible SSE relay,
> which decodes and re-serialises the webhook payload. That breaks the HMAC
> signature GitHub computed over the original bytes, so tunnel mode
> **does not verify HMAC** — it trusts that anyone who reaches the relay's
> unguessable channel URL is authorised. Use ingress mode in production.



For kind, single-node clusters, or air-gapped clusters that still allow
outbound traffic — no Ingress required.

1. Create a smee.io channel: open `https://smee.io/new` and copy the
   returned URL (e.g. `https://smee.io/abcdef123`).
2. Point the App's webhook URL at that same smee URL.
3. Create the private-key and webhook-secret Secrets as in ingress mode
   (steps 3–4 above).
4. Apply a `GitHubApp` CR with `mode: tunnel`:

   ```yaml
   spec:
     ingress:
       mode: tunnel
       tunnel:
         relayURL: https://smee.io/abcdef123
   ```

5. **Important**: the smee URL *is* the bearer secret — anyone who knows it
   can inject events into your cluster. Do not commit it to git; treat it
   like the webhook secret itself.

## Reference from a `WarmRunnerPolicy`

```yaml
spec:
  githubAppRef:
    name: warmrunners-app
  activeWindowSeconds: 600  # optional, default 600
```

## Verifying it works

1. Trigger a workflow that queues jobs matching the policy's labels.
2. Run `kubectl get wrp <name> -w` and check the desired and applied floors.
3. Inspect `kubectl get wrp <name> -o yaml`. Matching webhook jobs set
   `status.lastEventSource` to `webhook` and populate `status.activeUntil`.
   A push handled through the workflow sampler may initially report `poll`.
4. Check `warmrunners_webhook_events_total` for accepted deliveries.

## Poll fallback

Omitting `queueRule.pollInterval` selects 5 minutes with `githubAppRef`
and 30 seconds otherwise. Existing policies with a stored interval keep it.
Remove the field to adopt the new default. The controller also schedules
a check when the webhook window expires.

The fallback sampler uses `activity.windowSeconds` (default 900 seconds).
It can keep the pool warm after webhook jobs expire. Schedule, predictor
and cooldown rules also continue to apply.

## Troubleshooting

| Symptom | Where to look | Fix |
| --- | --- | --- |
| `hmac_invalid` dropped events | `warmrunners_webhook_deliveries_dropped_total{reason="hmac_invalid"}` | Webhook secret in the App does not match the Secret in the cluster. Regenerate and update both. |
| `unknown_app` | `warmrunners_webhook_deliveries_dropped_total{reason="unknown_app"}` | `GitHubApp.spec.appID` does not match the App sending the event, or no `GitHubApp` CR is applied. |
| `body_too_large` | `warmrunners_webhook_deliveries_dropped_total{reason="body_too_large"}` | Payload exceeds the 1 MiB cap. Unusual — inspect the event on the App's Deliveries tab. |
| `TunnelConnected = 0` | `warmrunners_tunnel_connected{app=…}` | Relay URL unreachable or wrong. Check `warmrunners_tunnel_reconnects_total{outcome="failure"}` for repeated dial errors. |
| No `push` events after install | `warmrunners_webhook_events_total{event="push"}` | Confirm the App was installed on the target repository (Install App → Only select repositories). |

## Security notes

- HMAC verification is mandatory; unsigned or wrong-secret requests are
  dropped with `hmac_invalid`.
- Replay guard: 10,000 delivery IDs held for 24h.
- Body cap: 1 MiB.
- Requested App scopes are read-only only.
- The tunnel URL is the bearer secret; store it outside git.
