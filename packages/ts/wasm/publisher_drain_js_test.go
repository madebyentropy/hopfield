//go:build js && wasm && !tnlconnector

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestPublisherFetchPublicationStopDrainsAdmittedHandler(t *testing.T) {
	for _, phase := range []string{"handler", "response"} {
		t.Run(phase, func(t *testing.T) {
			state := publisherFunction(t, `(() => {
				let enter, finish, request, canceled = false;
				const entered = new Promise(resolve => enter = resolve);
				return {
					entered, get aborted() { return request.signal.aborted },
					get canceled() { return canceled },
					finish() { const complete = finish; finish = () => {}; complete() },
					fetch: async incoming => {
						request = incoming;
						if (`+strconv.Quote(phase)+` === "handler") {
							enter();
							await new Promise(resolve => finish = resolve);
							return new Response("complete");
						}
						let first = true;
						return new Response(new ReadableStream({
							pull(controller) {
								if (first) {
									first = false;
									controller.enqueue(new TextEncoder().encode("first:"));
									return;
								}
								enter();
								return new Promise(resolve => finish = () => {
									controller.enqueue(new TextEncoder().encode("last"));
									controller.close();
									resolve();
								});
							},
							cancel() { canceled = true; }
						}, {highWaterMark: 0}));
					}
				};
			})()`)
			handler, err := newPublisherFetchHandler(state.Get("fetch"))
			if err != nil {
				t.Fatal(err)
			}
			defer handler.Close()
			publication, cancel := context.WithCancel(t.Context())
			stop := handler.bindStop(publication)
			defer stop()
			defer cancel()
			response := httptest.NewRecorder()
			done := make(chan error, 1)
			go func() {
				defer func() {
					if recover() != nil {
						done <- errors.New("response aborted during planned stop")
					}
				}()
				handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "https://preview.example.test/", nil))
				done <- nil
			}()
			if _, err := publisherAwait(t.Context(), state.Get("entered"), nil); err != nil {
				t.Fatal(err)
			}
			defer state.Call("finish")
			cancel()
			stop()
			if state.Get("aborted").Bool() || state.Get("canceled").Bool() {
				// settle the owned JavaScript operation even when the assertion
				// fails, so the original failure is not hidden by stuck cleanup.
				state.Call("finish")
				<-done
				t.Fatal("publication stop aborted an already admitted application")
			}
			state.Call("finish")
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			want := "complete"
			if phase == "response" {
				want = "first:last"
			}
			if response.Code != http.StatusOK || response.Body.String() != want {
				t.Fatal("drain truncated the admitted response", response.Code, response.Body.String())
			}
			if err := handler.Close(); err != nil {
				t.Fatal(err)
			}
			late := httptest.NewRecorder()
			handler.ServeHTTP(late, httptest.NewRequest(http.MethodGet, "https://preview.example.test/", nil))
			if late.Code != http.StatusServiceUnavailable {
				t.Fatal("joined handler accepted new application work", late.Code)
			}
		})
	}
}

func TestPublisherStopSharesOneOriginalShutdownBudget(t *testing.T) {
	for _, parent := range []bool{false, true} {
		t.Run(strconv.FormatBool(parent), func(t *testing.T) {
			ctx := t.Context()
			var expiry time.Time
			if parent {
				expiry = time.Now().Add(time.Second)
				var stop context.CancelFunc
				ctx, stop = context.WithDeadline(ctx, expiry)
				defer stop()
			}
			ctx, cancel := context.WithCancel(ctx)
			owner := newPublisherOwner(ctx, cancel)
			defer owner.joinStop()
			before := time.Now()
			owner.stop()
			first := owner.deadline()
			if parent {
				if !first.Equal(expiry) {
					t.Fatal("publisher drain outlived its original credential expiry", first, expiry)
				}
			} else if first.Before(before.Add(10*time.Second)) || first.After(time.Now().Add(10*time.Second)) {
				t.Fatal("publisher stop did not fix its original ten-second budget", first)
			}
			owner.stop()
			if !owner.deadline().Equal(first) {
				t.Fatal("allocation cleanup or repeated stop restarted the drain budget")
			}
		})
	}
}

func TestPublisherFetchDrainKeepsHardStopAndJoinsResponseCleanup(t *testing.T) {
	for _, fence := range []string{"credential", "visitor"} {
		t.Run(fence, func(t *testing.T) {
			state := publisherFunction(t, `(() => {
				let entered, canceled, finish, signal;
				return {
					entered: new Promise(resolve => entered = resolve),
					canceled: new Promise(resolve => canceled = resolve),
					get aborted() { return signal.aborted },
					finish() { const complete = finish; finish = () => {}; complete() },
					fetch: request => {
						signal = request.signal;
						return new Response(new ReadableStream({
							pull() { entered(); return new Promise(() => {}) },
							cancel() { canceled(); return new Promise(resolve => finish = resolve) }
						}, {highWaterMark: 0}));
					}
				};
			})()`)
			handler, err := newPublisherFetchHandler(state.Get("fetch"))
			if err != nil {
				t.Fatal(err)
			}
			defer handler.Close()
			publication, cancelPublication := context.WithCancelCause(t.Context())
			defer cancelPublication(context.Canceled)
			stop := handler.bindStop(publication)
			defer stop()
			request, cancelRequest := context.WithCancel(t.Context())
			defer cancelRequest()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { _ = recover() }()
				handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://preview.example.test/", nil).WithContext(request))
			}()
			if _, err := publisherAwait(t.Context(), state.Get("entered"), nil); err != nil {
				t.Fatal(err)
			}
			if fence == "credential" {
				cancelPublication(context.DeadlineExceeded)
			} else {
				cancelPublication(context.Canceled)
				stop()
				cancelRequest()
			}
			if _, err := publisherAwait(t.Context(), state.Get("canceled"), nil); err != nil {
				t.Fatal(err)
			}
			defer state.Call("finish")
			if !state.Get("aborted").Bool() {
				t.Fatal("draining handler ignored its hard authority stop")
			}
			select {
			case <-done:
				t.Fatal("hard stop returned before entered response cleanup joined")
			default:
			}
			state.Call("finish")
			<-done
		})
	}
}
