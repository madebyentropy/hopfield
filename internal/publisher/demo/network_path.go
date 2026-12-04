package demo

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"github.com/madebyentropy/tnl/internal/observability"
)

type StateResponseError struct{ Cause error }

func (*StateResponseError) Error() string   { return "could not read the demo state response" }
func (*StateResponseError) Code() string    { return "demo_state_invalid" }
func (e *StateResponseError) Unwrap() error { return e.Cause }

// ObserveResponse adds this response's accepted path at the publisher boundary.
// the loopback demo never trusts request headers and shared State never retains a
// visitor's path. using the existing response hook preserves feedback injection.
func ObserveResponse(response *http.Response) error {
	if response.StatusCode != http.StatusOK ||
		(response.Request.URL.Path != "/state" && response.Request.URL.Path != "/ping") {
		return nil
	}
	path, ok := observability.NetworkPathFromContext(response.Request.Context())
	if !ok {
		return nil
	}
	wire, err := io.ReadAll(io.LimitReader(response.Body, 16<<10))
	closeErr := response.Body.Close()
	var state State
	if err == nil {
		err = json.Unmarshal(wire, &state)
	}
	if err = errors.Join(err, closeErr); err != nil {
		return &StateResponseError{Cause: err}
	}
	state.NetworkPath = &path
	wire, err = json.Marshal(state)
	if err != nil {
		return &StateResponseError{Cause: err}
	}
	response.Body = io.NopCloser(bytes.NewReader(wire))
	response.ContentLength = int64(len(wire))
	response.Header.Set("Content-Length", strconv.Itoa(len(wire)))
	return nil
}
