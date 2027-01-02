/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"

	"github.com/sarataha/warmrunners/api/v1alpha1"
	"github.com/sarataha/warmrunners/internal/activity"
	"github.com/sarataha/warmrunners/internal/adapter"
	"github.com/sarataha/warmrunners/internal/demand"
	"github.com/sarataha/warmrunners/internal/ghapi"
	"github.com/sarataha/warmrunners/internal/predictor"
	"github.com/sarataha/warmrunners/internal/scheduler"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// githubBaseURL is the GitHub REST API base used when constructing a
// per-policy demand source in production (nil Demand).
const githubBaseURL = "https://api.github.com"

// defaultActiveWindow is the fallback duration the activity floor is held
// when spec.activeWindowSeconds is unset. Matches the CRD default (600s).
const defaultActiveWindow = 600 * time.Second

// defaultPollIntervalWithApp is the fallback QueueRule.PollInterval when
// a policy references a GitHubApp CR and pollInterval is zero. Longer
// than the pre-v0.5 default because polling is now a fallback path.
const defaultPollIntervalWithApp = 300 * time.Second

// AdapterFactory resolves the Adapter + Ref for a target. It is a test seam:
// when set on the reconciler it overrides production adapter selection.
type AdapterFactory func(t v1alpha1.Target) (adapter.Adapter, adapter.Ref, bool)

// WarmRunnerPolicyReconciler reconciles a WarmRunnerPolicy object
type WarmRunnerPolicyReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Scheduler scheduler.Scheduler
	// Demand is the demand source. Tests inject a stub directly. When nil
	// (production), the reconciler resolves the policy's auth secret and
	// constructs a GitHub REST poller per reconcile, so a changed token takes
	// effect at once. The pollers share gitHubCache.
	Demand      demand.Source
	AdapterFunc AdapterFactory
	// MaxConcurrentReconciles bounds parallel reconciles for this controller.
	// Zero means controller-runtime default (1).
	MaxConcurrentReconciles int
	// GitHubHTTPTimeout bounds each GitHub REST call. Zero falls back to the
	// poller's built-in default (10s).
	GitHubHTTPTimeout time.Duration
	// Predictor is the codebase-aware imminent-demand source (v0.2.0). When
	// nil, the predictor leg is skipped entirely and the reconciler degrades
	// to v0.1.x behavior (schedule + reactive only). The field is an
	// interface so unit tests can inject a stub returning a canned snapshot.
	Predictor predictor.Predictor
	// Activity is the recent-CI-activity signal (v0.3.0). When nil the
	// activity leg is skipped entirely (controller degrades to v0.2.x
	// behavior). Interface so unit tests can inject a stub.
	Activity activity.Activity
	// EventFeed is the event-driven activity signal populated by the webhook
	// receiver (v0.5.0). When set AND the policy references a GitHubApp CR,
	// the reconciler prefers the feed over Activity's poll; poll becomes a
	// fallback with a longer default interval. Interface so unit tests can
	// inject a stub.
	EventFeed     activity.EventFeed
	WebhookEvents chan event.TypedGenericEvent[string]

	// gitHubCache keeps the demand poller's ETags between reconciles. It is
	// created on first use and separates entries by token. Guarded by mu.
	gitHubCache *ghapi.Cache

	// prevPredictedLabels / prevActivityLabels track the label-set keys we
	// emitted as warmrunners_{predicted,activity}_jobs_total samples for each
	// policy on the previous reconcile. We DeleteLabelValues for keys that
	// disappear so the gauge family does not accumulate cardinality from
	// transient label-sets. Both guarded by mu.
	mu                  sync.Mutex
	prevPredictedLabels map[string]map[string]struct{}
	prevActivityLabels  map[string]map[string]struct{}

	// prevActiveUntil tracks the last-seen ActiveUntil per policy so we can
	// detect window expiries and emit the counter once per transition.
	prevActiveUntil map[string]*time.Time
}

// effectivePollInterval returns the reconcile requeue interval, taking
// v0.5.0's webhook-aware default into account.
func (r *WarmRunnerPolicyReconciler) effectivePollInterval(pol *v1alpha1.WarmRunnerPolicy) time.Duration {
	if pol.Spec.QueueRule.PollInterval.Duration > 0 {
		return pol.Spec.QueueRule.PollInterval.Duration
	}
	if pol.Spec.GitHubAppRef != nil {
		return defaultPollIntervalWithApp
	}
	return 30 * time.Second
}

