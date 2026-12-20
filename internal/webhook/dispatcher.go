package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/go-logr/logr"
)

type eventFeed interface {
	RecordPush(repo, headSHA string)
	RecordJob(repo string, labels []string, runID, attempt int64)
}

// pushPayload holds the fields consumed from a GitHub "push" webhook
// delivery.
type pushPayload struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// workflowJobPayload holds the fields consumed from a GitHub
// "workflow_job" webhook delivery.
type workflowJobPayload struct {
	Action      string `json:"action"`
	WorkflowJob struct {
		Labels     []string `json:"labels"`
		RunAttempt int64    `json:"run_attempt"`
		RunID      int64    `json:"run_id"`
	} `json:"workflow_job"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// Dispatcher translates verified GitHub webhook deliveries into calls on
// the activity event feed.
type Dispatcher struct {
	feed   eventFeed
	notify func(string)
	log    logr.Logger
}

// NewDispatcher constructs a Dispatcher.
func NewDispatcher(feed eventFeed, notify func(string), log logr.Logger) *Dispatcher {
	return &Dispatcher{feed: feed, notify: notify, log: log}
}

// Handle processes a single webhook delivery identified by its GitHub
// event type and resolved App name. body is the raw (already HMAC-verified)
// request body.
func (d *Dispatcher) Handle(ctx context.Context, eventType string, appName string, body []byte) error {
	var repo string
	switch eventType {
	case "push":
		var p pushPayload
		if err := json.Unmarshal(body, &p); err != nil {
			return fmt.Errorf("webhook: decode push payload: %w", err)
		}
		repo = appName + "/" + strings.ToLower(p.Repository.FullName)
		d.feed.RecordPush(repo, p.After)
	case "workflow_job":
		var p workflowJobPayload
		if err := json.Unmarshal(body, &p); err != nil {
			return fmt.Errorf("webhook: decode workflow_job payload: %w", err)
		}
		if p.Action != "queued" {
			return nil
		}
		repo = appName + "/" + strings.ToLower(p.Repository.FullName)
		d.feed.RecordJob(repo, p.WorkflowJob.Labels, p.WorkflowJob.RunID, p.WorkflowJob.RunAttempt)
	case "ping":
		return nil
	default:
		return nil
	}
	if d.notify != nil {
		d.notify(repo)
	}
	return nil
}
