package ghapi

import (
	"errors"
	"fmt"
	"net/http"
)

// StatusError is an HTTP status from GitHub that the caller can't use.
type StatusError struct {
	Code    int
	Message string
}

func (e *StatusError) Error() string { return e.Message }

// ReadFailed reports whether err leaves the answer unknown: 401, 403, 429, 5xx,
// or no usable response at all. Any other status is an answer about the thing
// that was asked for, such as 404 for a deleted workflow, and would be the same
// on every retry.
func ReadFailed(err error) bool {
	if err == nil {
		return false
	}
	var status *StatusError
	if !errors.As(err, &status) {
		return true
	}
	switch status.Code {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	}
	return status.Code >= http.StatusInternalServerError
}

// RunErrors collects the failed reads of single workflow runs, so that the
// other runs can still be counted. The zero value is ready to use.
type RunErrors struct {
	count int
	first error
}

// Add records err if it is a failed read. It ignores any other error.
func (e *RunErrors) Add(runID int64, err error) {
	if !ReadFailed(err) {
		return
	}
	if e.first == nil {
		e.first = fmt.Errorf("run %d: %w", runID, err)
	}
	e.count++
}

// Err returns nil if no read failed. It names only the first failure, because
// the message ends up in a status condition.
func (e *RunErrors) Err() error {
	if e.first == nil {
		return nil
	}
	return fmt.Errorf("count may be too low, runs that could not be read: %d, first %w", e.count, e.first)
}