func (r *WarmRunnerPolicyReconciler) adapterFor(t v1alpha1.Target) (adapter.Adapter, adapter.Ref, bool) {
	if r.AdapterFunc != nil {
		return r.AdapterFunc(t)
	}
	switch t.Kind() {
	case "arc":
		return adapter.NewArcAdapter(r.Client), adapter.Ref{Name: t.Arc.RunnerSet.Name, Namespace: t.Arc.RunnerSet.Namespace}, true
	case "garm":
		return adapter.NewGarmAdapter(r.Client), adapter.Ref{Name: t.Garm.Pool.Name, Namespace: t.Garm.Pool.Namespace}, true
	}
	return nil, adapter.Ref{}, false
}

// demandSource returns the demand source for this reconcile. If r.Demand is set
// (tests), it is returned as-is. Otherwise it resolves the policy's auth secret
// from the policy namespace and builds a GitHub REST poller. A non-nil error
// means the source could not be built and DemandSourceAvailable must be False.
func (r *WarmRunnerPolicyReconciler) demandSource(ctx context.Context, pol *v1alpha1.WarmRunnerPolicy) (demand.Source, error) {
	if r.Demand != nil {
		return r.Demand, nil
	}
	token, err := r.resolveAuthToken(ctx, pol)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	if r.gitHubCache == nil {
		r.gitHubCache = ghapi.NewCache(0)
	}
	opts := []demand.Option{demand.WithCache(r.gitHubCache)}
	r.mu.Unlock()
	if r.GitHubHTTPTimeout > 0 {
		opts = append(opts, demand.WithHTTPTimeout(r.GitHubHTTPTimeout))
	}
	return demand.NewGitHubRESTPoller(githubBaseURL, token, opts...), nil
}

// resolveAuthToken reads the GitHub auth token from the policy's referenced
// Secret. Returns a clean error when the secretRef is incomplete, the Secret
// is missing, or the key is absent/empty. The bytes are returned verbatim
// (no whitespace trimming) — both downstream consumers (poller, predictor)
// trim at the use site.
func (r *WarmRunnerPolicyReconciler) resolveAuthToken(ctx context.Context, pol *v1alpha1.WarmRunnerPolicy) (string, error) {
	sel := pol.Spec.GitHub.Auth.SecretRef
	if sel.Name == "" || sel.Key == "" {
		return "", fmt.Errorf("github auth secretRef is incomplete (name=%q key=%q)", sel.Name, sel.Key)
	}
	var secret corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Name: sel.Name, Namespace: pol.Namespace}, &secret); err != nil {
		return "", fmt.Errorf("resolving auth secret %q: %w", sel.Name, err)
	}
	tokenBytes, ok := secret.Data[sel.Key]
	if !ok || len(tokenBytes) == 0 {
		return "", fmt.Errorf("auth secret %q missing key %q", sel.Name, sel.Key)
	}
	return string(tokenBytes), nil
}

// predictorToken returns the GitHub token to pass to Predictor.Predict.
//
// Production path (r.Demand == nil): the same resolver as demandSource is
// used so a misconfigured Secret surfaces once, consistently, as a
// PredictorAvailable=False condition.
//
// Test path (r.Demand != nil): Secret resolution is best-effort. When the
// referenced Secret resolves cleanly we still forward the token (so an
// integration test can assert the token reaches the predictor stub); when
// it does not (most unit tests don't create a Secret) we silently fall
// back to an empty token rather than failing reconcile. This keeps the
// existing stubDemand-based tests passing while letting a single
// Secret-bearing test verify the wiring.
func (r *WarmRunnerPolicyReconciler) predictorToken(ctx context.Context, pol *v1alpha1.WarmRunnerPolicy) (string, error) {
	if r.Demand == nil {
		return r.resolveAuthToken(ctx, pol)
	}
	tok, err := r.resolveAuthToken(ctx, pol)
	if err != nil {
		return "", nil
	}
	return tok, nil
}

