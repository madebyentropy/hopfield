package httpstream

import (
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/madebyentropy/tnl/internal/observability"
)

// replace visitor-supplied diagnostics before HTTP admission
// and application dispatch. Connection tokens cannot remove the replacement when
// a reverse proxy later strips hop-by-hop fields.
func NetworkPathHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stripPathHeaders(r.Header)
		stripPathHeaders(r.Trailer)
		if r.Body != nil && r.Body != http.NoBody {
			r.Body = &pathTrailerBody{ReadCloser: r.Body, request: r}
		}
		if path, ok := observability.NetworkPathFromContext(r.Context()); ok {
			// freeze one observation for the handler and its inspection record.
			r = r.WithContext(observability.WithNetworkPath(r.Context(), path))
			for name, value := range pathHeaders(path) {
				if safePathHeader(value) {
					r.Header.Set(name, value)
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}

func safePathHeader(value string) bool {
	if value == "" || len(value) > 256 {
		return false
	}
	for _, c := range value {
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

func pathHeaders(p observability.NetworkPath) map[string]string {
	return map[string]string{
		"Tnl-Ingress-Region": p.IngressRegion, "Tnl-Ingress-Id": p.IngressID, "Tnl-Ingress-Run-Id": p.IngressRunID,
		"Tnl-Relay-Region": p.RelayRegion, "Tnl-Relay-Service-Id": p.RelayServiceID,
		"Tnl-Relay-Id": p.RelayID, "Tnl-Relay-Run-Id": p.RelayRunID,
		"Tnl-Service-Id": p.ServiceID, "Tnl-Service-Run-Id": p.ServiceRunID,
		"Tnl-Publisher-Connection-Id":                  p.PublisherConnectionID,
		"Tnl-Publisher-Connection-Slot":                strconv.FormatUint(uint64(p.ConnectionSlot), 10),
		"Tnl-Publisher-Connection-Assignment-Revision": strconv.FormatUint(p.ConnectionAssignmentRevision, 10),
		"Tnl-Visitor-Connection-Id":                    p.VisitorConnectionID, "Tnl-Traceparent": p.TraceParent,
		"Tnl-Publisher-Transport": p.PublisherTransport, "Tnl-Ingress-Relay-Transport": p.IngressRelayTransport,
		"Tnl-Ingress-Relay-Rtt-Ms": rttMillis(p.IngressRelayRTTMillis),
		"Tnl-Publisher-Rtt-Ms":     rttMillis(p.PublisherRTTMillis),
	}
}

func rttMillis(value float64) string {
	if value <= 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return ""
	}
	return strconv.FormatFloat(value, 'f', 3, 64)
}

var reservedPathHeaders = func() map[string]bool {
	names := map[string]bool{"tnl-network-path": true, "tnl-local-network-path": true}
	for name := range pathHeaders(observability.NetworkPath{}) {
		names[strings.ToLower(name)] = true
	}
	return names
}()

func stripPathHeaders(headers http.Header) {
	for name, values := range headers {
		if reservedPathHeaders[strings.ToLower(name)] {
			delete(headers, name)
		} else if strings.EqualFold(name, "Connection") {
			var kept []string
			for _, value := range values {
				for _, token := range strings.Split(value, ",") {
					token = strings.TrimSpace(token)
					if token != "" && !reservedPathHeaders[strings.ToLower(token)] {
						kept = append(kept, token)
					}
				}
			}
			if len(kept) == 0 {
				delete(headers, name)
			} else {
				headers[name] = []string{strings.Join(kept, ", ")}
			}
		}
	}
}

type pathTrailerBody struct {
	io.ReadCloser
	request *http.Request
}

func (b *pathTrailerBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		stripPathHeaders(b.request.Trailer)
	}
	return n, err
}

func (b *pathTrailerBody) Close() error {
	err := b.ReadCloser.Close()
	stripPathHeaders(b.request.Trailer)
	return err
}
