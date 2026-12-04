package httpstream

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/madebyentropy/tnl/internal/observability"
)

func TestNetworkPathBridgeAuthenticatesAndStripsLocalEnvelope(t *testing.T) {
	bridge, other := NewNetworkPathBridge(), NewNetworkPathBridge()
	path := observability.NetworkPath{IngressRegion: "aws:us-east-1", RelayRegion: "aws:us-west-1", VisitorConnectionID: "visitor-one"}
	request := httptest.NewRequest(http.MethodGet, "http://local.test/", nil)
	request = request.WithContext(observability.WithNetworkPath(request.Context(), path))
	request.Header.Set(networkPathHeader, "visitor supplied")
	if err := bridge.PrepareRequest(request); err != nil {
		t.Fatal(err)
	}
	signed := request.Header.Get(networkPathHeader)
	for _, test := range []struct {
		name    string
		bridge  *NetworkPathBridge
		headers []string
		want    bool
	}{
		{"valid", bridge, []string{signed}, true},
		{"other publication", other, []string{signed}, false},
		{"forged", bridge, []string{signed + "x"}, false},
		{"duplicate", bridge, []string{signed, signed}, false},
		{"ordinary local request", bridge, nil, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			local := httptest.NewRequest(http.MethodGet, "http://local.test/", nil)
			for _, value := range test.headers {
				local.Header.Add(networkPathHeader, value)
			}
			test.bridge.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got, ok := observability.NetworkPathFromContext(r.Context())
				if ok != test.want || ok && got != path || r.Header.Get(networkPathHeader) != "" {
					t.Fatal("local metadata crossed its trust boundary", got, ok)
				}
			})).ServeHTTP(httptest.NewRecorder(), local)
		})
	}
	ordinary := httptest.NewRequest(http.MethodGet, "http://local.test/", nil)
	ordinary.Header.Set(networkPathHeader, signed)
	if err := bridge.PrepareRequest(ordinary); err != nil || ordinary.Header.Get(networkPathHeader) != "" {
		t.Fatal("request-supplied envelope survived publisher preparation", err)
	}
}