// +kubebuilder:rbac:groups=autoscaling.warmrunners.io,resources=warmrunnerpolicies,verbs=get;list;watch;update;patch;delete
// +kubebuilder:rbac:groups=autoscaling.warmrunners.io,resources=warmrunnerpolicies/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=autoscaling.warmrunners.io,resources=warmrunnerpolicies/finalizers,verbs=update
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=actions.github.com,resources=autoscalingrunnersets,verbs=get;update
// +kubebuilder:rbac:groups=garm-operator.mercedes-benz.com,resources=pools,verbs=get;update

// Reconcile moves the warm-floor of the target runner backend toward the value
// the scheduler decides from observed GitHub demand. It never deletes runners,
// never exceeds floor.max, and never patches the backend on a demand error.
//
// nolint:gocyclo // Three independent signal legs (schedule, predictor,
// activity) + per-leg condition transitions + per-failure-mode error
// surfacing inherently push this above the 30-branch threshold. Splitting
// further would require either a shared mutable accumulator struct (worse
// to read than a flat list of legs) or interleaving each leg's metric
// emission with its compute, which would split the metrics layer across
// the file. Same pragmatic exception cmd/main.go already takes.
func (r *WarmRunnerPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var pol v1alpha1.WarmRunnerPolicy
	if err := r.Get(ctx, req.NamespacedName, &pol); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	ad, ref, ok := r.adapterFor(pol.Spec.Target)
	if !ok {
		return ctrl.Result{}, nil // invalid target; admission should catch this
	}

	// The demand poller and predictor read the same job listings. Share them
	// within this reconcile only.
	ctx = ghapi.WithPass(ctx)

	src, srcErr := r.demandSource(ctx, &pol)
	if srcErr != nil {
		// Could not build a demand source (e.g. missing secret). Surface the
		// condition and hold last-known state — do NOT patch the backend.
		reconcileErrors.WithLabelValues(pol.Name, "demand_source").Inc()
		setCondition(&pol, "DemandSourceAvailable", false, errReason(srcErr), errMsg(srcErr), pol.Generation)
		now := metav1.Now()
		pol.Status.LastReconcileTime = &now
		if statusErr := r.Status().Update(ctx, &pol); statusErr != nil {
			reconcileErrors.WithLabelValues(pol.Name, "status_update").Inc()
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{RequeueAfter: r.effectivePollInterval(&pol)}, nil
	}

	snap, demErr := src.CurrentDemand(ctx, pol.Spec.GitHub.Owner, pol.Spec.GitHub.Repository, pol.Spec.GitHub.Labels)
	if demErr != nil {
		reconcileErrors.WithLabelValues(pol.Name, "demand_source").Inc()
	}
	setCondition(&pol, "DemandSourceAvailable", demErr == nil, errReason(demErr), errMsg(demErr), pol.Generation)

	// Keep the last applied floor until both backend reads succeed. A failed
	// read is neither a zero floor nor an absent backend cap.
	readFailed := func(err error) (ctrl.Result, error) {
		reconcileErrors.WithLabelValues(pol.Name, "adapter").Inc()
		setCondition(&pol, "AdapterAvailable", false, errReason(err), errMsg(err), pol.Generation)
		now := metav1.Now()
		pol.Status.LastReconcileTime = &now
		if statusErr := r.Status().Update(ctx, &pol); statusErr != nil {
			reconcileErrors.WithLabelValues(pol.Name, "status_update").Inc()
			return ctrl.Result{}, statusErr
		}
		return ctrl.Result{}, err
	}
	current, floorErr := ad.GetFloor(ctx, ref)
	if floorErr != nil {
		return readFailed(fmt.Errorf("read backend floor: %w", floorErr))
	}
	var lastDec time.Time
	if pol.Status.LastDecreaseTime != nil {
		lastDec = pol.Status.LastDecreaseTime.Time
	}

	dec := r.Scheduler.Decide(pol.Spec, time.Now(), scheduler.Demand{Queued: snap.Queued, Running: snap.Running}, current, lastDec)

	// Predictor leg (v0.2.0). Folded in at the reconciler — Decide is
	// unchanged. The contribution is added to the candidate
	// max BEFORE the backend-max clamp; the existing cooldown behavior is
	// preserved because Decide already returns currentApplied when a
	// decrease is blocked, so max(decide, predicted) cannot lower the
	// floor inside cooldown.
	//
	// Spec.Predictor.WorkflowRefreshInterval is parsed but not yet wired —
	// the metav1.Duration omitempty + apiserver default does not round-trip
	// through the typed client (zero value emits "0s" and skips defaulting),
	// so a zero value here must be treated as "use the 5m fallback". This
	// matters for future cache-TTL plumbing into the WorkflowFetcher; today
	// the cache TTL is the fetcher's concern, not the reconciler's, so we
	// only note the contract here.
	predictedContrib, predictedLabelSets, perLabelSet, predErr := r.computePredicted(ctx, &pol)
	if predErr != nil {
		log.FromContext(ctx).Error(predErr, "predictor error", "policy", pol.Name)
		setCondition(&pol, "PredictorAvailable", false, "PredictError", predErr.Error(), pol.Generation)
	} else if r.Predictor != nil && (pol.Spec.Predictor == nil || pol.Spec.Predictor.Enabled) {
		setCondition(&pol, "PredictorAvailable", true, "Available", "", pol.Generation)
	} else {
		// A failure from before the signal was turned off no longer applies.
		meta.RemoveStatusCondition(&pol.Status.Conditions, "PredictorAvailable")
	}

	if predictedContrib > dec.DesiredFloor {
		dec.DesiredFloor = predictedContrib
	}

	// Activity leg (v0.3.0). Same shape as the predictor leg: a third
	// independent signal whose contribution is folded via max() before the
	// floor.max clamp. The cooldown semantics are preserved for the same
	// reason: Decide already returned currentApplied when a decrease is
	// blocked, so max(decide, predicted, activity) never lowers the floor
	// inside cooldown.
	activityContrib, activityLabelSets, activityPerLabelSet, actErr := r.computeActivity(ctx, &pol)
	if actErr != nil {
		log.FromContext(ctx).Error(actErr, "activity error", "policy", pol.Name)
		setCondition(&pol, "ActivityAvailable", false, v1alpha1.ActivityConditionReasonSampleError, actErr.Error(), pol.Generation)
	} else if r.Activity != nil && (pol.Spec.Activity == nil || pol.Spec.Activity.Enabled) {
		setCondition(&pol, "ActivityAvailable", true, v1alpha1.ActivityConditionReasonAvailable, "", pol.Generation)
	} else {
		meta.RemoveStatusCondition(&pol.Status.Conditions, "ActivityAvailable")
	}

	if activityContrib > dec.DesiredFloor {
		dec.DesiredFloor = activityContrib
	}

	// A failed predictor or activity read hides demand, so the counts may be too
	// low. They can still raise the floor, but must not lower it. The caps below
	// apply regardless.
	if (predErr != nil || actErr != nil) && dec.DesiredFloor < current {
		dec.DesiredFloor = current
	}

	// Re-clamp to floor.max (predicted or activity may have raised above the cap).
	if dec.DesiredFloor > pol.Spec.Floor.Max {
		dec.DesiredFloor = pol.Spec.Floor.Max
	}

	// Clamp to the backend's own max-runner cap. floor.max may exceed it, in
	// which case the backend would reject the patch live.
	backendMax, set, maxErr := ad.GetMax(ctx, ref)
	if maxErr != nil {
		return readFailed(fmt.Errorf("read backend maximum: %w", maxErr))
	}
	if set && dec.DesiredFloor > backendMax {
		dec.DesiredFloor = backendMax
	}

	now := metav1.Now()
	var setErr error
	skippedByDryRun := false
	if demErr == nil && dec.DesiredFloor != current {
		if pol.Spec.DryRun {
			skippedByDryRun = true
			dryRunSkippedPatches.WithLabelValues(pol.Name).Inc()
		} else {
			setErr = ad.SetFloor(ctx, ref, dec.DesiredFloor)
			// Stamp LastDecreaseTime only when a decrease actually landed.
			if setErr == nil && dec.DesiredFloor < current {
				pol.Status.LastDecreaseTime = &now
			}
		}
	}
	if setErr != nil {
		reconcileErrors.WithLabelValues(pol.Name, "adapter").Inc()
	}
	setCondition(&pol, "AdapterAvailable", setErr == nil, errReason(setErr), errMsg(setErr), pol.Generation)

	if pol.Spec.DryRun {
		setCondition(&pol, v1alpha1.DryRunConditionType, true, v1alpha1.DryRunConditionReasonActive, "", pol.Generation)
	} else {
		setCondition(&pol, v1alpha1.DryRunConditionType, false, v1alpha1.DryRunConditionReasonInactive, "", pol.Generation)
	}

	// applied = what's actually on the backend now. On a demand or patch
	// failure, or when dry-run skipped the patch, the floor was not changed.
	applied := dec.DesiredFloor
	if demErr != nil || setErr != nil || skippedByDryRun {
		applied = current
	}

	pol.Status.DesiredFloor = dec.DesiredFloor
	pol.Status.AppliedFloor = applied
	pol.Status.DryRun = pol.Spec.DryRun
	pol.Status.LastQueueDepth = snap.Queued
	pol.Status.LastReconcileTime = &now
	pol.Status.PredictedFloor = predictedContrib
	if len(predictedLabelSets) > 0 {
		pol.Status.PredictedLabelSets = predictedLabelSets
	} else {
		pol.Status.PredictedLabelSets = nil
	}
	pol.Status.ActivityFloor = activityContrib
	if len(activityLabelSets) > 0 {
		pol.Status.ActivityLabelSets = activityLabelSets
	} else {
		pol.Status.ActivityLabelSets = nil
	}
	statusErr := r.Status().Update(ctx, &pol)

	labels := []string{pol.Name, pol.Spec.Target.Kind()}
	desiredFloor.WithLabelValues(labels...).Set(float64(dec.DesiredFloor))
	appliedFloor.WithLabelValues(labels...).Set(float64(applied))
	queueDepth.WithLabelValues(pol.Name).Set(float64(snap.Queued))
	predictedFloorGauge.WithLabelValues(pol.Name).Set(float64(predictedContrib))
	r.emitPredictedJobsMetrics(pol.Name, perLabelSet)
	activityFloorGauge.WithLabelValues(pol.Name).Set(float64(activityContrib))
	r.emitActivityJobsMetrics(pol.Name, activityPerLabelSet)
	if demErr == nil && setErr == nil {
		if dec.DesiredFloor > current {
			floorChanges.WithLabelValues(pol.Name, "up").Inc()
		} else if dec.DesiredFloor < current {
			floorChanges.WithLabelValues(pol.Name, "down").Inc()
		}
	}

	// A failed status update (e.g. 409 conflict) must be retried, not dropped.
	if statusErr != nil {
		reconcileErrors.WithLabelValues(pol.Name, "status_update").Inc()
		return ctrl.Result{}, statusErr
	}

	delay := r.effectivePollInterval(&pol)
	if pol.Status.LastEventSource == v1alpha1.LastEventSourceWebhook && pol.Status.ActiveUntil != nil {
		delay = min(delay, max(time.Millisecond, time.Until(pol.Status.ActiveUntil.Time)))
	}
	return ctrl.Result{RequeueAfter: delay}, nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *WarmRunnerPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		// GenerationChangedPredicate filters out events where only .status
		// changed. Without it, each Status().Update fires a watch event,
		// schedules another reconcile against a still-stale informer cache,
		// and the resulting RV mismatch produces "object has been modified"
		// conflicts every loop. The 30s pollInterval requeue is what drives
		// steady-state reconciliation; spec changes still bump Generation
		// and trigger immediate reconciles as expected.
		For(&v1alpha1.WarmRunnerPolicy{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Named("warmrunnerpolicy").
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles})
	if r.WebhookEvents != nil {
		b.WatchesRawSource(source.Channel(r.WebhookEvents, handler.TypedEnqueueRequestsFromMapFunc(r.requestsForWebhook)))
	}
	return b.Complete(r)
}

func errReason(err error) string {
	if err == nil {
		return "OK"
	}
	return "Error"
}

func errMsg(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// predictorTopN caps Status.PredictedLabelSets to keep the CR object size
// bounded.
const predictorTopN = 8

// computePredicted runs the predictor (if enabled) and returns the
// contribution to this policy's floor (sum of counts for label sets that
// match the policy's github.labels filter), the top-N label-set entries
// for status visibility, the full per-label-set map (for the gauge metric),
// and any predictor error. A nil Predictor or a disabled config yields zero
// contribution and no error. Alongside an error the contribution may be too low.
func (r *WarmRunnerPolicyReconciler) computePredicted(
	ctx context.Context,
	pol *v1alpha1.WarmRunnerPolicy,
) (int32, []v1alpha1.PredictedLabelSet, map[string]int, error) {
	if r.Predictor == nil {
		return 0, nil, nil, nil
	}
	if pol.Spec.Predictor != nil && !pol.Spec.Predictor.Enabled {
		return 0, nil, nil, nil
	}

	// Resolve the policy's GitHub token so the predictor can authenticate
	// its REST calls. v0.2.0 shipped without this and observed 404s on
	// private/rate-limited repos (predictor saw the repo as unauthenticated
	// even though the reactive poller had the token). v0.2.1 plumbs the
	// per-policy token through Predict; a resolution failure surfaces as
	// PredictorAvailable=False just like a Predict error.
	token, terr := r.predictorToken(ctx, pol)
	if terr != nil {
		return 0, nil, nil, terr
	}
	// On an error pred holds what could be read, which may still raise the floor.
	pred, err := r.Predictor.Predict(ctx, pol.Spec.GitHub.Owner, pol.Spec.GitHub.Repository, token)

	var contrib int32
	matched := make([]v1alpha1.PredictedLabelSet, 0, len(pred.PerLabelSet))
	want := pol.Spec.GitHub.Labels
	for key, count := range pred.PerLabelSet {
		labels := splitLabelSetKey(key)
		if !labelsSuperset(labels, want) {
			continue
		}
		contrib += int32(count)                                                                    //nolint:gosec // job counts are bounded by maxRunsPerPoll
		matched = append(matched, v1alpha1.PredictedLabelSet{Labels: labels, Count: int32(count)}) //nolint:gosec
	}

	// Deterministic ordering: count desc, then key asc.
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Count != matched[j].Count {
			return matched[i].Count > matched[j].Count
		}
		return predictor.LabelSetKey(matched[i].Labels) < predictor.LabelSetKey(matched[j].Labels)
	})
	if len(matched) > predictorTopN {
		matched = matched[:predictorTopN]
	}
	if len(matched) == 0 {
		matched = nil
	}
	return contrib, matched, pred.PerLabelSet, err
}

