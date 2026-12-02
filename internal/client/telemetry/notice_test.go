package telemetry

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	api "github.com/madebyentropy/tnl/pkg/api/integrations/telemetry/v1"
)

func TestReportingNoticeCoversActivityAndUsage(t *testing.T) {
	var notices atomic.Int64
	config := Config{
		Notice: func(Notice) error { notices.Add(1); return nil },
		Client: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
		})},
	}
	first := collectorForTest(t, config)
	config.Root = first.state.Root()
	for _, collector := range []*Collector{first, collectorForTest(t, config)} {
		scope := collector.BeginScope("publisher")
		scope.Active()
		collector.Report(Command(api.CommandOutcome{Command: "publish", Outcome: api.Succeeded}))
		flushForTest(t, collector)
		scope.Close()
		collector.Close(context.Background())
	}
	if notices.Load() != 1 {
		t.Fatal("activity and usage printed separate disclosures", notices.Load())
	}
}

func TestReportingNoticeHasSpacingAndCopyableControls(t *testing.T) {
	var output bytes.Buffer
	if err := reportingNotice.Write(&output); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	if !strings.HasPrefix(text, "\n  tnl ") || !strings.HasSuffix(text, "\n\n") ||
		!strings.Contains(text, "\n  Details: https://tnl.dev/docs/cli#telemetry\n") ||
		!strings.Contains(text, "\n  Disable: tnl telemetry off\n") {
		t.Fatalf("notice formatting: %q", text)
	}
	for _, line := range strings.Split(strings.Trim(text, "\n"), "\n") {
		if len(line) > 80 {
			t.Fatalf("notice prose did not wrap: %q", line)
		}
	}
}
