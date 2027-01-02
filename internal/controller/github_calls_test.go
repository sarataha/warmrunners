// internal/controller/github_calls_test.go
package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sarataha/warmrunners/api/v1alpha1"
	"github.com/sarataha/warmrunners/internal/activity"
	"github.com/sarataha/warmrunners/internal/predictor"
	"github.com/sarataha/warmrunners/internal/scheduler"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	callsSHA      = "0123456789abcdef0123456789abcdef01234567"
	callsPoll     = 30 * time.Second
	callsWorkflow = `name: ci
on: push
jobs:
  build:
    runs-on: [self-hosted]
    steps: [{run: "true"}]
  test:
    needs: build
    runs-on: [self-hosted]
    steps: [{run: "true"}]
`
)

// fakeGitHub replaces http.DefaultTransport, which every GitHub client in the
// controller falls back to, so a call cannot bypass the count. Like GitHub, it
// varies ETags by credentials and answers a matching If-None-Match with 304.
type fakeGitHub struct {
	mu      sync.Mutex
	calls   []ghCall
	started time.Time
	fail    bool
	// exhausted refuses every request that uses quota. A 304 uses none.
	exhausted bool
}

type ghCall struct {
	url, auth, ifNoneMatch, etag string
	status                       int
}

func (g *fakeGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	rec := httptest.NewRecorder()
	auth, inm := req.Header.Get("Authorization"), req.Header.Get("If-None-Match")
	switch body, ok := g.body(req); {
	case g.fail:
		rec.WriteHeader(http.StatusInternalServerError)
	case !ok:
		rec.WriteHeader(http.StatusNotFound)
	default:
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(auth+"\x00"+body)))
		rec.Header().Set("ETag", etag)
		if inm == etag {
			rec.WriteHeader(http.StatusNotModified)
		} else if g.exhausted {
			rec.WriteHeader(http.StatusForbidden)
		} else {
			_, _ = rec.WriteString(body)
		}
	}
	g.calls = append(g.calls, ghCall{url: req.URL.String(), auth: auth, ifNoneMatch: inm, etag: rec.Header().Get("ETag"), status: rec.Code})
	return rec.Result(), nil
}

// body serves two in-progress runs and one queued run of the same commit.
func (g *fakeGitHub) body(req *http.Request) (string, bool) {
	const repo = "/repos/org/repo/"
	path := req.URL.Path
	if req.URL.Host != "api.github.com" || !strings.HasPrefix(path, repo) {
		return "", false
	}
	path = strings.TrimPrefix(path, repo)
	switch {
	case path == "actions/runs":
		ids := map[string][]int{"in_progress": {1, 2}, "queued": {3}}[req.URL.Query().Get("status")]
		if req.URL.Query().Has("created") {
			ids = []int{3, 2, 1}
		}
		runs := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			runs = append(runs, map[string]any{
				"id": id, "event": "push", "path": ".github/workflows/ci.yml", "head_sha": callsSHA,
				"created_at": g.started.UTC().Format(time.RFC3339),
				"actor":      map[string]any{"login": "octo", "type": "User"},
			})
		}
		return mustJSON(map[string]any{"total_count": len(runs), "workflow_runs": runs}), true
	case strings.HasPrefix(path, "actions/runs/") && strings.HasSuffix(path, "/jobs"):
		// Run 1 is in progress but still has a queued job.
		jobs := []map[string]any{{"name": "build", "status": "in_progress", "labels": []string{"self-hosted"}}}
		switch path {
		case "actions/runs/1/jobs":
			jobs = append(jobs, map[string]any{"name": "test", "status": "queued", "labels": []string{"self-hosted"}})
		case "actions/runs/3/jobs":
			jobs[0]["status"] = "queued"
		}
		return mustJSON(map[string]any{"total_count": len(jobs), "jobs": jobs}), true
	case path == "contents/.github/workflows/ci.yml" && req.URL.Query().Get("ref") == callsSHA:
		return callsWorkflow, true
	}
	return "", false
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// take returns the calls made since the last take.
func (g *fakeGitHub) take() []ghCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := g.calls
	g.calls = nil
	return out
}

