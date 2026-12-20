package webhook

import (
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/sarataha/warmrunners/internal/activity"
)

// fakeFeed records calls made by the dispatcher for assertions in tests.
type fakeFeed struct {
	pushes []pushCall
	jobs   []jobCall
}

type pushCall struct {
	repo    string
	headSHA string
}

type jobCall struct {
	repo   string
	labels []string
}

func (f *fakeFeed) RecordPush(repo, headSHA string) {
	f.pushes = append(f.pushes, pushCall{repo: repo, headSHA: headSHA})
}

func (f *fakeFeed) RecordJob(repo string, labels []string, _ int64, _ int64) {
	f.jobs = append(f.jobs, jobCall{repo: repo, labels: labels})
}

func TestDispatcher_PushExtendsActivity(t *testing.T) {
	feed := &fakeFeed{}
	d := NewDispatcher(feed, nil, logr.Discard())

	body := []byte(`{
		"ref": "refs/heads/main",
		"after": "deadbeefcafef00d",
		"repository": {"full_name": "acme/widgets"}
	}`)

	if err := d.Handle(context.Background(), "push", "app", body); err != nil {
		t.Fatalf("Handle() returned error: %v", err)
	}

	if len(feed.pushes) != 1 {
		t.Fatalf("expected 1 RecordPush call, got %d", len(feed.pushes))
	}
	got := feed.pushes[0]
	if got.repo != "app/acme/widgets" || got.headSHA != "deadbeefcafef00d" {
		t.Errorf("RecordPush call = %+v, want repo=app/acme/widgets headSHA=deadbeefcafef00d", got)
	}
}

func TestDispatcher_WorkflowJobQueued(t *testing.T) {
	feed := &fakeFeed{}
	d := NewDispatcher(feed, nil, logr.Discard())

	body := []byte(`{
		"action": "queued",
		"workflow_job": {"labels": ["self-hosted", "linux"], "run_id": 123},
		"repository": {"full_name": "acme/widgets"}
	}`)

	if err := d.Handle(context.Background(), "workflow_job", "app", body); err != nil {
		t.Fatalf("Handle() returned error: %v", err)
	}

	if len(feed.jobs) != 1 {
		t.Fatalf("expected 1 RecordJob call, got %d", len(feed.jobs))
	}
	got := feed.jobs[0]
	if got.repo != "app/acme/widgets" {
		t.Errorf("RecordJob repo = %q, want app/acme/widgets", got.repo)
	}
	if len(got.labels) != 2 || got.labels[0] != "self-hosted" || got.labels[1] != "linux" {
		t.Errorf("RecordJob labels = %v, want [self-hosted linux]", got.labels)
	}
}

func TestDispatcher_WorkflowJobNonQueuedIgnored(t *testing.T) {
	feed := &fakeFeed{}
	d := NewDispatcher(feed, nil, logr.Discard())

	body := []byte(`{
		"action": "completed",
		"workflow_job": {"labels": ["self-hosted"], "run_id": 456},
		"repository": {"full_name": "acme/widgets"}
	}`)

	if err := d.Handle(context.Background(), "workflow_job", "app", body); err != nil {
		t.Fatalf("Handle() returned error: %v", err)
	}

	if len(feed.jobs) != 0 {
		t.Errorf("expected no RecordJob calls for non-queued action, got %d", len(feed.jobs))
	}
}

func TestDispatcher_UnknownEventNoop(t *testing.T) {
	feed := &fakeFeed{}
	d := NewDispatcher(feed, nil, logr.Discard())

	body := []byte(`{"zen": "Responsive is better than fast."}`)

	if err := d.Handle(context.Background(), "ping", "app", body); err != nil {
		t.Fatalf("Handle() returned error for ping: %v", err)
	}
	if err := d.Handle(context.Background(), "issue_comment", "app", body); err != nil {
		t.Fatalf("Handle() returned error for unknown event: %v", err)
	}

	if len(feed.pushes) != 0 || len(feed.jobs) != 0 {
		t.Errorf("expected no feed calls for ping/unknown events, got pushes=%d jobs=%d", len(feed.pushes), len(feed.jobs))
	}
}

func TestDispatcher_MalformedBodyReturnsError(t *testing.T) {
	feed := &fakeFeed{}
	d := NewDispatcher(feed, nil, logr.Discard())

	body := []byte(`{not valid json`)

	if err := d.Handle(context.Background(), "push", "app", body); err == nil {
		t.Fatal("Handle() returned nil error for malformed JSON, want error")
	}
}

func TestDispatcherNotifiesOnlyRelevantEvents(t *testing.T) {
	var seen []string
	d := NewDispatcher(&fakeFeed{}, func(repo string) { seen = append(seen, repo) }, logr.Discard())
	for _, kind := range []string{"push", "workflow_job", "ping"} {
		if err := d.Handle(context.Background(), kind, "app", []byte(`{"repository":{"full_name":"org/repo"},"action":"queued","workflow_job":{"labels":["linux"]}}`)); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 || seen[0] != "app/org/repo" || seen[1] != "app/org/repo" {
		t.Fatalf("notifications: %v", seen)
	}
}

func TestRetriesDoNotIncreaseFanout(t *testing.T) {
	feed := activity.NewInMemoryEventFeed(logr.Discard())
	d := NewDispatcher(feed, nil, logr.Discard())
	for _, attempt := range []string{"1", "2"} {
		body := []byte(`{"action":"queued","repository":{"full_name":"org/repo"},"workflow_job":{"run_id":10,"run_attempt":` + attempt + `,"labels":["linux"]}}`)
		if err := d.Handle(t.Context(), "workflow_job", "app", body); err != nil {
			t.Fatal(err)
		}
	}
	counts, _ := feed.Snapshot("app/org/repo", time.Minute)
	if counts["linux"] != 1 {
		t.Fatalf("rerun inflated fanout: %v", counts)
	}
}
