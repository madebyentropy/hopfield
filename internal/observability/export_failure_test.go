package observability

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetricExportFailureClassificationAndSafeOutput(t *testing.T) {
	for _, test := range []struct {
		name, class string
		status      int
		cause       error
		retryable   bool
	}{
		{"unknown", "export", 0, errors.New("secret provider message"), false},
		{"canceled", "canceled", 0, context.Canceled, false},
		{"deadline", "timeout", 0, context.DeadlineExceeded, true},
		{"forbidden", "authorization", 403, errors.New("secret token"), false},
		{"limited", "throttled", 429, errors.New("secret body"), true},
		{"unavailable", "receiver_unavailable", 503, errors.New("secret body"), true},
		{"rejected", "request_rejected", 400, errors.New("secret endpoint"), false},
		{"otlp", "response", 200, errors.New("secret partial success"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := metricExportFailure(test.cause, test.status)
			if err.Code != "observability.metrics_export_failed" || err.Classification != test.class ||
				err.Retryable != test.retryable || err.HTTPStatus != test.status || !errors.Is(err, test.cause) {
				t.Fatalf("export classification lost: %v", err)
			}
			for _, text := range []string{err.Error(), fmt.Sprintf("%#v", err)} {
				if strings.Contains(text, "secret") {
					t.Fatal("export error exposed upstream data")
				}
			}
		})
	}
}

func TestMetricExportObservesRealHTTPFailureWithoutExposingResponse(t *testing.T) {
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "secret provider response")
	}))
	defer receiver.Close()
	m, err := newOwner("control", Config{Metrics: SignalConfig{Endpoint: receiver.URL + "/v1/metrics", Timeout: time.Second}, Interval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Shutdown(context.Background())
	err = m.ForceFlush(t.Context())
	var export *ExportFailure
	if !errors.As(err, &export) || export.HTTPStatus != 403 || export.Classification != "authorization" || export.Retryable {
		t.Fatalf("missing real HTTP classification: %v", err)
	}
	if strings.Contains(export.Error(), "secret") || strings.Contains(export.Error(), receiver.URL) {
		t.Fatal("export failure exposed response body or endpoint")
	}
}