// charged counts calls that use primary rate limit: everything but a 304.
func charged(calls []ghCall) int {
	n := 0
	for _, c := range calls {
		if c.status != http.StatusNotModified {
			n++
		}
	}
	return n
}

func describe(calls []ghCall) string {
	lines := make([]string, 0, len(calls))
	for _, c := range calls {
		lines = append(lines, fmt.Sprintf("  %d %s", c.status, strings.TrimPrefix(c.url, "https://api.github.com/repos/org/repo/")))
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// checkOwnData fails if calls use another token, or an ETag that GitHub issued
// during earlier calls, which were made with another token.
func checkOwnData(t *testing.T, calls, earlier []ghCall, token string) {
	t.Helper()
	foreign := make(map[string]bool)
	for _, c := range earlier {
		foreign[c.etag] = true
	}
	for _, c := range calls {
		if c.auth != "Bearer "+token || (c.ifNoneMatch != "" && foreign[c.ifNoneMatch]) {
			t.Errorf("%s: Authorization=%q If-None-Match=%q, want only %s and its own ETags", c.url, c.auth, c.ifNoneMatch, token)
		}
	}
	if charged(calls) != charged(earlier) {
		t.Errorf("%d charged calls, want %d as on a cold start", charged(calls), charged(earlier))
	}
}

type callsHarness struct {
	t  *testing.T
	gh *fakeGitHub
	cl client.Client
	r  *WarmRunnerPolicyReconciler
}

// newCallsHarness wires the reconciler the way cmd/main.go does, with Demand
// nil. Call it inside a synctest bubble: the clock is then fake.
func newCallsHarness(t *testing.T, tokens map[string]string) *callsHarness {
	t.Helper()
	gh := &fakeGitHub{started: time.Now()}
	prev := http.DefaultTransport
	http.DefaultTransport = gh
	t.Cleanup(func() { http.DefaultTransport = prev })

	sch := runtime.NewScheme()
	_ = v1alpha1.AddToScheme(sch)
	_ = corev1.AddToScheme(sch)
	arc := newARC(0)
	objs := []client.Object{arc}
	for name, token := range tokens {
		pol := newPolicy()
		pol.Name = name
		pol.Spec.GitHub.Labels = []string{"self-hosted"}
		pol.Spec.GitHub.Auth.SecretRef = corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: name}, Key: "token",
		}
		objs = append(objs, pol, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
			Data:       map[string][]byte{"token": []byte(token + "\n")},
		})
	}
	cl := fake.NewClientBuilder().WithScheme(sch).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.WarmRunnerPolicy{}).Build()

	hc := &http.Client{Timeout: 10 * time.Second}
	fetcher := predictor.NewWorkflowFetcher(hc, "test")
	return &callsHarness{t: t, gh: gh, cl: cl, r: &WarmRunnerPolicyReconciler{
		Client: cl, Scheme: sch, Scheduler: scheduler.NewHeuristic(),
		GitHubHTTPTimeout: 10 * time.Second,
		Predictor:         predictor.NewWorkflowNeedsGraph(hc, fetcher, 0),
		Activity:          activity.NewWorkflowRunsSampler(hc, fetcher, 0),
	}}
}

// reconcile runs one pass and returns its GitHub calls and resulting status.
func (h *callsHarness) reconcile(name string) ([]ghCall, v1alpha1.WarmRunnerPolicyStatus) {
	h.t.Helper()
	key := types.NamespacedName{Name: name, Namespace: "default"}
	if _, err := h.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: key}); err != nil {
		h.t.Fatal(err)
	}
	var pol v1alpha1.WarmRunnerPolicy
	if err := h.cl.Get(context.Background(), key, &pol); err != nil {
		h.t.Fatal(err)
	}
	return h.gh.take(), pol.Status
}

func (h *callsHarness) minRunners() int64 {
	h.t.Helper()
	got := newARC(0)
	if err := h.cl.Get(context.Background(), client.ObjectKeyFromObject(got), got); err != nil {
		h.t.Fatal(err)
	}
	v, _, _ := unstructured.NestedInt64(got.Object, "spec", "minRunners")
	return v
}

