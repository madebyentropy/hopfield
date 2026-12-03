package httpcache

import (
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/madebyentropy/tnl/internal/transport/httpstream"
	"golang.org/x/net/http/httpguts"
)

func unsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions && method != http.MethodTrace
}

func cacheableRequest(r *http.Request) bool {
	if r.Method != http.MethodGet || r.ContentLength != 0 || len(r.TransferEncoding) != 0 ||
		r.TLS != nil && len(r.TLS.PeerCertificates) != 0 ||
		httpstream.IsReadinessProbe(r) || strings.HasPrefix(r.URL.Path, "/__tnl/") {
		return false
	}
	for _, name := range []string{"Authorization", "Proxy-Authorization", "Cookie", "Range", "Upgrade", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range"} {
		if _, found := r.Header[http.CanonicalHeaderKey(name)]; found {
			return false
		}
	}
	d, ok := directives(r.Header)
	return ok && !has(d, "no-store")
}

func directives(header http.Header) (map[string]string, bool) {
	result := make(map[string]string)
	for _, part := range strings.Split(strings.Join(header.Values("Cache-Control"), ","), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, value, _ := strings.Cut(part, "=")
		name = strings.ToLower(strings.TrimSpace(name))
		if _, duplicate := result[name]; duplicate {
			return nil, false
		}
		value = strings.TrimSpace(value)
		if strings.Contains(value, `"`) {
			if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' ||
				strings.ContainsAny(value[1:len(value)-1], `"\\`) {
				return nil, false
			}
			value = value[1 : len(value)-1]
		}
		result[name] = value
	}
	return result, true
}

func has(d map[string]string, key string) bool { _, ok := d[key]; return ok }

func seconds(text string) (time.Duration, bool) {
	if text == "" {
		return 0, false
	}
	for _, c := range text {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(text, 10, 64)
	if err != nil || n > math.MaxInt64/int64(time.Second) {
		return 0, false
	}
	return time.Duration(n) * time.Second, true
}

func requestAllowsAge(r *http.Request, age, lifetime time.Duration) bool {
	d, ok := directives(r.Header)
	if !ok {
		return false
	}
	if has(d, "no-cache") || strings.Contains(strings.ToLower(strings.Join(r.Header.Values("Pragma"), ",")), "no-cache") {
		return false
	}
	if has(d, "max-age") {
		maxAge, valid := seconds(d["max-age"])
		if !valid || maxAge == 0 || age > maxAge {
			return false
		}
	}
	if has(d, "min-fresh") {
		fresh, valid := seconds(d["min-fresh"])
		if !valid || fresh >= lifetime-age {
			return false
		}
	}
	return true
}

func responsePolicy(r *http.Response, started, received time.Time) (lifetime, age time.Duration, vary []string, ok bool) {
	if r.StatusCode != http.StatusOK || r.Body == nil || len(r.Trailer) != 0 {
		return
	}
	for _, name := range []string{"Set-Cookie", "Content-Range", "Upgrade", "Trailer"} {
		if _, found := r.Header[name]; found {
			return
		}
	}
	for name := range r.Header {
		if strings.HasPrefix(name, http.TrailerPrefix) {
			return
		}
	}
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "text/event-stream") {
		return
	}
	d, valid := directives(r.Header)
	if !valid || has(d, "private") || has(d, "no-store") || has(d, "no-cache") {
		return
	}
	date := received
	if values := r.Header.Values("Date"); len(values) != 0 {
		if len(values) != 1 {
			return
		}
		date, _ = http.ParseTime(values[0])
		if date.IsZero() {
			return
		}
	}
	switch {
	case has(d, "s-maxage"):
		lifetime, valid = seconds(d["s-maxage"])
	case has(d, "max-age"):
		lifetime, valid = seconds(d["max-age"])
	default:
		values := r.Header.Values("Expires")
		if len(values) != 1 {
			return
		}
		expires, err := http.ParseTime(values[0])
		valid = err == nil
		lifetime = expires.Sub(date)
	}
	if !valid || lifetime <= 0 {
		return
	}
	if values := r.Header.Values("Age"); len(values) != 0 {
		if len(values) != 1 {
			return
		}
		age, valid = seconds(values[0])
		if !valid {
			return
		}
	}
	delay := max(time.Duration(0), received.Sub(started))
	if age > time.Duration(math.MaxInt64)-delay {
		return
	}
	age = max(max(time.Duration(0), received.Sub(date)), age+delay)
	if age >= lifetime {
		return
	}
	for _, raw := range strings.Split(strings.Join(r.Header.Values("Vary"), ","), ",") {
		name := http.CanonicalHeaderKey(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if name == "*" || !httpguts.ValidHeaderFieldName(name) {
			return
		}
		vary = append(vary, name)
	}
	slices.Sort(vary)
	vary = slices.Compact(vary)
	ok = true
	return
}

func headerValue(h http.Header, name string) string {
	// distinguish a missing field from an explicitly empty field and preserve
	// multiple field values without ambiguous delimiters.
	values, found := h[name]
	if !found {
		return "-"
	}
	var out strings.Builder
	for _, value := range values {
		out.WriteString(strconv.Itoa(len(value)))
		out.WriteByte(':')
		out.WriteString(value)
	}
	return out.String()
}

func matches(e *entry, r *http.Request) bool {
	for i, name := range e.vary {
		if e.values[i] != headerValue(r.Header, name) {
			return false
		}
	}
	return true
}

func headerShape(e *entry) string { return strings.Join(e.vary, "\x00") }
func variant(e *entry) string     { return strings.Join(e.values, "\x00") }
