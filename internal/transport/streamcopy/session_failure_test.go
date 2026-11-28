package streamcopy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http/httptrace"
	"testing"
	"time"

	yamux "github.com/libp2p/go-yamux/v5"
	"github.com/madebyentropy/tnl/internal/testutil"
	"github.com/madebyentropy/tnl/internal/transport/muxsession"
)

func copyYamuxPair(t *testing.T) (muxsession.Session, muxsession.Session, func() error) {
	t.Helper()
	ca, certificate := testutil.TLSCertificate(t, []string{"relay.test"}, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("fixture trust is invalid")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(func() { cancel(); _ = listener.Close() })
	type accepted struct {
		session muxsession.Session
		err     error
	}
	result := make(chan accepted, 1)
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		connection, err := listener.Accept()
		if err != nil {
			result <- accepted{err: err}
			return
		}
		closed := make(chan struct{})
		stop := context.AfterFunc(ctx, func() { _ = connection.Close(); close(closed) })
		session, err := muxsession.AcceptWebSocket(ctx, connection, &tls.Config{Certificates: []tls.Certificate{certificate}}, muxsession.WebSocketConfig{})
		if !stop() {
			<-closed
		}
		if err != nil {
			_ = connection.Close()
		}
		result <- accepted{session: session, err: err}
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		select {
		case <-joined:
		case <-time.After(5 * time.Second):
			t.Error("WSS/yamux fixture did not join")
		}
	})
	var connection net.Conn
	dialCtx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		connection = info.Conn
	}})
	client, err := (muxsession.WebSocketConnector{TLSConfig: &tls.Config{RootCAs: roots}}).Connect(dialCtx, muxsession.Endpoint{Address: listener.Addr().String(), ServerName: "relay.test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	server := <-result
	if server.err != nil {
		t.Fatal(server.err)
	}
	t.Cleanup(func() { _ = server.session.Close() })
	secure, ok := connection.(*tls.Conn)
	if !ok {
		t.Fatalf("fixture connection is %T, want TLS", connection)
	}
	socket, ok := secure.NetConn().(*net.TCPConn)
	if !ok {
		t.Fatalf("fixture socket is %T, want TCP", secure.NetConn())
	}
	return client, server.session, func() error {
		// inject the reset at the socket, before session shutdown can race it
		// with a TLS or websocket close. cleanup still joins both sessions.
		return errors.Join(socket.SetLinger(0), socket.Close())
	}
}

func TestCopyRealYamuxResetAndSessionEOFStopIdleDirection(t *testing.T) {
	for _, name := range []string{"stream_reset", "session_close", "session_reset"} {
		t.Run(name, func(t *testing.T) {
			client, server, resetSocket := copyYamuxPair(t)
			sessionLoss := name != "stream_reset"
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			outbound, err := client.OpenStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			inbound, err := server.AcceptStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// join the server's stream acknowledgment before closing the socket.
			if _, err := inbound.Write([]byte("ready")); err != nil {
				t.Fatal(err)
			}
			var ready [5]byte
			if _, err := io.ReadFull(outbound, ready[:]); err != nil || string(ready[:]) != "ready" {
				t.Fatalf("stream acknowledgment barrier: %q, %v", ready, err)
			}
			right, _ := tcpPair(t)
			observed := &observedYamuxRead{Stream: inbound, failure: make(chan error, 1)}
			result := startCopy(t, observed, right, nil, nil)
			if name == "session_reset" {
				if err := resetSocket(); err != nil {
					t.Fatal(err)
				}
			} else if sessionLoss {
				if err := client.Close(); err != nil {
					t.Fatal(err)
				}
			} else if err := outbound.Reset(17); err != nil {
				t.Fatal(err)
			}
			got := copyResult(t, result)
			if !errors.Is(got.err, yamux.ErrStreamReset) {
				t.Fatalf("real reset lost its cause: %v", got.err)
			}
			if sessionLoss {
				// yamux can retain the writer's shutdown error on the session
				// while closing streams with the reader's error. Copy must
				// retain the exact error it received from the stream.
				cause := <-observed.failure
				if !errors.Is(cause, yamux.ErrStreamReset) || !errors.Is(got.err, cause) || server.Err() == nil {
					t.Fatalf("session loss changed the stream cause: %v; stream %v; session %v", got.err, cause, server.Err())
				}
				return
			}
			var reset *yamux.StreamError
			if !errors.As(got.err, &reset) || !reset.Remote || reset.ErrorCode != 17 {
				t.Fatalf("real stream reset lost typed remote/code evidence: %v", got.err)
			}
			if client.Err() != nil || server.Err() != nil {
				t.Fatal("failed stream closed its borrowed session")
			}
			sibling, err := client.OpenStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer sibling.Close()
			peer, err := server.AcceptStream(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			if _, err := sibling.Write([]byte("ping")); err != nil {
				t.Fatal(err)
			}
			var ping [4]byte
			if _, err := io.ReadFull(peer, ping[:]); err != nil || string(ping[:]) != "ping" {
				t.Fatalf("sibling request=%q error=%v", ping, err)
			}
		})
	}
}

type observedYamuxRead struct {
	muxsession.Stream
	failure chan error
}

func (s *observedYamuxRead) Read(data []byte) (int, error) {
	n, err := s.Stream.Read(data)
	if err != nil {
		s.failure <- err
	}
	return n, err
}
