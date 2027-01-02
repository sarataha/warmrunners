package ghapi

import (
	"fmt"
	"net/url"
	"strings"
)

// PageSize is the largest page GitHub returns for the Actions listings.
const PageSize = 100

// RunsPage is one page of a repository's workflow runs. It and JobsPage hold
// the fields of every client, so that one response can serve them all.
type RunsPage struct {
	TotalCount   int           `json:"total_count"`
	WorkflowRuns []WorkflowRun `json:"workflow_runs"`
}

// WorkflowRun identifies a run and the workflow file that it runs.
type WorkflowRun struct {
	ID      int64  `json:"id"`
	Path    string `json:"path"`
	HeadSHA string `json:"head_sha"`
}

// JobsPage is one page of a workflow run's jobs.
type JobsPage struct {
	TotalCount int   `json:"total_count"`
	Jobs       []Job `json:"jobs"`
}

// Job is a job that GitHub has created for a run.
type Job struct {
	Name   string   `json:"name"`
	Status string   `json:"status"`
	Labels []string `json:"labels"`
}

// RunsURL lists the runs with one status. Clients must share this URL for a
// pass to share the response.
func RunsURL(baseURL, owner, repo, status string, page int) string {
	return fmt.Sprintf("%s/repos/%s/%s/actions/runs?status=%s&per_page=%d&page=%d",
		strings.TrimRight(baseURL, "/"), url.PathEscape(owner), url.PathEscape(repo),
		url.QueryEscape(status), PageSize, page)
}

// JobsURL lists the jobs in the latest attempt of a run (GitHub's default
// filter). Clients must share this URL for a pass to share the response.
func JobsURL(baseURL, owner, repo string, runID int64, page int) string {
	return fmt.Sprintf("%s/repos/%s/%s/actions/runs/%d/jobs?per_page=%d&page=%d",
		strings.TrimRight(baseURL, "/"), url.PathEscape(owner), url.PathEscape(repo),
		runID, PageSize, page)
}
