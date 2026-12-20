package controller

import (
	"context"
	"strings"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/sarataha/warmrunners/api/v1alpha1"
)

func webhookKey(p *v1alpha1.WarmRunnerPolicy) string {
	return p.Spec.GitHubAppRef.Name + "/" + strings.ToLower(p.Spec.GitHub.Owner+"/"+p.Spec.GitHub.Repository)
}

// NotifyWebhook wakes the controller after the feed has been updated. During
// bursts, the next scheduled reconciliation still sees every recorded job.
func (r *WarmRunnerPolicyReconciler) NotifyWebhook(key string) {
	select {
	case r.WebhookEvents <- event.TypedGenericEvent[string]{Object: key}:
	default:
		ctrl.Log.Info("Webhook queue full, deferring to scheduled reconcile", "repository", key)
	}
}

func (r *WarmRunnerPolicyReconciler) requestsForWebhook(ctx context.Context, key string) []ctrl.Request {
	var policies v1alpha1.WarmRunnerPolicyList
	if err := r.List(ctx, &policies); err != nil {
		log.FromContext(ctx).Error(err, "List policies for webhook")
		return nil
	}
	var requests []ctrl.Request
	for i := range policies.Items {
		p := &policies.Items[i]
		if p.Spec.GitHubAppRef != nil && webhookKey(p) == key && (p.Spec.Activity == nil || p.Spec.Activity.Enabled) {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(p)})
		}
	}
	return requests
}