func (h *callsHarness) checkDecision(st v1alpha1.WarmRunnerPolicyStatus) {
	h.t.Helper()
	// Runs 2 and 3 each have an imminent "test" job. Activity counts both jobs
	// of all three runs. The queue holds run 3's build and run 1's test.
	if st.PredictedFloor != 2 || st.ActivityFloor != 6 || st.AppliedFloor != 6 || st.LastQueueDepth != 2 {
		h.t.Errorf("predicted=%d activity=%d applied=%d queue=%d, want 2, 6, 6, 2",
			st.PredictedFloor, st.ActivityFloor, st.AppliedFloor, st.LastQueueDepth)
	}
	if got := h.minRunners(); got != 6 {
		h.t.Errorf("minRunners = %d, want 6", got)
	}
}

func TestReconcile_GitHubCallsForTwoReconciles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCallsHarness(t, map[string]string{"p": "tok"})
		for i, want := range []struct{ sent, charged int }{{12, 10}, {11, 0}} {
			calls, st := h.reconcile("p")
			t.Logf("reconcile %d: %d sent, %d charged\n%s", i+1, len(calls), charged(calls), describe(calls))
			h.checkDecision(st)
			if len(calls) != want.sent || charged(calls) != want.charged {
				t.Errorf("reconcile %d: %d sent, %d charged; want %d sent, %d charged",
					i+1, len(calls), charged(calls), want.sent, want.charged)
			}
			time.Sleep(callsPoll)
		}
	})
}

func TestReconcile_ChangedTokenStartsCold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCallsHarness(t, map[string]string{"p": "old"})
		first, _ := h.reconcile("p")

		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "default"},
			Data:       map[string][]byte{"token": []byte("new")},
		}
		if err := h.cl.Update(context.Background(), secret); err != nil {
			t.Fatal(err)
		}
		calls, st := h.reconcile("p")
		h.checkDecision(st)
		if len(calls) != len(first) {
			t.Errorf("%d calls after the token changed, want %d as on a cold start", len(calls), len(first))
		}
		checkOwnData(t, calls, first, "new")
	})
}

func TestReconcile_TokensDoNotShareCachedData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCallsHarness(t, map[string]string{"a": "tok-a", "b": "tok-b"})
		first, _ := h.reconcile("a")
		second, _ := h.reconcile("b")
		if len(second) != len(first) {
			t.Errorf("policy b made %d calls, want %d: it must not reuse policy a's data", len(second), len(first))
		}
		checkOwnData(t, second, first, "tok-b")
	})
}

func TestReconcile_FailedGitHubReadKeepsFloorWithWarmCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCallsHarness(t, map[string]string{"p": "tok"})
		h.reconcile("p")
		time.Sleep(time.Hour) // past the activity window and the cooldown

		h.gh.fail = true
		calls, st := h.reconcile("p")
		if got := h.minRunners(); got != 6 || st.AppliedFloor != 6 {
			t.Errorf("minRunners=%d applied=%d, want 6 and 6 after a failed read", got, st.AppliedFloor)
		}
		for _, c := range st.Conditions {
			if c.Type == "DemandSourceAvailable" && c.Status != metav1.ConditionFalse {
				t.Errorf("DemandSourceAvailable = %s, want False", c.Status)
			}
		}
		// Four demand attempts, then one each for the predictor and activity.
		if len(calls) != 6 {
			t.Errorf("%d calls, want 6\n%s", len(calls), describe(calls))
		}
	})
}

// Demand can succeed on 304s alone, so it no longer fails together with the
// other reads when the quota runs out. Their failure has to hold the floor.
func TestReconcile_ExhaustedQuotaKeepsFloorWithWarmCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newCallsHarness(t, map[string]string{"p": "tok"})
		h.reconcile("p")
		h.gh.exhausted = true
		time.Sleep(6 * time.Minute) // the activity query has moved on, so it is charged

		_, st := h.reconcile("p")
		if got := h.minRunners(); got != 6 || st.AppliedFloor != 6 {
			t.Errorf("minRunners=%d applied=%d, want 6 and 6", got, st.AppliedFloor)
		}
		checkCondition(t, st, "DemandSourceAvailable", metav1.ConditionTrue)
		checkCondition(t, st, "ActivityAvailable", metav1.ConditionFalse)
	})
}
