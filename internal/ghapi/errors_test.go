package ghapi

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func TestReadFailed(t *testing.T) {
	for code, want := range map[int]bool{401: true, 403: true, 429: true, 500: true, 503: true, 404: false, 410: false, 422: false} {
		if got := ReadFailed(fmt.Errorf("wrapped: %w", &StatusError{Code: code})); got != want {
			t.Errorf("ReadFailed(%d) = %v, want %v", code, got, want)
		}
	}
	if !ReadFailed(errors.New("connection reset")) {
		t.Error("a network error is a failed read")
	}
	if ReadFailed(nil) {
		t.Error("nil is not a failed read")
	}
}

func TestRunErrors(t *testing.T) {
	var e RunErrors
	e.Add(1, nil)
	e.Add(2, &StatusError{Code: 404, Message: "missing"})
	if err := e.Err(); err != nil {
		t.Fatalf("Err = %v, want nil when no read failed", err)
	}
	e.Add(3, &StatusError{Code: 403, Message: "forbidden"})
	e.Add(4, errors.New("reset"))
	err := e.Err()
	if err == nil || !strings.Contains(err.Error(), "2, first run 3: forbidden") || !ReadFailed(err) {
		t.Fatalf("Err = %v, want the count and first failure", err)
	}
}
