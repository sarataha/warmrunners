// internal/controller/failed_read_test.go
package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sarataha/warmrunners/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	networkError = -1
	brokenFile   = -2
)

// partialGitHub answers every read but the one whose path and query contain
// failing. The demand poller's own reads always succeed and find nothing. Each
// other read has a single reader, the predictor or the activity sampler.
type partialGitHub struct {
	failing string
	failure int // an HTTP status, networkError or brokenFile
}

func (g *partialGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	target := req.URL.Path + "?" + req.URL.RawQuery
	status, body := http.StatusOK, g.body(req)
	if body == "" {
		status = http.StatusNotFound
	}
	if g.failing != "" && strings.Contains(target, g.failing) {
		switch g.failure {
		case networkError:
			return nil, errors.New("connection reset")
		case brokenFile:
			body = "jobs: [not, a, workflow"
		default:
			status = g.failure
		}
	}
	return &http.Response{
		StatusCode: status, Status: fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: req,
	}, nil
}

func (g *partialGitHub) body(req *http.Request) string {
	run := func(id int, file string) string {
		return fmt.Sprintf(`{"id":%d,"event":"push","path":".github/workflows/%s","head_sha":%q,"created_at":%q,"actor":{"login":"octo","type":"User"}}`,
			id, file, callsSHA, time.Now().UTC().Format(time.RFC3339))
	}
	jobs := func(names ...string) string {
		var sb strings.Builder
		sb.WriteString("jobs:\n  build: {runs-on: [self-hosted]}\n")
		for _, n := range names {
			sb.WriteString("  " + n + "\n")
		}
		return sb.String()
	}
	const next = "{needs: build, runs-on: [self-hosted]}"
	path, query := req.URL.Path, req.URL.Query()
	switch {
	case strings.HasSuffix(path, "/actions/runs") && query.Has("created"):
		return `{"workflow_runs":[` + run(11, "act1.yml") + "," + run(12, "act2.yml") + `]}`
	case strings.HasSuffix(path, "/actions/runs") && query.Get("status") == "pending":
		return `{"workflow_runs":[` + run(1, "pred1.yml") + "," + run(2, "pred2.yml") + `]}`
	case strings.HasSuffix(path, "/actions/runs"):
		return `{"workflow_runs":[]}`
	case strings.HasSuffix(path, "/jobs"):
		return `{"jobs":[{"name":"build","status":"in_progress","labels":["self-hosted"]}]}`
	case strings.HasSuffix(path, "/pred1.yml"): // 3 imminent jobs, and 1 in sub.yml
		return jobs("a: "+next, "b: "+next, "c: "+next, "d: {needs: build, uses: ./.github/workflows/sub.yml}")
	case strings.HasSuffix(path, "/sub.yml"):
		return "jobs:\n  sub: {runs-on: [self-hosted]}\n"
	case strings.HasSuffix(path, "/pred2.yml"): // 1 imminent job
		return jobs("a: " + next)
	case strings.HasSuffix(path, "/act1.yml"): // 2 jobs
		return jobs("a: " + next)
	case strings.HasSuffix(path, "/act2.yml"): // 1 job
		return jobs()
	}
	return ""
}

// partialReads lists every read of the predictor and activity sampler, with the
// counts that are left when only that read fails. Healthy counts are 5 and 3.
var partialReads = []struct {
	name, target, condition string
	predicted, activity     int32
	oneRun, file            bool
}{
	{name: "predictor run listing", target: "status=pending", condition: "PredictorAvailable", predicted: 0, activity: 3},
	{name: "predictor jobs", target: "/runs/1/jobs", condition: "PredictorAvailable", predicted: 1, activity: 3, oneRun: true},
	{name: "predictor workflow file", target: "/pred1.yml", condition: "PredictorAvailable", predicted: 1, activity: 3, oneRun: true, file: true},
	{name: "predictor reusable workflow", target: "/sub.yml", condition: "PredictorAvailable", predicted: 4, activity: 3, oneRun: true, file: true},
	{name: "activity run listing", target: "created=", condition: "ActivityAvailable", predicted: 5, activity: 0},
	{name: "activity workflow file", target: "/act1.yml", condition: "ActivityAvailable", predicted: 5, activity: 1, oneRun: true, file: true},
}

