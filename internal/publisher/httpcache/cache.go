// package httpcache owns run-local application response storage and its shared
// process byte budget. service owners close caches after joining visitors; proxy
// and inline handlers use it only after authorization and request admission.
// it never owns visitor permission, publication, target selection, or retries.
package httpcache

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/madebyentropy/tnl/internal/policy/applicationlimits"
)

const DefaultProcessBytes int64 = 128 << 20

// Budget serializes accounting, not I/O. every cache uses this one lock; fills
// reserve storage before allocating and retain it through eviction while pinned.
type Budget struct {
	mu        sync.Mutex
	max, used int64
}

func NewBudget(bytes int64) (*Budget, error) {
	if bytes < 1 || bytes > 9007199254740991 {
		return nil, errors.New("HTTP cache byte budget must be a positive safe integer")
	}
	return &Budget{max: bytes}, nil
}

var processBudget = sync.OnceValues(func() (*Budget, error) { return resolveProcessBudget(os.LookupEnv) })

func resolveProcessBudget(lookup func(string) (string, bool)) (*Budget, error) {
	bytes := DefaultProcessBytes
	if text, found := lookup("TNL_PUBLISHER_HTTP_CACHE_BYTES"); found {
		var err error
		bytes, err = strconv.ParseInt(text, 10, 64)
		if err != nil {
			return nil, errors.New("TNL_PUBLISHER_HTTP_CACHE_BYTES must be a positive safe integer")
		}
	}
	budget, err := NewBudget(bytes)
	if err != nil {
		return nil, errors.New("TNL_PUBLISHER_HTTP_CACHE_BYTES must be a positive safe integer")
	}
	return budget, nil
}

func ProcessBudget() (*Budget, error) { return processBudget() }

type Cache struct {
	budget              *Budget
	max, entryMax, used int64
	entryCount          int
	lru                 list.List
	targets             map[string]*target
	closed              bool
	now                 func() time.Time
}

type target struct {
	identity string
	current  bool
	// writes fence fills as well as stored entries.
	writes uint64
}

type entry struct {
	cache                *Cache
	target               *target
	key                  string
	vary                 []string
	values               []string
	header               http.Header
	body                 [][]byte
	length, charged      int64
	received             time.Time
	initialAge, lifetime time.Duration
	element              *list.Element
	refs                 int
}

type selection struct {
	cache  *Cache
	target *target
}
type selectionKey struct{}

func New(settings applicationlimits.HTTPCache, budget *Budget) (*Cache, error) {
	max, entryMax, entries, err := settings.Resolve()
	if err != nil {
		return nil, err
	}
	if !settings.Enabled {
		return nil, nil
	}
	if budget == nil {
		return nil, errors.New("HTTP cache requires a process byte budget")
	}
	return &Cache{budget: budget, max: max, entryMax: entryMax, entryCount: entries,
		targets: make(map[string]*target), now: time.Now}, nil
}

// Select captures the selected target while its routing owner holds the selection
// lock. late requests keep their old target token and cannot resurrect retired data.
func (c *Cache) Select(r *http.Request, slot, identity string) *http.Request {
	if c == nil {
		return r
	}
	c.budget.mu.Lock()
	t := c.targets[slot]
	if t == nil || t.identity != identity {
		if t != nil {
			t.current = false
			c.invalidateLocked(t)
		}
		t = &target{identity: identity, current: true}
		if !c.closed {
			c.targets[slot] = t
		} else {
			t.current = false
		}
	}
	c.budget.mu.Unlock()
	return r.WithContext(context.WithValue(r.Context(), selectionKey{}, selection{c, t}))
}

func (c *Cache) Close() {
	if c == nil {
		return
	}
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	c.closed = true
	for _, t := range c.targets {
		t.current = false
	}
	c.targets = nil
	for e := c.lru.Back(); e != nil; e = c.lru.Back() {
		c.removeLocked(e.Value.(*entry))
	}
}

func (c *Cache) invalidateLocked(t *target) {
	t.writes++
	for element := c.lru.Back(); element != nil; {
		previous := element.Prev()
		e := element.Value.(*entry)
		if e.target == t {
			c.removeLocked(e)
		}
		element = previous
	}
}

func (c *Cache) invalidateAllLocked() {
	for _, t := range c.targets {
		t.writes++
	}
	for e := c.lru.Back(); e != nil; e = c.lru.Back() {
		c.removeLocked(e.Value.(*entry))
	}
}

