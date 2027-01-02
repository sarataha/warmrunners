// internal/predictor/workflow_needs_graph.go
package predictor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/sarataha/warmrunners/internal/ghapi"
	"github.com/sarataha/warmrunners/internal/predictor/workflow"
)

// DefaultRunsCap is the per-poll cap on active workflow runs scanned for one
// repository when the constructor is given a non-positive value. It matches
// the v0.2.0 CRD default for spec.predictor.maxRunsPerPoll.
const DefaultRunsCap = 50

// listingCap is how many entries of a runs or jobs listing the predictor reads:
// GitHub's default page size. It requests ghapi.PageSize so that it can share
// the demand poller's responses, then keeps the first listingCap, so sharing
// does not change which runs and jobs it predicts from.
const listingCap = 30

// maxReusableDepth bounds the recursion through local reusable workflows. The
// spec sets this at 10. GitHub itself enforces a smaller cap at runtime, but
// 10 is a defensible static walk limit regardless of GitHub's current rule.
const maxReusableDepth = 10

// activeStatuses are the GitHub Actions run statuses that contribute to
// imminent demand. We poll each status separately so we can use a single
// ETag per status (the listing's response varies independently per filter).
var activeStatuses = []string{"in_progress", "queued", "pending", "requested", "waiting"}

// Hooks lets a caller (the v0.2.0 reconciler in Task 7) observe per-event
// signals without coupling the predictor to a metrics library. All callbacks
// are optional; nil hooks are no-ops.
//
// OnDynamicSkipped fires once per skipped job. Reasons:
//   - "runs_on_expr": runs-on is an unresolved expression.
//   - "matrix_expr":  matrix is an unresolved expression (e.g. fromJSON).
//   - "remote_uses":  job is a remote reusable workflow.
//   - "depth_exceeded": local reusable recursion exceeded maxReusableDepth.
//   - "cycle":        local reusable recursion detected a cycle.
//
// OnYAMLFetch fires once per call into the WorkflowFetcher. Granularity is
// "fetched" / "error" only — the underlying cache differentiates 200 vs 304
// internally but does not surface that today. A future fetcher API revision
// can promote "cached_304" to a first-class outcome.
type Hooks struct {
	OnDynamicSkipped func(reason string)
	OnYAMLFetch      func(result string)
}

// WorkflowNeedsGraph is the v0.2.0 Predictor implementation. It walks each
// active workflow run's needs: DAG by fetching the run's YAML at head_sha,
// parsing it via internal/predictor/workflow, and emitting one contribution
// per statically-decidable imminent job grouped by resolved runs-on labels.
//
// Concurrency: a single WorkflowNeedsGraph is safe for use by one reconcile
// goroutine at a time. The internal listing-ETag cache is locked so
// concurrent Predict calls do not corrupt state, but the predictor is not
// designed for high parallelism — one reconcile per policy is the cadence.
type WorkflowNeedsGraph struct {
	httpClient *http.Client
	fetcher    WorkflowFetcher
	runsCap    int
	baseURL    string

	listCache *ghapi.Cache

	hooks Hooks
}

// NewWorkflowNeedsGraph constructs a WorkflowNeedsGraph. httpClient supplies
// auth via its transport (same seam as the v0.1.1 poller). fetcher is the
// ETag-aware YAML cache from Task 4. runsCap <= 0 falls back to DefaultRunsCap.
func NewWorkflowNeedsGraph(httpClient *http.Client, fetcher WorkflowFetcher, runsCap int) *WorkflowNeedsGraph {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	if runsCap <= 0 {
		runsCap = DefaultRunsCap
	}
	return &WorkflowNeedsGraph{
		httpClient: httpClient,
		fetcher:    fetcher,
		runsCap:    runsCap,
		baseURL:    defaultGitHubAPI,
		listCache:  ghapi.NewCache(0),
	}
}

// WithHooks attaches optional observation callbacks. Returns the receiver so
// the constructor chain reads naturally: NewWorkflowNeedsGraph(...).WithHooks(h).
func (g *WorkflowNeedsGraph) WithHooks(h Hooks) *WorkflowNeedsGraph {
	g.hooks = h
	return g
}

// withBaseURL is an internal seam for tests that point at an httptest.Server.
func (g *WorkflowNeedsGraph) withBaseURL(u string) *WorkflowNeedsGraph {
	g.baseURL = u
	return g
}