// splitLabelSetKey inverts predictor.LabelSetKey. The key is a sorted,
// comma-joined unique label list; an empty key yields a nil slice.
func splitLabelSetKey(key string) []string {
	if key == "" {
		return nil
	}
	return strings.Split(key, ",")
}

// labelsSuperset reports whether have ⊇ want. Empty want is trivially
// satisfied by any have, matching the reactive labelsMatch direction in
// internal/demand/github_poller.go.
func labelsSuperset(have, want []string) bool {
	if len(want) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(have))
	for _, l := range have {
		set[l] = struct{}{}
	}
	for _, w := range want {
		if _, ok := set[w]; !ok {
			return false
		}
	}
	return true
}

// activityTopN caps Status.ActivityLabelSets the same way predictorTopN caps
// PredictedLabelSets. Aliased rather than duplicated so the two stay in lock
// step — they're both bounded for the same reason (CR object size).
const activityTopN = predictorTopN

// activityWindowDefault matches the apiserver default for
// Spec.Activity.WindowSeconds (900s = 15m). The reconciler substitutes this
// value when Spec.Activity is nil OR WindowSeconds is zero — both shapes
// reach us on the fake client used by unit tests, where CRD defaulting does
// not run. Production envtest/apiserver paths default the field server-side
// before we ever see it.
const activityWindowDefault = 15 * time.Minute