func (c *Cache) removeLocked(e *entry) {
	c.lru.Remove(e.element)
	e.element = nil
	c.releaseLocked(e)
}

func (c *Cache) releaseLocked(e *entry) {
	e.refs--
	if e.refs == 0 {
		c.used -= e.charged
		c.budget.used -= e.charged
		e.body, e.header = nil, nil
	}
}

func (c *Cache) reserveLocked(n int64) bool {
	if n > c.max || n > c.budget.max {
		return false
	}
	for c.used > c.max-n || c.budget.used > c.budget.max-n {
		e := c.lru.Back()
		if e == nil {
			return false
		}
		c.removeLocked(e.Value.(*entry))
	}
	c.used += n
	c.budget.used += n
	return true
}

type transport struct {
	cache *Cache
	next  http.RoundTripper
}

// Transport stores upstream responses before response observers or HTML hooks.
// replay creates fresh response/header objects, bound to this request, every time.
func (c *Cache) Transport(next http.RoundTripper) http.RoundTripper {
	if c == nil {
		return next
	}
	return transport{c, next}
}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	c := t.cache
	selected, ok := r.Context().Value(selectionKey{}).(selection)
	if !ok || selected.cache != c {
		return t.next.RoundTrip(r)
	}
	if r.Context().Err() != nil {
		return nil, r.Context().Err()
	}
	started := c.now()
	key := r.Host + "\x00" + r.URL.String()
	eligible := cacheableRequest(r)
	hit, writes := c.lookup(r, selected.target, key, started, eligible)
	if hit != nil {
		return hit, nil
	}
	if d, _ := directives(r.Header); has(d, "only-if-cached") {
		return &http.Response{StatusCode: http.StatusGatewayTimeout, Status: "504 Gateway Timeout",
			Header: http.Header{"Cache-Control": {"no-store"}, "Cache-Status": {"tnl; fwd=uri-miss"}},
			Body:   http.NoBody, Request: r}, nil
	}
	response, err := t.next.RoundTrip(r)
	if err != nil {
		return response, err
	}
	target := selected.target
	if unsafeMethod(r.Method) && response.StatusCode >= 200 && response.StatusCode < 400 {
		// conservative run-wide invalidation also covers related URLs, mounts,
		// aliases, and in-flight pre-write fills.
		c.budget.mu.Lock()
		c.invalidateAllLocked()
		c.budget.mu.Unlock()
	}
	if eligible {
		c.invalidateResponse(selected.target, key, response, started)
	}
	status := "tnl; fwd=bypass"
	if eligible {
		status = "tnl; fwd=uri-miss"
		if fill := c.begin(r, response, target, key, writes, started); fill != nil {
			response.Body = &captureBody{ReadCloser: response.Body, fill: fill, request: r}
		}
	}
	response.Header.Add("Cache-Status", status)
	return response, nil
}

func (c *Cache) invalidateResponse(target *target, key string, response *http.Response, started time.Time) {
	// an explicit fresh fetch can replace a formerly public representation with
	// private/no-store content. do not leave the old reusable response behind.
	if _, _, _, ok := responsePolicy(response, started, c.now()); ok {
		return
	}
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	target.writes++
	for element := c.lru.Back(); element != nil; {
		previous := element.Prev()
		e := element.Value.(*entry)
		if e.target == target && e.key == key {
			c.removeLocked(e)
		}
		element = previous
	}
}

func (c *Cache) lookup(r *http.Request, target *target, key string, started time.Time, eligible bool) (*http.Response, uint64) {
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	writes := target.writes
	if eligible && !c.closed && target.current {
		for element := c.lru.Front(); element != nil; {
			next := element.Next()
			e := element.Value.(*entry)
			age := e.age(started)
			if age >= e.lifetime {
				c.removeLocked(e)
			} else if e.target == target && e.key == key && matches(e, r) && requestAllowsAge(r, age, e.lifetime) {
				e.refs++
				c.lru.MoveToFront(element)
				header := e.header.Clone()
				header.Set("Age", strconv.FormatInt(int64(age/time.Second), 10))
				header.Add("Cache-Status", "tnl; hit")
				body := &entryBody{reader: bodyReader(e.body), cache: c, entry: e}
				return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: header,
					Body: body, ContentLength: e.length, Request: r, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}, writes
			}
			element = next
		}
	}
	return nil, writes
}