// newPartialHarness starts from the given floor, past any cooldown.
func newPartialHarness(t *testing.T, floor int64, failing string, failure int) (*callsHarness, *partialGitHub) {
	t.Helper()
	h := newCallsHarness(t, map[string]string{"p": "tok"})
	gh := &partialGitHub{failing: failing, failure: failure}
	http.DefaultTransport = gh // newCallsHarness restores the original
	h.setRunnerSet("minRunners", floor)
	return h, gh
}

func (h *callsHarness) setRunnerSet(field string, value int64) {
	h.t.Helper()
	set := newARC(0)
	if err := h.cl.Get(context.Background(), client.ObjectKeyFromObject(set), set); err != nil {
		h.t.Fatal(err)
	}
	_ = unstructured.SetNestedField(set.Object, value, "spec", field)
	if err := h.cl.Update(context.Background(), set); err != nil {
		h.t.Fatal(err)
	}
}

func checkCondition(t *testing.T, st v1alpha1.WarmRunnerPolicyStatus, name string, want metav1.ConditionStatus) {
	t.Helper()
	c := findCondition(st.Conditions, name)
	if c == nil || c.Status != want || (want == metav1.ConditionFalse && c.Message == "") {
		t.Errorf("%s = %+v, want %s", name, c, want)
	}
}

func TestReconcile_FailedSignalReadRaisesButNeverLowers(t *testing.T) {
	failures := map[string]int{"401": 401, "403": 403, "429": 429, "500": 500, "network": networkError}
	for _, read := range partialReads {
		for name, failure := range failures {
			t.Run(read.name+"/"+name+"/lower", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h, gh := newPartialHarness(t, 9, read.target, failure)
					_, st := h.reconcile("p")
					if got := h.minRunners(); got != 9 || st.DesiredFloor != 9 {
						t.Errorf("minRunners=%d desired=%d, want 9 held", got, st.DesiredFloor)
					}
					checkCondition(t, st, read.condition, metav1.ConditionFalse)
					checkCondition(t, st, "DemandSourceAvailable", metav1.ConditionTrue)
					if st.PredictedFloor != read.predicted || st.ActivityFloor != read.activity {
						t.Errorf("predicted=%d activity=%d, want %d and %d",
							st.PredictedFloor, st.ActivityFloor, read.predicted, read.activity)
					}

					gh.failing = ""
					time.Sleep(callsPoll)
					_, st = h.reconcile("p")
					if got := h.minRunners(); got != 5 {
						t.Errorf("minRunners = %d once the read works, want 5", got)
					}
					checkCondition(t, st, read.condition, metav1.ConditionTrue)
				})
			})
			t.Run(read.name+"/"+name+"/raise", func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h, _ := newPartialHarness(t, 0, read.target, failure)
					_, st := h.reconcile("p")
					want := int64(max(read.predicted, read.activity))
					if got := h.minRunners(); got != want {
						t.Errorf("minRunners = %d, want it raised to %d", got, want)
					}
					checkCondition(t, st, read.condition, metav1.ConditionFalse)
				})
			})
		}
	}
}

// One deleted or broken workflow must not hold the floor up forever.
func TestReconcile_MissingOrBrokenWorkflowDoesNotHoldFloor(t *testing.T) {
	for _, read := range partialReads {
		for name, failure := range map[string]int{"404": http.StatusNotFound, "broken": brokenFile} {
			if !read.oneRun || (failure == brokenFile && !read.file) {
				continue
			}
			t.Run(read.name+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h, _ := newPartialHarness(t, 9, read.target, failure)
					_, st := h.reconcile("p")
					want := int64(max(read.predicted, read.activity))
					if got := h.minRunners(); got != want {
						t.Errorf("minRunners = %d, want it lowered to %d", got, want)
					}
					checkCondition(t, st, read.condition, metav1.ConditionTrue)
				})
			})
		}
	}
}

