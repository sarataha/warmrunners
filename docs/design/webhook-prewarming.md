# Webhook prewarming

A policy opts into GitHub events with `githubAppRef`. A push provides a
repository and revision but no runner labels. A queued `workflow_job`
provides the labels needed to size a pool. These events are complementary.
A push by itself cannot establish the number of required runners.

## Delivery

The [receiver](../../internal/webhook/receiver.go) handles direct deliveries
at `/github/webhook`. It limits HTTP bodies to 1 MiB, resolves the GitHub
App, verifies the signature and checks the delivery ID for replay before
dispatch. The in-memory replay guard holds up to 10,000 IDs for 24 hours.

For local testing the tunnel subscribes to an outbound SSE stream. The
relay reserializes payloads, so this path has a different trust model.
Use direct ingress for production. See [setup and verification](../webhook.md).

## From delivery to capacity

The [dispatcher](../../internal/webhook/dispatcher.go) records pushes and
queued jobs in an [in-memory feed](../../internal/activity/event_feed.go).
The policy controller evaluates that feed during reconciliation. Recording
a delivery and updating a pool are separate steps.

The design calls for a matching delivery to request reconciliation without
waiting for the next scheduled poll. An empty or mismatched label set
should leave REST sampling available. Repeated workflow attempts should
not inflate the number of runners reserved for a single burst.

The webhook window, `activeWindowSeconds`, defaults to 600 seconds.
The [REST activity window](activity-scaling.md) defaults to 900 seconds.
After the webhook window ends, REST can still report activity. A restart
also clears the event feed, which makes polling important for recovery.

## Verification

Use a polling interval longer than the observation period. Wait for the
initial reconcile, deliver a matching queued job and check the activity
floor before the next poll. Check the applied floor separately. An accepted
HTTP request alone does not establish that runners started. Measure real
GitHub delivery and runner startup separately from controller latency.
