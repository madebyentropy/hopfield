package daemon

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
)

func TestIngressHTTPRedirectPreservesTargetAndMethod(t *testing.T) {
	for _, method := range []string{"GET", "HEAD", "POST"} {
		request := httptest.NewRequest(method, "http://service.example.test:80/a%2Fb?x=%2F&x=2", nil)
		request.Header.Set("X-Forwarded-Host", "untrusted.example.test")
		request.Header.Set("X-Forwarded-Proto", "https")
		response := httptest.NewRecorder()
		ingressHTTPRedirect(response, request)
		if response.Code != http.StatusPermanentRedirect || response.Header().Get("Location") != "https://service.example.test/a%2Fb?x=%2F&x=2" {
			t.Fatalf("%s redirect = %d %s", method, response.Code, response.Header().Get("Location"))
		}
		if response.Body.Len() != 0 {
			t.Fatal("redirect included application bytes")
		}
	}
}

func TestIngressHTTPRedirectRejectsInvalidAuthorities(t *testing.T) {
	for _, host := range []string{"", "private@other.test", "private.test/other", "127.0.0.1", "[::1]", "private.test:invalid"} {
		request := httptest.NewRequest("GET", "http://service.example.test/", nil)
		request.Host = host
		response := httptest.NewRecorder()
		ingressHTTPRedirect(response, request)
		if response.Code != http.StatusBadRequest || response.Header().Get("Location") != "" ||
			!strings.Contains(response.Body.String(), `"code":"invalid_request"`) ||
			strings.Contains(response.Body.String(), "private") {
			t.Fatalf("invalid authority response = %d %s", response.Code, response.Body.String())
		}
	}
}

type redirectAcceptedListener struct {
	net.Listener
	accepted chan struct{}
}

func (listener redirectAcceptedListener) Accept() (net.Conn, error) {
	conn, err := listener.Listener.Accept()
	if err == nil {
		listener.accepted <- struct{}{}
	}
	return conn, err
}

func TestIngressHTTPRedirectCapacityAndJoinedShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan struct{}, 2)
	d := &daemon{ctx: t.Context(), componentDone: make(chan error, 1)}
	if err := d.startIngressHTTP(t.Context(), "", redirectAcceptedListener{listener, accepted}, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := d.shutdown(time.Second); err != nil {
			t.Error(err)
		}
	})
	first, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	<-accepted
	second, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := io.WriteString(second, "GET / HTTP/1.1\r\nHost: service.example.test\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	if err := second.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 1)
	if _, err := second.Read(buffer); err == nil {
		t.Fatal("redirect bypassed the connection limit")
	} else {
		var timeout net.Error
		if !errors.As(err, &timeout) || !timeout.Timeout() {
			t.Fatal(err)
		}
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(second), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusPermanentRedirect {
		t.Fatal(response.StatusCode)
	}
}

func TestIngressHTTPRedirectBindFailurePreservesCauseAndClassification(t *testing.T) {
	d := &daemon{}
	err := d.startIngressHTTP(context.Background(), "invalid-private-address", nil, 1)
	typed, ok := failure.Of(err)
	if !ok || typed.Reason() != failure.ServerIngressFailed || typed.Setting() != failure.SettingIngressHTTPListen ||
		errors.Unwrap(typed) == nil {
		t.Fatalf("bind error = %v", err)
	}
	_, definition, _ := failure.Describe(err)
	if strings.Contains(definition.Message, "private") || definition.Retry != failure.RetryLater {
		t.Fatalf("bind classification = %+v", definition)
	}
}

type redirectShutdownListener struct {
	net.Listener
	accepting    chan struct{}
	release      chan struct{}
	acceptOnce   sync.Once
	releaseOnce  sync.Once
	closes       atomic.Int64
	closeFailure error
}

func (listener *redirectShutdownListener) Accept() (net.Conn, error) {
	listener.acceptOnce.Do(func() { close(listener.accepting) })
	connection, err := listener.Listener.Accept()
	if err != nil {
		// keep net/http's listener registered until Shutdown closes it too.
		<-listener.release
	}
	return connection, err
}

func (listener *redirectShutdownListener) Close() error {
	if listener.closes.Add(1) > 1 {
		listener.releaseOnce.Do(func() { close(listener.release) })
		return errors.Join(listener.Listener.Close(), listener.closeFailure)
	}
	return listener.Listener.Close()
}

func TestIngressHTTPRedirectShutdownAcceptsItsAlreadyClosedListener(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
	}{{name: "already_closed"}, {name: "independent_failure", cause: errors.New("independent listener close failure")}} {
		t.Run(test.name, func(t *testing.T) {
			socket, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			listener := &redirectShutdownListener{
				Listener: socket, accepting: make(chan struct{}), release: make(chan struct{}),
				closeFailure: test.cause,
			}
			d := &daemon{ctx: t.Context(), componentDone: make(chan error, 1)}
			t.Cleanup(func() {
				listener.releaseOnce.Do(func() { close(listener.release) })
				_ = socket.Close()
				_ = d.shutdown(time.Second)
			})
			if err := d.startIngressHTTP(t.Context(), "", listener, 1); err != nil {
				t.Fatal(err)
			}
			select {
			case <-listener.accepting:
			case <-time.After(time.Second):
				t.Fatal("redirect server did not accept")
			}
			err = d.shutdown(time.Second)
			if test.cause == nil && err != nil || test.cause != nil && !errors.Is(err, test.cause) {
				t.Fatalf("shutdown error = %v; want %v", err, test.cause)
			}
			if listener.closes.Load() < 2 {
				t.Fatal("shutdown did not exercise the already-closed listener")
			}
		})
	}
}