func TestReconcile_CapsApplyDuringFailedSignalRead(t *testing.T) {
	for _, limit := range []string{"floor.max", "backend maximum"} {
		t.Run(limit, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, _ := newPartialHarness(t, 9, "created=", http.StatusForbidden)
				if limit == "backend maximum" {
					h.setRunnerSet("maxRunners", 4)
				} else {
					var pol v1alpha1.WarmRunnerPolicy
					if err := h.cl.Get(context.Background(), types.NamespacedName{Name: "p", Namespace: "default"}, &pol); err != nil {
						t.Fatal(err)
					}
					pol.Spec.Floor.Max = 4
					if err := h.cl.Update(context.Background(), &pol); err != nil {
						t.Fatal(err)
					}
				}
				h.reconcile("p")
				if got := h.minRunners(); got != 4 {
					t.Errorf("minRunners = %d, want it capped at 4", got)
				}
			})
		})
	}
}

// approvingGitHub has one run that waits for approval and is queued as soon as
// the demand poller has read the run listings.
type approvingGitHub struct {
	partialGitHub
	approved bool
}

func (g *approvingGitHub) RoundTrip(req *http.Request) (*http.Response, error) {
	status := req.URL.Query().Get("status")
	switch {
	case status == "waiting" && !g.approved, status == "queued" && g.approved:
		u := *req.URL
		u.RawQuery = "status=pending" // the listing that partialGitHub fills
		req = req.Clone(req.Context())
		req.URL = &u
	case status == "pending":
		return &http.Response{
			StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(`{"workflow_runs":[]}`)), Request: req,
		}, nil
	}
	resp, err := g.partialGitHub.RoundTrip(req)
	if status == "in_progress" {
		g.approved = true
	}
	return resp, err
}

// The predictor must not combine an old queued listing with a new waiting one,
// or a run that moves between them is in neither.
func TestReconcile_PredictorSeesRunQueuedDuringReconcile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newPartialHarness(t, 9, "", 0)
		http.DefaultTransport = &approvingGitHub{}
		_, st := h.reconcile("p")
		if st.PredictedFloor != 5 || h.minRunners() != 5 {
			t.Errorf("predicted=%d minRunners=%d, want 5 and 5", st.PredictedFloor, h.minRunners())
		}
	})
}

// Turning a failing signal off releases the floor, and must clear its condition.
func TestReconcile_DisablingFailedSignalReleasesFloor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := newPartialHarness(t, 9, "contents/", http.StatusForbidden)
		_, st := h.reconcile("p")
		if h.minRunners() != 9 {
			t.Fatalf("minRunners = %d, want 9 held", h.minRunners())
		}
		for _, name := range []string{"PredictorAvailable", "ActivityAvailable"} {
			checkCondition(t, st, name, metav1.ConditionFalse)
			if c := findCondition(st.Conditions, name); c == nil || !strings.Contains(c.Message, "contents:read") {
				t.Errorf("%s = %+v, want a message that names the missing permission", name, c)
			}
		}

		var pol v1alpha1.WarmRunnerPolicy
		if err := h.cl.Get(context.Background(), types.NamespacedName{Name: "p", Namespace: "default"}, &pol); err != nil {
			t.Fatal(err)
		}
		pol.Spec.Predictor = &v1alpha1.PredictorConfig{Enabled: false}
		pol.Spec.Activity = &v1alpha1.ActivityConfig{Enabled: false}
		if err := h.cl.Update(context.Background(), &pol); err != nil {
			t.Fatal(err)
		}
		_, st = h.reconcile("p")
		if h.minRunners() != 0 {
			t.Errorf("minRunners = %d, want 0 once the signals are off", h.minRunners())
		}
		for _, name := range []string{"PredictorAvailable", "ActivityAvailable"} {
			if c := findCondition(st.Conditions, name); c != nil {
				t.Errorf("%s = %+v, want it removed", name, c)
			}
		}
	})
}
