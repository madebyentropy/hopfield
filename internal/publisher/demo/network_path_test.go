package demo

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/madebyentropy/tnl/internal/observability"
)

func TestDemoResponseShowsOnlyItsOwnAcceptedPath(t *testing.T) {
	demo := &Server{state: State{PublicURL: "https://demo.example.test"}}
	for index, region := range []string{"aws:us-west-1", "aws:us-east-1", ""} {
		request := httptest.NewRequest(http.MethodGet, "http://local.test/state", nil)
		request.Header.Set("Tnl-Network-Path", "forged")
		var want *observability.NetworkPath
		if region != "" {
			want = &observability.NetworkPath{Version: 1, RelayRegion: region, IngressRegion: "aws:us-east-1", ConnectionSlot: uint8(index)}
			request = request.WithContext(observability.WithNetworkPath(request.Context(), *want))
		}
		recorder := httptest.NewRecorder()
		demo.ServeHTTP(recorder, request)
		response := recorder.Result()
		response.Request = request
		if err := ObserveResponse(response); err != nil {
			t.Fatal(err)
		}
		var state State
		if err := json.NewDecoder(response.Body).Decode(&state); err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if want == nil && state.NetworkPath != nil || want != nil && (state.NetworkPath == nil || *state.NetworkPath != *want) {
			t.Fatal("demo reused another request's path", state.NetworkPath, want)
		}
		if demo.state.NetworkPath != nil {
			t.Fatal("demo retained a global service path")
		}
	}
}

type failedStateBody struct{ err error }

func (b failedStateBody) Read([]byte) (int, error) { return 0, b.err }
func (failedStateBody) Close() error               { return nil }

func TestDemoPathResponseFailurePreservesCauseAndSafeMessage(t *testing.T) {
	cause := errors.New("private upstream detail")
	request := httptest.NewRequest(http.MethodGet, "http://local.test/state", nil)
	request = request.WithContext(observability.WithNetworkPath(request.Context(), observability.NetworkPath{}))
	response := &http.Response{StatusCode: 200, Request: request, Header: make(http.Header), Body: failedStateBody{cause}}
	err := ObserveResponse(response)
	var classified *StateResponseError
	if !errors.As(err, &classified) || classified.Code() != "demo_state_invalid" || !errors.Is(err, cause) ||
		err.Error() != "could not read the demo state response" {
		t.Fatal("unsafe or unclassified demo response failure", err)
	}
	response.Body = io.NopCloser(bytes.NewBufferString(`not json`))
	if err := ObserveResponse(response); !errors.As(err, &classified) {
		t.Fatal("malformed state was accepted", err)
	}
}