// computeActivity runs the Activity sampler (if enabled) and returns the
// contribution to this policy's floor (sum of counts for label sets that are
// supersets of the policy's github.labels filter), the top-N label-set
// entries for status visibility, the full per-label-set map (for the gauge
// metric), and any sampler error. A nil Activity or a disabled config yields
// zero contribution and no error. Alongside an error the contribution may be too
// low.
func (r *WarmRunnerPolicyReconciler) computeActivity(
	ctx context.Context,
	pol *v1alpha1.WarmRunnerPolicy,
) (int32, []v1alpha1.PredictedLabelSet, map[string]int, error) {
	defer r.emitActiveWindowMetrics(pol)

	pol.Status.ActiveUntil = nil
	pol.Status.LastEventSource = ""
	if pol.Spec.Activity != nil && !pol.Spec.Activity.Enabled {
		return 0, nil, nil, nil
	}
	// Pushes and jobs for other pools may have no matching labels yet.
	// Sample triggered workflows at head_sha in that case.
	if pol.Spec.GitHubAppRef != nil && r.EventFeed != nil {
		contrib, matched, per, origin, until := r.computeActivityFromFeed(pol)
		if contrib > 0 {
			pol.Status.LastEventSource = origin
			pol.Status.ActiveUntil = until
			return contrib, matched, per, nil
		}
	}
	if r.Activity == nil {
		return 0, nil, nil, nil
	}

	window := activityWindowDefault
	if pol.Spec.Activity != nil && pol.Spec.Activity.WindowSeconds > 0 {
		window = time.Duration(pol.Spec.Activity.WindowSeconds) * time.Second
	}

	// Built-in denylist always applies; user-supplied entries are appended,
	// never replace the builtin.
	denylist := append([]string(nil), activity.BuiltinDenylist...)
	if pol.Spec.Activity != nil {
		denylist = append(denylist, pol.Spec.Activity.BotLoginDenylist...)
	}

	// Reuse the same token resolution the predictor uses so a misconfigured
	// Secret surfaces once via ActivityAvailable/PredictorAvailable rather
	// than twice via parallel resolvers diverging.
	token, terr := r.predictorToken(ctx, pol)
	if terr != nil {
		return 0, nil, nil, terr
	}

	// On an error sample holds what could be read, which may still raise the floor.
	sample, err := r.Activity.Sample(ctx, pol.Spec.GitHub.Owner, pol.Spec.GitHub.Repository, token, window, denylist)

	var contrib int32
	matched := make([]v1alpha1.PredictedLabelSet, 0, len(sample.PerLabelSet))
	want := pol.Spec.GitHub.Labels
	for key, count := range sample.PerLabelSet {
		labels := splitLabelSetKey(key)
		if !labelsSuperset(labels, want) {
			continue
		}
		contrib += int32(count)                                                                    //nolint:gosec // job counts are bounded by runsCap
		matched = append(matched, v1alpha1.PredictedLabelSet{Labels: labels, Count: int32(count)}) //nolint:gosec
	}

	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Count != matched[j].Count {
			return matched[i].Count > matched[j].Count
		}
		return predictor.LabelSetKey(matched[i].Labels) < predictor.LabelSetKey(matched[j].Labels)
	})
	if len(matched) > activityTopN {
		matched = matched[:activityTopN]
	}
	if pol.Spec.GitHubAppRef != nil && len(matched) > 0 {
		pol.Status.LastEventSource = v1alpha1.LastEventSourcePoll
		pol.Status.ActiveUntil = &metav1.Time{Time: time.Now().Add(window)}
	}
	if len(matched) == 0 {
		matched = nil
	}
	return contrib, matched, sample.PerLabelSet, err
}