// runRef is the minimal projection of a workflow run we need from the runs
// listing: ID for the jobs sub-call, path + head_sha for the YAML fetch.
type runRef = ghapi.WorkflowRun

// Predict implements the Predictor interface.
//
// Listing failures (runs or jobs HTTP error) surface as (Prediction{}, err)
// so the reconciler can mark PredictorAvailable=False. A failed read for one
// run (see ghapi.ReadFailed) drops that run, or only the sub-tree of a reusable
// workflow. The others still count, and the result comes with an error because
// it may be too low. A workflow that is missing or can't be parsed contributes
// nothing and is not an error, so that it can't hold the floor up forever.
func (g *WorkflowNeedsGraph) Predict(ctx context.Context, owner, repo, token string) (Prediction, error) {
	out := Prediction{PerLabelSet: make(map[string]int)}

	runs, err := g.listActiveRuns(ctx, owner, repo, token)
	if err != nil {
		return out, err
	}
	if len(runs) == 0 {
		return out, nil
	}

	var failed ghapi.RunErrors
	for _, run := range runs {
		failed.Add(run.ID, g.contributeRun(ctx, owner, repo, run, token, out.PerLabelSet))
	}
	return out, failed.Err()
}

// listActiveRuns issues one listing per active-status filter and unions the
// results, capped at runsCap distinct run IDs. It always asks GitHub, even for
// the listings that the demand poller has just read: a run that left "waiting"
// since then would otherwise be in neither listing.
//
// A listing-level HTTP error is fatal: we cannot reason about which runs are
// active and silently dropping all of them would understate predicted demand.
func (g *WorkflowNeedsGraph) listActiveRuns(ctx context.Context, owner, repo, token string) ([]runRef, error) {
	seen := make(map[int64]struct{})
	out := make([]runRef, 0, g.runsCap)
	for _, status := range activeStatuses {
		page, err := cachedGet[ghapi.RunsPage](ctx, g, ghapi.RunsURL(g.baseURL, owner, repo, status, 1), token, false)
		if err != nil {
			return nil, fmt.Errorf("list runs (status=%s): %w", status, err)
		}
		for _, r := range page.WorkflowRuns[:min(len(page.WorkflowRuns), listingCap)] {
			if _, dup := seen[r.ID]; dup {
				continue
			}
			seen[r.ID] = struct{}{}
			out = append(out, r)
			if len(out) >= g.runsCap {
				return out, nil
			}
		}
	}
	return out, nil
}

// contributeRun walks one run's needs: graph and adds its contributions to
// dst. It returns the error of a read that did not succeed. A parse error is
// not returned.
func (g *WorkflowNeedsGraph) contributeRun(ctx context.Context, owner, repo string, run runRef, token string, dst map[string]int) error {
	materialized, err := g.listJobs(ctx, owner, repo, run.ID, token)
	if err != nil {
		return fmt.Errorf("list jobs: %w", err)
	}

	body, err := g.fetcher.Fetch(ctx, owner, repo, run.Path, run.HeadSHA, token)
	if err != nil {
		g.emitYAMLFetch("error")
		return err
	}
	g.emitYAMLFetch("fetched")

	wf, err := workflow.Parse(body)
	if err != nil {
		return nil
	}

	visited := make(map[string]struct{})
	return g.walkWorkflow(ctx, owner, repo, run.HeadSHA, token, wf, materialized, visited, 0, dst)
}

