package daemon

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/madebyentropy/tnl/internal/failure"
	"github.com/madebyentropy/tnl/internal/naming"
	"github.com/madebyentropy/tnl/internal/serverhttp"
	"golang.org/x/net/netutil"
)

// redirects never forward plaintext application traffic. only the request's
// authority chooses the HTTPS hostname; forwarded headers are not trusted.
func ingressHTTPRedirect(response http.ResponseWriter, request *http.Request) {
	response.Header().Set("Connection", "close")
	hostname, err := naming.CanonicalizeAuthority(request.Host)
	if err != nil || request.Method == http.MethodConnect || request.URL.Path == "*" {
		serverhttp.WriteProblem(response, http.StatusBadRequest, "invalid_request", "A valid HTTP hostname and path are required", "")
		return
	}
	destination := url.URL{
		Scheme: "https", Host: hostname, Path: request.URL.Path, RawPath: request.URL.RawPath,
		RawQuery: request.URL.RawQuery, ForceQuery: request.URL.ForceQuery,
	}
	if destination.Path == "" {
		destination.Path = "/"
	}
	response.Header().Set("Location", destination.String())
	response.WriteHeader(http.StatusPermanentRedirect)
}

func (d *daemon) startIngressHTTP(ctx context.Context, address string, listener net.Listener, limit int) error {
	if limit <= 0 {
		return failure.Wrap("configure HTTP redirect capacity", failure.ServerConfigInvalid, errors.New("HTTP redirect connection capacity must be positive"))
	}
	if listener == nil {
		var err error
		listener, err = net.Listen("tcp", address)
		if err != nil {
			return failure.WrapSetting("listen for HTTP redirects", failure.ServerIngressFailed, failure.SettingIngressHTTPListen, err)
		}
	}
	d.redirectListener = netutil.LimitListener(listener, limit)
	d.redirectServer = &http.Server{
		Handler:     http.HandlerFunc(ingressHTTPRedirect),
		BaseContext: func(net.Listener) context.Context { return ctx },
		// redirects need headers only and do no backend work. short read/write
		// deadlines bound slow clients; 16 KiB bounds each admitted header block.
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 5 * time.Second, MaxHeaderBytes: 16 << 10,
	}
	d.redirectServer.SetKeepAlivesEnabled(false)
	d.start("serve HTTP redirects", func() error { return d.redirectServer.Serve(d.redirectListener) })
	return nil
}
