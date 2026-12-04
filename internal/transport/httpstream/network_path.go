package httpstream

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/madebyentropy/tnl/internal/observability"
)

const networkPathHeader = "Tnl-Local-Network-Path"

// NetworkPathBridge carries publisher-owned observations to its owned loopback
// handler. its key lives only for this publication. a visitor-supplied envelope
// is always removed before forwarding; ordinary local requests cannot forge one.
type NetworkPathBridge struct{ key string }

func NewNetworkPathBridge() *NetworkPathBridge {
	return &NetworkPathBridge{key: rand.Text()}
}

func (b *NetworkPathBridge) signature(payload string) []byte {
	mac := hmac.New(sha256.New, []byte(b.key))
	_, _ = mac.Write([]byte(payload))
	return mac.Sum(nil)
}

func (b *NetworkPathBridge) PrepareRequest(r *http.Request) error {
	r.Header.Del(networkPathHeader)
	if path, ok := observability.NetworkPathFromContext(r.Context()); ok {
		wire, _ := json.Marshal(path)
		payload := "1." + base64.RawURLEncoding.EncodeToString(wire)
		r.Header.Set(networkPathHeader, payload+"."+base64.RawURLEncoding.EncodeToString(b.signature(payload)))
	}
	return nil
}

func (b *NetworkPathBridge) Handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		values := r.Header.Values(networkPathHeader)
		r.Header.Del(networkPathHeader)
		if len(values) == 1 && len(values[0]) <= 8192 {
			parts := strings.Split(values[0], ".")
			if len(parts) == 3 && parts[0] == "1" {
				sig, err := base64.RawURLEncoding.DecodeString(parts[2])
				if err == nil && hmac.Equal(sig, b.signature(parts[0]+"."+parts[1])) {
					wire, err := base64.RawURLEncoding.DecodeString(parts[1])
					var path observability.NetworkPath
					if err == nil && json.Unmarshal(wire, &path) == nil {
						r = r.WithContext(observability.WithNetworkPath(r.Context(), path))
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