// walkWorkflow walks one parsed workflow's jobs and folds contributions
// into dst. It walks every job and returns the first failed read of a reusable
// workflow. depth is the current reusable-workflow recursion depth; visited
// is the set of (owner/repo/path@sha) keys already on the call stack for
// cycle detection.
//
// For matrix jobs the parser resolves only the FIRST combo's runs-on (see
// internal/predictor/workflow/parse.go:resolveMatrixRunsOn). We emit
// len(Combos) contributions all keyed by that resolved label set. When the
// matrix expands runs-on across multiple distinct label sets (e.g.
// os: [linux, windows]), v0.2.0 collapses them to one key; a future parser
// revision can return per-combo label sets to lift this.
func (g *WorkflowNeedsGraph) walkWorkflow(
	ctx context.Context,
	owner, repo, headSHA, token string,
	wf workflow.Workflow,
	materialized map[string]struct{},
	visited map[string]struct{},
	depth int,
	dst map[string]int,
) error {
	var failed error
	for _, job := range wf.Jobs {
		// Materialized jobs are already owned by the reactive layer.
		if _, ok := materialized[job.ID]; ok {
			continue
		}
		// Imminent = every entry in Needs is materialized. The API only
		// surfaces materialized jobs, so treating any materialized job as a
		// satisfied need trades possible overprediction for earlier warming.
		if !allMaterialized(job.Needs, materialized) {
			continue
		}

		// Reusable-workflow handling (decided before Dynamic so a remote
		// `uses:` registers the right reason).
		if job.UsesRemote {
			g.emitDynamicSkipped("remote_uses")
			continue
		}
		if job.UsesLocal != "" {
			err := g.recurseLocal(ctx, owner, repo, headSHA, token, job.UsesLocal, materialized, visited, depth, dst)
			if failed == nil && ghapi.ReadFailed(err) {
				failed = err
			}
			continue
		}

		// Dynamic forms (runs-on expression, matrix expression) are skipped.
		// Job.Dynamic is the OR of the two; differentiate the reason for
		// observability.
		if job.RunsOn.Dynamic {
			g.emitDynamicSkipped("runs_on_expr")
			continue
		}
		if job.Matrix.Dynamic {
			g.emitDynamicSkipped("matrix_expr")
			continue
		}

		// Resolve the contribution label set. RunsOn.Group, if set, is
		// surfaced as a "group:<name>" pseudo-label prepended to the labels
		// list. This is a v0.2.0 pragmatic choice (spec is silent): it lets
		// a policy targeting a runner group filter on the group name via
		// its github.labels while still preserving the literal labels for
		// hashing. Alternative would have been to treat group as Dynamic;
		// that would silently zero out a common configuration shape.
		labels := resolveLabels(job.RunsOn)

		// Emit one contribution per matrix combo (or one if there is no
		// matrix). Each combo is folded into the same key today; see the
		// walkWorkflow doc-comment for the parser limitation.
		count := 1
		if len(job.Matrix.Combos) > 0 {
			count = len(job.Matrix.Combos)
		}
		key := LabelSetKey(labels)
		dst[key] += count
	}
	return failed
}

// recurseLocal loads a local reusable workflow at headSHA and walks it as
// if its jobs were the calling job's expansion. Bounded by maxReusableDepth
// with cycle detection on (owner/repo/path@sha). Errors are as in contributeRun.
func (g *WorkflowNeedsGraph) recurseLocal(
	ctx context.Context,
	owner, repo, headSHA, token, usesPath string,
	materialized map[string]struct{},
	visited map[string]struct{},
	depth int,
	dst map[string]int,
) error {
	if depth+1 > maxReusableDepth {
		g.emitDynamicSkipped("depth_exceeded")
		return nil
	}
	// Normalize a "./" prefix off the local uses: path so the cache key is
	// the same shape the contents API expects.
	path := strings.TrimPrefix(usesPath, "./")
	visitKey := owner + "/" + repo + "/" + path + "@" + headSHA
	if _, cycle := visited[visitKey]; cycle {
		g.emitDynamicSkipped("cycle")
		return nil
	}
	visited[visitKey] = struct{}{}
	defer delete(visited, visitKey)

	body, err := g.fetcher.Fetch(ctx, owner, repo, path, headSHA, token)
	if err != nil {
		g.emitYAMLFetch("error")
		// Reusable-workflow load failure: this sub-tree contributes nothing;
		// siblings continue (handled by the caller's loop).
		return err
	}
	g.emitYAMLFetch("fetched")

	wf, err := workflow.Parse(body)
	if err != nil {
		return nil
	}
	// A reusable workflow's jobs are not represented in the calling run's
	// jobs listing — they execute as their own jobs at runtime. Pass the
	// same materialized set so a job inside the reusable that happens to
	// share a name with a top-level materialized job is still skipped; in
	// practice the materialized set is per-run and the reusable's jobs
	// haven't appeared, so all interior jobs walk normally.
	return g.walkWorkflow(ctx, owner, repo, headSHA, token, wf, materialized, visited, depth+1, dst)
}