// computeActivityFromFeed reads a Snapshot for the policy's repo and
// returns the contribution + label sets, plus the resolved event source
// and the derived activeUntil. When the feed has no events or its last
// event is older than the active window, it returns zero contribution
// and an empty source (indicating the caller should fall back to poll).
func (r *WarmRunnerPolicyReconciler) computeActivityFromFeed(
	pol *v1alpha1.WarmRunnerPolicy,
) (int32, []v1alpha1.PredictedLabelSet, map[string]int, string, *metav1.Time) {
	window := defaultActiveWindow
	if pol.Spec.ActiveWindowSeconds != nil && *pol.Spec.ActiveWindowSeconds > 0 {
		window = time.Duration(*pol.Spec.ActiveWindowSeconds) * time.Second
	}
	perLabelSet, windowStart := r.EventFeed.Snapshot(webhookKey(pol), window)
	if windowStart.IsZero() || time.Since(windowStart) >= window {
		return 0, nil, nil, "", nil
	}
	activeUntil := &metav1.Time{Time: windowStart.Add(window)}

	var contrib int32
	matched := make([]v1alpha1.PredictedLabelSet, 0, len(perLabelSet))
	want := pol.Spec.GitHub.Labels
	for key, count := range perLabelSet {
		labels := splitLabelSetKey(key)
		if !labelsSuperset(labels, want) {
			continue
		}
		contrib += int32(count)                                                                    //nolint:gosec // job counts are bounded
		matched = append(matched, v1alpha1.PredictedLabelSet{Labels: labels, Count: int32(count)}) //nolint:gosec
	}
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Count != matched[j].Count {
			return matched[i].Count > matched[j].Count
		}
		return predictor.LabelSetKey(matched[i].Labels) < predictor.LabelSetKey(matched[j].Labels)
	})
	if len(matched) > activityTopN {
		matched = matched[:activityTopN]
	}
	if len(matched) == 0 {
		matched = nil
	}
	return contrib, matched, perLabelSet, v1alpha1.LastEventSourceWebhook, activeUntil
}

