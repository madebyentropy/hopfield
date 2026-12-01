package httpaccess

import (
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestRestrictedBrowserRedirectRequiresTopLevelNavigationAndStopsLoops(t *testing.T) {
	a := &Browser{}
	for _, kind := range []string{"navigation", "login disabled", "fetch", "iframe", "post", "loop", "encoded redirect", "websocket"} {
		t.Run(kind, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "https://web.example.test/settings?tab=profile", nil)
			r.Header.Set("Sec-Fetch-Mode", "navigate")
			r.Header.Set("Sec-Fetch-Dest", "document")
			switch kind {
			case "fetch":
				r.Header.Set("Sec-Fetch-Mode", "cors")
			case "iframe":
				r.Header.Set("Sec-Fetch-Dest", "iframe")
			case "post":
				r.Method = http.MethodPost
			case "loop":
				r.AddCookie(&http.Cookie{Name: LoginAttemptCookieName, Value: "1"})
			case "encoded redirect":
				r.URL.Path = "//other.test/"
			case "websocket":
				r.Header.Set("Upgrade", "websocket")
			}
			w := httptest.NewRecorder()
			redirected := a.RedirectRestricted(w, r, kind != "login disabled")
			if redirected != (kind == "navigation") {
				t.Fatalf("redirected=%t status=%d", redirected, w.Code)
			}
			if redirected {
				cookies := w.Result().Cookies()
				if len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly || cookies[0].Domain != "" {
					t.Fatal("attempt cookie is not host-bound")
				}
			}
		})
	}
}

func TestRestrictedActionsKeepTheLoopGuardAndBoundTheReturnPath(t *testing.T) {
	path := "/settings?tab=profile&next=%2Fdashboard"
	request := httptest.NewRequest(http.MethodGet, "https://web.example.test"+path, nil)
	request.Header.Set("Accept", "text/html")
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	request.Header.Set("Sec-Fetch-Dest", "document")
	request.AddCookie(&http.Cookie{Name: LoginAttemptCookieName, Value: "1"})
	access := &Browser{}
	response := httptest.NewRecorder()
	if access.RedirectRestricted(response, request, true) || response.Header().Get("Location") != "" ||
		len(response.Result().Cookies()) != 0 {
		t.Fatal("manual recovery bypassed the redirect-loop guard")
	}
	actions := access.RestrictedActions(request, true)
	if len(actions) != 2 || actions[0].Label != "sign in again" || actions[1].Label != "switch account" {
		t.Fatal("denied navigation has no manual recovery actions", actions)
	}
	for index, action := range actions {
		location, err := url.Parse(action.URL)
		if err != nil || location.IsAbs() || location.Host != "" || location.Path != "/__tnl/team/login" ||
			location.Query().Get("return") != path || (location.Query().Get("switch") == "1") != (index == 1) {
			t.Fatalf("recovery action changed the return path or account selection: %q", action.URL)
		}
	}
	if _, err := request.Cookie(LoginAttemptCookieName); err != nil {
		t.Fatal("offering manual recovery removed the loop guard")
	}
}

func TestRestrictedActionsRequireAnEligibleBrowserNavigation(t *testing.T) {
	for _, kind := range []string{
		"login disabled", "nil browser", "fetch", "iframe", "post", "head", "websocket",
		"plain", "html disabled", "visitor header", "empty share header", "retired header", "client certificate",
		"external path", "encoded external path",
	} {
		t.Run(kind, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "https://web.example.test/settings", nil)
			request.Header.Set("Accept", "text/html")
			request.Header.Set("Sec-Fetch-Mode", "navigate")
			request.Header.Set("Sec-Fetch-Dest", "document")
			request.AddCookie(&http.Cookie{Name: LoginAttemptCookieName, Value: "1"})
			access := &Browser{}
			switch kind {
			case "nil browser":
				access = nil
			case "fetch":
				request.Header.Set("Sec-Fetch-Mode", "cors")
			case "iframe":
				request.Header.Set("Sec-Fetch-Dest", "iframe")
			case "post":
				request.Method = http.MethodPost
			case "head":
				request.Method = http.MethodHead
			case "websocket":
				request.Header.Set("Upgrade", "websocket")
			case "plain":
				request.Header.Set("Accept", "*/*")
			case "html disabled":
				request.Header.Set("Accept", "text/html;q=0,text/plain")
			case "visitor header":
				request.Header.Set(VisitorTokenHeader, "invalid")
			case "empty share header":
				request.Header["tnl-share-token"] = []string{""}
			case "retired header":
				request.Header.Set("Tnl-Access-Token", "invalid")
			case "client certificate":
				request.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{{}}}
			case "external path":
				request.URL.Path = "//other.example.test/"
			case "encoded external path":
				request.URL.Path, request.URL.RawPath = "//other.example.test/", "/%2Fother.example.test/"
			}
			if actions := access.RestrictedActions(request, kind != "login disabled"); len(actions) != 0 {
				t.Fatal("non-browser or explicit-credential denial offered sign-in", actions)
			}
		})
	}
}