// listJobs returns the set of currently-materialized job NAMES for one run.
// We key on Job.ID (the YAML key) when matching against the parsed workflow
// — see the Step 5 note in the plan. GitHub's jobs listing returns the
// job's `name` field which in the absence of an explicit `name:` defaults
// to the job's YAML key, so name-vs-id matching works in the common case.
// (Workflows that set a custom `name:` will under-count materialization,
// which over-warms rather than under-warms — bounded by floor.max.)
func (g *WorkflowNeedsGraph) listJobs(ctx context.Context, owner, repo string, runID int64, token string) (map[string]struct{}, error) {
	page, err := cachedGet[ghapi.JobsPage](ctx, g, ghapi.JobsURL(g.baseURL, owner, repo, runID, 1), token, true)
	if err != nil {
		return nil, err
	}
	jobs := page.Jobs[:min(len(page.Jobs), listingCap)]
	out := make(map[string]struct{}, len(jobs))
	for _, j := range jobs {
		out[j.Name] = struct{}{}
	}
	return out, nil
}

// cachedGet reads and decodes a listing. With reuse, a response already read in
// this reconcile, usually by the demand poller, is returned without a request.
// Otherwise the GET is conditional when we hold an ETag for this token and
// URL, and a 304 returns the cached value without using primary rate limit.
func cachedGet[T any](ctx context.Context, g *WorkflowNeedsGraph, u, token string, reuse bool) (T, error) {
	var out T
	// The demand poller's response is at least as new as our own.
	entry, fresh := ghapi.PassValue(ctx, token, u)
	reuse = reuse && fresh
	if entry.ETag == "" && !reuse {
		entry, _ = g.listCache.Get(token, u)
	}
	cached, ok := entry.Value.(T)
	if ok && reuse {
		return cached, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return out, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	// Trim whitespace on the token at the use site (kubectl --from-file /
	// echo-style Secret payloads carry a trailing newline). Mirrors the
	// v0.1.x poller's defense and the fetcher's behavior.
	if tok := strings.TrimSpace(token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	if ok {
		req.Header.Set("If-None-Match", entry.ETag)
	}
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return out, err
	}
	defer func() { _ = resp.Body.Close() }()
	ghapi.RecordRateLimit(ghapi.SourceWorkflow, resp.Header)

	switch resp.StatusCode {
	case http.StatusOK:
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return out, err
		}
		if err := json.Unmarshal(body, &out); err != nil {
			return out, fmt.Errorf("decode %s: %w", u, err)
		}
		entry = ghapi.CacheEntry{ETag: resp.Header.Get("ETag"), Value: out}
		g.listCache.Put(token, u, entry)
	case http.StatusNotModified:
		if !ok {
			return out, fmt.Errorf("304 with no cached payload for %s", u)
		}
		out = cached
	default:
		return out, &ghapi.StatusError{Code: resp.StatusCode, Message: fmt.Sprintf("GET %s: %s", u, resp.Status)}
	}
	ghapi.SetPassValue(ctx, token, u, entry)
	return out, nil
}

func (g *WorkflowNeedsGraph) emitDynamicSkipped(reason string) {
	if g.hooks.OnDynamicSkipped != nil {
		g.hooks.OnDynamicSkipped(reason)
	}
}

func (g *WorkflowNeedsGraph) emitYAMLFetch(result string) {
	if g.hooks.OnYAMLFetch != nil {
		g.hooks.OnYAMLFetch(result)
	}
}

// allMaterialized returns true when every name in needs is present in
// materialized. An empty needs list trivially returns true.
func allMaterialized(needs []string, materialized map[string]struct{}) bool {
	for _, n := range needs {
		if _, ok := materialized[n]; !ok {
			return false
		}
	}
	return true
}

// resolveLabels returns the label set to key a contribution under. A
// non-empty RunsOn.Group is prepended as "group:<name>" so a policy can
// filter on the group while still keying contributions by the literal
// labels too. See the walkWorkflow doc-comment for the rationale.
func resolveLabels(r workflow.RunsOnSpec) []string {
	if r.Group == "" {
		return r.Labels
	}
	out := make([]string, 0, len(r.Labels)+1)
	out = append(out, "group:"+r.Group)
	out = append(out, r.Labels...)
	return out
}
