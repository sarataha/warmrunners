package controller

import (
	"context"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/sarataha/warmrunners/api/v1alpha1"
	"github.com/sarataha/warmrunners/internal/activity"
	"github.com/sarataha/warmrunners/internal/scheduler"
	"github.com/sarataha/warmrunners/internal/webhook"
)

var _ = Describe("Webhook wakeup", func() {
	It("observes a queued job before the next five-minute poll", func() {
		mgr, err := ctrl.NewManager(cfg, ctrl.Options{Metrics: metricsserver.Options{BindAddress: "0"}})
		Expect(err).NotTo(HaveOccurred())
		feed := activity.NewInMemoryEventFeed(logr.Discard())
		r := &WarmRunnerPolicyReconciler{
			Client:        mgr.GetClient(),
			Scheduler:     scheduler.NewHeuristic(),
			Demand:        stubDemand{},
			AdapterFunc:   envtestAdapter,
			EventFeed:     feed,
			WebhookEvents: make(chan event.TypedGenericEvent[string], 1),
		}
		Expect(r.SetupWithManager(mgr)).To(Succeed())
		p := newPolicy()
		p.Name = "webhook-wakeup"
		p.Spec.QueueRule.PollInterval.Duration = 5 * time.Minute
		p.Spec.GitHubAppRef = &v1alpha1.LocalObjectRef{Name: "app"}
		p.Spec.GitHub.Labels = []string{"linux"}
		Expect(k8sClient.Create(ctx, p)).To(Succeed())
		DeferCleanup(func() { Expect(k8sClient.Delete(ctx, p)).To(Succeed()) })
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- mgr.Start(runCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done, 10*time.Second).Should(Receive(BeNil()))
		})
		read := func() v1alpha1.WarmRunnerPolicyStatus {
			var got v1alpha1.WarmRunnerPolicy
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(p), &got)).To(Succeed())
			return got.Status
		}
		Eventually(func() bool { return read().LastReconcileTime != nil }, 10*time.Second).Should(BeTrue())
		Expect(read().ActivityFloor).To(BeZero())
		d := webhook.NewDispatcher(feed, r.NotifyWebhook, logr.Discard())
		body := []byte(`{"action":"queued","repository":{"full_name":"Org/Repo"},"workflow_job":{"run_id":123,"labels":["linux"]}}`)
		Expect(d.Handle(ctx, "workflow_job", "app", body)).To(Succeed())
		Eventually(func() int32 { return read().ActivityFloor }, time.Second, 20*time.Millisecond).Should(Equal(int32(1)))
	})
})