func bodyReader(chunks [][]byte) io.Reader {
	readers := make([]io.Reader, len(chunks))
	for i, chunk := range chunks {
		readers[i] = bytes.NewReader(chunk)
	}
	return io.MultiReader(readers...)
}

type entryBody struct {
	mu     sync.Mutex
	reader io.Reader
	cache  *Cache
	entry  *entry
}

func (b *entryBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.reader == nil {
		return 0, io.EOF
	}
	return b.reader.Read(p)
}

func (b *entryBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entry != nil {
		b.cache.budget.mu.Lock()
		b.cache.releaseLocked(b.entry)
		b.cache.budget.mu.Unlock()
		b.entry = nil
		b.reader = nil
	}
	return nil
}

type fill struct {
	entry    *entry
	writes   uint64
	expected int64
}

func (c *Cache) begin(r *http.Request, response *http.Response, t *target, key string, writes uint64, started time.Time) *fill {
	now := c.now()
	lifetime, initialAge, vary, ok := responsePolicy(response, started, now)
	if !ok || response.ContentLength > c.entryMax {
		return nil
	}
	charge := int64(512 + len(key))
	for name, values := range response.Header {
		charge += int64(len(name))
		for _, value := range values {
			charge += int64(len(value))
		}
	}
	for _, name := range vary {
		charge += int64(len(name) + len(headerValue(r.Header, name)))
	}
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	if c.closed || !t.current || t.writes != writes || charge > c.entryMax || !c.reserveLocked(charge) {
		return nil
	}
	e := &entry{cache: c, target: t, key: key, vary: vary, header: response.Header.Clone(),
		received: now, lifetime: lifetime, initialAge: initialAge, charged: charge, refs: 1}
	for _, name := range vary {
		e.values = append(e.values, headerValue(r.Header, name))
	}
	return &fill{entry: e, writes: writes, expected: response.ContentLength}
}

func (f *fill) append(data []byte) {
	if f.entry == nil || len(data) == 0 {
		return
	}
	e := f.entry
	c := e.cache
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	if c.closed || !e.target.current || e.target.writes != f.writes {
		c.releaseLocked(e)
		f.entry = nil
		return
	}
	for len(data) > 0 {
		var last []byte
		if len(e.body) > 0 {
			last = e.body[len(e.body)-1]
		}
		if len(last) == cap(last) {
			size := min(int64(16<<10), c.entryMax-e.charged)
			if size < 1 || !c.reserveLocked(size) {
				c.releaseLocked(e)
				f.entry = nil
				return
			}
			last = make([]byte, 0, int(size))
			e.charged += size
			e.body = append(e.body, last)
		}
		n := min(len(data), cap(last)-len(last))
		last = append(last, data[:n]...)
		e.body[len(e.body)-1] = last
		e.length += int64(n)
		data = data[n:]
	}
}

func (f *fill) finish(complete bool) {
	if f.entry == nil {
		return
	}
	e := f.entry
	c := e.cache
	c.budget.mu.Lock()
	defer c.budget.mu.Unlock()
	if complete && !c.closed && e.target.current && e.target.writes == f.writes &&
		(f.expected < 0 || f.expected == e.length) &&
		e.age(c.now()) < e.lifetime {
		// a changed Vary definition replaces old variants. same-definition
		// variants replace only their exact request header values.
		for element := c.lru.Back(); element != nil; {
			previous := element.Prev()
			old := element.Value.(*entry)
			if old.target == e.target && old.key == e.key && (headerShape(old) != headerShape(e) || variant(old) == variant(e)) {
				c.removeLocked(old)
			}
			element = previous
		}
		for c.lru.Len() >= c.entryCount {
			c.removeLocked(c.lru.Back().Value.(*entry))
		}
		e.element = c.lru.PushFront(e)
	} else {
		c.releaseLocked(e)
	}
	f.entry = nil
}

func (e *entry) age(now time.Time) time.Duration {
	elapsed := max(time.Duration(0), now.Sub(e.received))
	if elapsed >= e.lifetime-e.initialAge {
		return e.lifetime
	}
	return e.initialAge + elapsed
}

type captureBody struct {
	io.ReadCloser
	mu      sync.Mutex
	fill    *fill
	request *http.Request
}

func (b *captureBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fill.append(p[:n])
	if err != nil {
		b.fill.finish(err == io.EOF && b.request.Context().Err() == nil)
	}
	return n, err
}

func (b *captureBody) Close() error {
	b.mu.Lock()
	b.fill.finish(false)
	b.mu.Unlock()
	return b.ReadCloser.Close()
}
