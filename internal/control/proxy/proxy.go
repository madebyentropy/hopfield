// package controlproxy admits HTTP requests from an explicitly trusted HTTPS
// terminator. the external origin is configuration, never forwarded input.
package proxy

import (
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"

	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming"
	serverhttp "github.com/madebyentropy/tnl/internal/serverhttp"
)

type Config struct {
	Origin       string
	TrustedPeers []string
	Mode         Mode
}

type Mode string

const (
	SingleXFF Mode = "single-xff"
	LastXFF   Mode = "last-xff"
)

var errProxyMode = errors.New("select single-xff or last-xff for the trusted HTTPS proxy")

func (m Mode) clientIP(headers http.Header) netip.Addr {
	values := headers.Values("X-Forwarded-For")
	if len(values) != 1 {
		return netip.Addr{}
	}
	value := values[0]
	if m == LastXFF {
		// the trusted proxy appends its observed socket IP after any
		// client-supplied addresses.
		value = strings.Trim(value[strings.LastIndexByte(value, ',')+1:], " \t")
	}
	ip, _ := netip.ParseAddr(value)
	return ip
}

func (c Config) Validate() error {
	_, err := c.Handler(http.NotFoundHandler())
	return err
}

func (c Config) Handler(next http.Handler) (http.Handler, error) {
	canonical, canonicalErr := naming.CanonicalControlURL(c.Origin)
	if canonicalErr == nil && canonical == c.Origin && naming.IsLoopbackHTTP(c.Origin) {
		origin, _ := url.Parse(c.Origin)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != origin.Host {
				serverhttp.WriteProblem(w, http.StatusBadRequest, "invalid_request", "local control host is invalid", "")
				return
			}
			request := r.Clone(r.Context())
			request.URL.Scheme, request.URL.Host = origin.Scheme, origin.Host
			stripForwardingHeaders(request.Header)
			next.ServeHTTP(w, request)
		}), nil
	}
	origin, err := url.Parse(c.Origin)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, errors.New("control proxy requires a canonical external HTTPS origin")
	}
	if c.Mode != SingleXFF && c.Mode != LastXFF {
		return nil, failure.Wrap("select control proxy mode", failure.ServerConfigInvalid, errProxyMode)
	}
	if len(c.TrustedPeers) == 0 {
		return nil, errors.New("control proxy requires trusted peer CIDRs")
	}
	peers := make([]netip.Prefix, len(c.TrustedPeers))
	for i, value := range c.TrustedPeers {
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix != prefix.Masked() || prefix.Bits() == 0 || prefix.Addr().Is4In6() {
			return nil, errors.New("control proxy peer must be a canonical, bounded CIDR")
		}
		peers[i] = prefix
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peer, err := netip.ParseAddrPort(r.RemoteAddr)
		trusted := false
		if err == nil {
			for _, prefix := range peers {
				trusted = trusted || prefix.Contains(peer.Addr().Unmap())
			}
		}
		if !trusted {
			serverhttp.WriteProblem(w, http.StatusForbidden, "forbidden", "control backend requires a trusted HTTPS proxy", "")
			return
		}
		source := c.Mode.clientIP(r.Header)
		proto := r.Header.Values("X-Forwarded-Proto")
		if !source.IsValid() || source.Zone() != "" || len(proto) != 1 || proto[0] != "https" || r.Host != origin.Host {
			serverhttp.WriteProblem(w, http.StatusBadRequest, "invalid_request", "control proxy metadata is invalid", "")
			return
		}
		request := r.Clone(r.Context())
		request.RemoteAddr = net.JoinHostPort(source.Unmap().String(), "0")
		request.URL.Scheme, request.URL.Host = origin.Scheme, origin.Host
		stripForwardingHeaders(request.Header)
		next.ServeHTTP(w, request)
	}), nil
}

func stripForwardingHeaders(header http.Header) {
	for name := range header {
		lower := strings.ToLower(name)
		if lower == "forwarded" || lower == "x-real-ip" || strings.HasPrefix(lower, "x-forwarded-") {
			delete(header, name)
		}
	}
}