// emitActiveWindowMetrics updates warmrunners_active_window_seconds_remaining
// and warmrunners_active_window_expiries_total for pol's repo, based on
// pol.Status.ActiveUntil as left by computeActivityFromFeed / the poll
// fallback. Detects the transition from "was active" to "now expired" via
// r.prevActiveUntil, keyed by policy name, and increments the expiry counter
// exactly once per transition.
func (r *WarmRunnerPolicyReconciler) emitActiveWindowMetrics(pol *v1alpha1.WarmRunnerPolicy) {
	repo := pol.Spec.GitHub.Owner + "/" + pol.Spec.GitHub.Repository
	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prevActiveUntil == nil {
		r.prevActiveUntil = make(map[string]*time.Time)
	}
	prev := r.prevActiveUntil[pol.Name]

	cur := pol.Status.ActiveUntil
	if cur != nil && cur.After(now) {
		activeWindowRemainingGauge.WithLabelValues(repo).Set(time.Until(cur.Time).Seconds())
		t := cur.Time
		r.prevActiveUntil[pol.Name] = &t
		return
	}

	if prev != nil {
		activeWindowExpiries.WithLabelValues(repo).Inc()
		activeWindowRemainingGauge.WithLabelValues(repo).Set(0)
	}
	r.prevActiveUntil[pol.Name] = nil
}

