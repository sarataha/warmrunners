package main

import (
	"net/http"
	"testing"

	"github.com/go-logr/logr"
	warmwebhook "github.com/sarataha/warmrunners/internal/webhook"
)

func TestMetricsAuthenticationScope(t *testing.T) {
	calls := 0
	filter := protectMetrics(func(_ logr.Logger, h http.Handler) (http.Handler, error) {
		calls++
		return h, nil
	})
	receiver := &warmwebhook.Receiver{}
	got, err := filter(logr.Discard(), receiver)
	if err != nil || got != receiver || calls != 0 {
		t.Fatal("GitHub deliveries require Kubernetes credentials")
	}
	_, err = filter(logr.Discard(), http.NewServeMux())
	if err != nil || calls != 1 {
		t.Fatal("missing Kubernetes authentication on metrics")
	}
}
