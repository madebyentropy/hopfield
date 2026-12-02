package httpcache

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strconv"
)

// Handler captures an inline application's writes without delaying delivery.
// explicit flushes, hijacks, errors, and panics abandon capture, not the response.
// its caller still owns authorization and the handler's complete lifetime.
func (c *Cache) Handler(next http.Handler) http.Handler {
	if c == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = c.Select(r, "inline", "inline")
		selected := r.Context().Value(selectionKey{}).(selection)
		started := c.now()
		key := r.Host + "\x00" + r.URL.String()
		eligible := cacheableRequest(r)
		hit, writes := c.lookup(r, selected.target, key, started, eligible)
		if hit != nil {
			defer hit.Body.Close()
			for name, values := range hit.Header {
				for _, value := range values {
					w.Header().Add(name, value)
				}
			}
			w.WriteHeader(hit.StatusCode)
			_, _ = io.Copy(w, hit.Body)
			return
		}
		if d, _ := directives(r.Header); has(d, "only-if-cached") {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Add("Cache-Status", "tnl; fwd=uri-miss")
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		writer := &captureWriter{ResponseWriter: w}
		writer.start = func(status int) {
			if unsafeMethod(r.Method) && status >= 200 && status < 400 {
				c.budget.mu.Lock()
				c.invalidateAllLocked()
				c.budget.mu.Unlock()
			}
			state := "tnl; fwd=bypass"
			if eligible {
				state = "tnl; fwd=uri-miss"
				length := int64(-1)
				if text := w.Header().Get("Content-Length"); text != "" {
					n, err := strconv.ParseInt(text, 10, 64)
					if err == nil && n >= 0 {
						length = n
					}
				}
				response := &http.Response{StatusCode: status, Header: w.Header(), Body: http.NoBody, ContentLength: length}
				c.invalidateResponse(selected.target, key, response, started)
				writer.fill = c.begin(r, response,
					selected.target, key, writes, started)
			}
			w.Header().Add("Cache-Status", state)
		}
		complete := false
		defer func() {
			if writer.fill != nil {
				writer.fill.finish(complete && !writer.aborted && r.Context().Err() == nil)
			}
		}()
		next.ServeHTTP(writer, r)
		if !writer.wrote {
			writer.WriteHeader(http.StatusOK)
		}
		complete = true
	})
}

type captureWriter struct {
	http.ResponseWriter
	start          func(int)
	fill           *fill
	wrote, aborted bool
}

func (w *captureWriter) WriteHeader(status int) {
	if status == http.StatusSwitchingProtocols {
		w.aborted, w.wrote = true, true
	}
	if status >= 100 && status < 200 {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	if w.wrote {
		return
	}
	w.wrote = true
	w.start(status)
	w.ResponseWriter.WriteHeader(status)
}

func (w *captureWriter) Write(data []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(data)
	if w.fill != nil {
		w.fill.append(data[:n])
	}
	if err != nil || n != len(data) {
		w.aborted = true
	}
	return n, err
}

func (w *captureWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *captureWriter) FlushError() error {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	w.aborted = true
	if w.fill != nil {
		w.fill.finish(false)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *captureWriter) Flush() { _ = w.FlushError() }

func (w *captureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.aborted = true
	if w.fill != nil {
		w.fill.finish(false)
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}