// emitActivityJobsMetrics is the activity sibling of emitPredictedJobsMetrics:
// one warmrunners_activity_jobs_total sample per label set, with stale-key
// pruning to bound cardinality.
func (r *WarmRunnerPolicyReconciler) emitActivityJobsMetrics(policy string, perLabelSet map[string]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prevActivityLabels == nil {
		r.prevActivityLabels = make(map[string]map[string]struct{})
	}
	prev := r.prevActivityLabels[policy]
	curr := make(map[string]struct{}, len(perLabelSet))
	for key, count := range perLabelSet {
		activityJobsGauge.WithLabelValues(policy, key).Set(float64(count))
		curr[key] = struct{}{}
	}
	for key := range prev {
		if _, ok := curr[key]; !ok {
			activityJobsGauge.DeleteLabelValues(policy, key)
		}
	}
	r.prevActivityLabels[policy] = curr
}

// emitPredictedJobsMetrics sets one warmrunners_predicted_jobs_total sample
// per label set in this reconcile's prediction and prunes samples from
// label sets seen on the previous reconcile but absent now.
func (r *WarmRunnerPolicyReconciler) emitPredictedJobsMetrics(policy string, perLabelSet map[string]int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prevPredictedLabels == nil {
		r.prevPredictedLabels = make(map[string]map[string]struct{})
	}
	prev := r.prevPredictedLabels[policy]
	curr := make(map[string]struct{}, len(perLabelSet))
	for key, count := range perLabelSet {
		predictedJobsGauge.WithLabelValues(policy, key).Set(float64(count))
		curr[key] = struct{}{}
	}
	for key := range prev {
		if _, ok := curr[key]; !ok {
			predictedJobsGauge.DeleteLabelValues(policy, key)
		}
	}
	r.prevPredictedLabels[policy] = curr
}

func setCondition(p *v1alpha1.WarmRunnerPolicy, ctype string, ok bool, reason, msg string, generation int64) {
	status := metav1.ConditionTrue
	if !ok {
		status = metav1.ConditionFalse
	}
	// Delegate to apimachinery so LastTransitionTime only advances when Status
	// actually transitions. Rewriting it on every reconcile produces a fresh
	// status payload per loop and triggers resource-version conflicts under
	// continuous reconcile pressure.
	meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{
		Type:               ctype,
		Status:             status,
		Reason:             reason,
		Message:            msg,
		ObservedGeneration: generation,
	})
}
