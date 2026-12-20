package activity

import (
	"sync"
	"time"

	"github.com/go-logr/logr"

	"github.com/sarataha/warmrunners/internal/predictor"
)

// EventFeed accepts near-real-time webhook events and merges them into a
// per-repo activity snapshot. The reconciler reads snapshots via Snapshot;
// events arriving after Snapshot was called are visible on the next call.
type EventFeed interface {
	RecordPush(repo, headSHA string)
	RecordJob(repo string, labels []string, runID, attempt int64)
	// Snapshot returns the merged fanout per label-set for repo, plus the
	// timestamp of the first job to expire, or the latest push
	// when no jobs remain. A missing repository returns zero time.
	Snapshot(repo string, window time.Duration) (perLabelSet map[string]int, windowStart time.Time)
}

type queuedJob struct {
	at           time.Time
	run, attempt int64
	key          string
}

type repoState struct {
	jobs      []queuedJob
	lastEvent time.Time
}

// inMemoryFeed is the in-process EventFeed implementation. It holds no
// GitHub API dependency: per-label-set fanout is derived solely from
// RecordJob calls, which carry deterministic ground truth from the webhook
// payload.
type inMemoryFeed struct {
	log logr.Logger
	mu  sync.RWMutex
	// repos is keyed by GitHub App and repository ("app/owner/name").
	repos map[string]*repoState
	// now is a test seam; nil means use time.Now.
	now func() time.Time
}

// NewInMemoryEventFeed constructs an EventFeed that keeps all state
// in-process, with no persistence across restarts.
func NewInMemoryEventFeed(log logr.Logger) EventFeed {
	return &inMemoryFeed{
		log:   log,
		repos: make(map[string]*repoState),
	}
}

// setNow overrides the feed's clock. Intended for tests only.
func (f *inMemoryFeed) setNow(fn func() time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = fn
}

func (f *inMemoryFeed) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

// Keep at most the longest window permitted by the policy CRD. Shorter
// windows are evaluated independently so policies can share the same feed.
func (f *inMemoryFeed) record(repo string, job *queuedJob) {
	if repo == "" {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.clock()
	rs := f.repos[repo]
	if rs == nil {
		rs = &repoState{}
		f.repos[repo] = rs
	}
	rs.lastEvent = now
	for len(rs.jobs) > 0 && now.Sub(rs.jobs[0].at) >= time.Hour {
		rs.jobs = rs.jobs[1:]
	}
	if job != nil {
		job.at = now
		rs.jobs = append(rs.jobs, *job)
	}
}

// A push triggers an immediate workflow-run sample when job labels are unknown.
func (f *inMemoryFeed) RecordPush(repo, _ string) {
	f.record(repo, nil)
}

func (f *inMemoryFeed) RecordJob(repo string, labels []string, runID, attempt int64) {
	if len(labels) > 0 {
		f.record(repo, &queuedJob{key: predictor.LabelSetKey(labels), run: runID, attempt: attempt})
	}
}

// Snapshot takes the highest fanout per label set across recent runs.
// A new push cannot refresh the timestamps of jobs from a previous run.
func (f *inMemoryFeed) Snapshot(repo string, window time.Duration) (map[string]int, time.Time) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	rs := f.repos[repo]
	if rs == nil {
		return nil, time.Time{}
	}
	now := f.clock()
	type group struct {
		run, attempt int64
		key          string
	}
	counts := make(map[group]int)
	peak := make(map[string]int)
	start := rs.lastEvent
	for _, job := range rs.jobs {
		if now.Sub(job.at) >= window {
			continue
		}
		if job.at.Before(start) {
			start = job.at
		}
		g := group{job.run, job.attempt, job.key}
		counts[g]++
		peak[job.key] = max(peak[job.key], counts[g])
	}
	return peak, start
}
