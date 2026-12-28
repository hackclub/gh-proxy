package server

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gh-proxy/internal/cache"
	"gh-proxy/internal/config"
	gh "gh-proxy/internal/github"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func gzipBytes(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func newTestProxyServer(t *testing.T, cacheMaxAge, swrSec int64, rt roundTripFunc) (*Server, string) {
	t.Helper()
	apiKey := "test_app_host_secret123456"
	keyHash := sha256Hex(apiKey)

	ghClient := gh.New(nil)
	ghClient.SetStaticTokens([]gh.StaticToken{{ID: "t1", Token: "tok1", User: "alice"}})
	ghClient.SetTransport(rt)

	s := &Server{
		cfg:       config.Config{BaseURL: testBaseURL, MaxProxyBodyBytes: 1 << 20},
		cache:     cache.NewMemory(cacheMaxAge, 10, swrSec),
		gh:        ghClient,
		hub:       newWSHub(),
		ratelimit: newRateLimiter(),
		apiKeys:   newAPIKeyCache(time.Minute),
		usage:     newStatsWriter(nil),
	}
	s.apiKeys.put(keyHash, apiKeyInfo{perSec: 1000, display: "test_app_host_secret"})
	s.Router = s.routes()
	return s, apiKey
}

func ghHeaders(etag string, gzipped bool) http.Header {
	h := http.Header{}
	h.Set("Content-Type", "application/json")
	h.Set("X-RateLimit-Limit", "5000")
	h.Set("X-RateLimit-Remaining", "4999")
	h.Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10))
	h.Set("X-RateLimit-Resource", "core")
	if etag != "" {
		h.Set("ETag", etag)
	}
	if gzipped {
		h.Set("Content-Encoding", "gzip")
	}
	return h
}

func TestProxyGzipPassThroughAndClientNegotiation(t *testing.T) {
	payload := `{"repo":"hackclub/gh-proxy","stars":999}`
	gzPayload := gzipBytes(t, payload)
	var upstreamCalls atomic.Int32

	s, apiKey := newTestProxyServer(t, 60, 0, func(r *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Errorf("upstream Accept-Encoding = %q, want gzip", r.Header.Get("Accept-Encoding"))
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     ghHeaders(`"v1"`, true),
			Body:       io.NopCloser(bytes.NewReader(gzPayload)),
		}, nil
	})

	// 1. Gzip-capable client on cache miss gets raw gzip pass-through.
	req1 := httptest.NewRequest(http.MethodGet, "/gh/repos/hackclub/gh-proxy", nil)
	req1.Header.Set("X-API-Key", apiKey)
	req1.Header.Set("Accept-Encoding", "gzip, deflate")
	w1 := httptest.NewRecorder()
	s.Router.ServeHTTP(w1, req1)

	if w1.Code != http.StatusOK {
		t.Fatalf("req1 status = %d, want 200", w1.Code)
	}
	if w1.Header().Get("X-Gh-Proxy-Cache") != "miss" {
		t.Errorf("req1 cache = %q, want miss", w1.Header().Get("X-Gh-Proxy-Cache"))
	}
	if w1.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("req1 Content-Encoding = %q, want gzip", w1.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(w1.Body.Bytes(), gzPayload) {
		t.Errorf("req1 body did not pass through raw gzip bytes")
	}

	// 2. Gzip-capable client on cache hit gets cached gzip bytes with 0 upstream calls.
	req2 := httptest.NewRequest(http.MethodGet, "/gh/repos/hackclub/gh-proxy", nil)
	req2.Header.Set("X-API-Key", apiKey)
	req2.Header.Set("Accept-Encoding", "gzip")
	w2 := httptest.NewRecorder()
	s.Router.ServeHTTP(w2, req2)

	if w2.Code != http.StatusOK || w2.Header().Get("X-Gh-Proxy-Cache") != "hit" || w2.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("req2 = status:%d cache:%q enc:%q", w2.Code, w2.Header().Get("X-Gh-Proxy-Cache"), w2.Header().Get("Content-Encoding"))
	}
	if !bytes.Equal(w2.Body.Bytes(), gzPayload) {
		t.Error("req2 body mismatch")
	}

	// 3. Plain client (no Accept-Encoding) on cache hit gets transparently gunzipped JSON.
	req3 := httptest.NewRequest(http.MethodGet, "/gh/repos/hackclub/gh-proxy", nil)
	req3.Header.Set("X-API-Key", apiKey)
	w3 := httptest.NewRecorder()
	s.Router.ServeHTTP(w3, req3)

	if w3.Code != http.StatusOK || w3.Header().Get("X-Gh-Proxy-Cache") != "hit" {
		t.Fatalf("req3 = status:%d cache:%q", w3.Code, w3.Header().Get("X-Gh-Proxy-Cache"))
	}
	if enc := w3.Header().Get("Content-Encoding"); enc != "" {
		t.Errorf("req3 Content-Encoding = %q, want empty for non-gzip client", enc)
	}
	if w3.Body.String() != payload {
		t.Errorf("req3 body = %q, want %q", w3.Body.String(), payload)
	}
	if upstreamCalls.Load() != 1 {
		t.Errorf("upstreamCalls = %d, want 1", upstreamCalls.Load())
	}
}

func TestProxySingleflightCoalescesConcurrentMisses(t *testing.T) {
	payload := `{"coalesced":true}`
	gzPayload := gzipBytes(t, payload)
	var upstreamCalls atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	s, apiKey := newTestProxyServer(t, 60, 0, func(r *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     ghHeaders(`"sf1"`, true),
			Body:       io.NopCloser(bytes.NewReader(gzPayload)),
		}, nil
	})

	const callers = 12
	var wg sync.WaitGroup
	errs := make(chan string, callers)
	for i := range callers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/gh/repos/hackclub/coalesce", nil)
			req.Header.Set("X-API-Key", apiKey)
			wantGzip := i%2 == 0
			if wantGzip {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			w := httptest.NewRecorder()
			s.Router.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				errs <- "bad status"
				return
			}
			if wantGzip {
				if w.Header().Get("Content-Encoding") != "gzip" || !bytes.Equal(w.Body.Bytes(), gzPayload) {
					errs <- "gzip mismatch"
				}
			} else {
				if w.Header().Get("Content-Encoding") != "" || w.Body.String() != payload {
					errs <- "plain mismatch"
				}
			}
		}(i)
	}

	<-started
	time.Sleep(30 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(errs)

	for e := range errs {
		t.Errorf("caller error: %s", e)
	}
	if got := upstreamCalls.Load(); got != 1 {
		t.Errorf("upstreamCalls = %d, want 1 (all %d callers should coalesce)", got, callers)
	}
}

func TestProxyGraphQLCachingSkipsErrorsAndMutations(t *testing.T) {
	var calls atomic.Int32
	s, apiKey := newTestProxyServer(t, 60, 0, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		body, _ := io.ReadAll(r.Body)
		h := ghHeaders("", false)
		h.Set("X-RateLimit-Resource", "graphql")
		if strings.Contains(string(body), "failField") {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     h,
				Body:       io.NopCloser(strings.NewReader(`{"errors":[{"message":"boom"}]}`)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader(`{"data":{"viewer":{"login":"alice"}}}`)),
		}, nil
	})

	doGQL := func(query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/gh/graphql", strings.NewReader(query))
		req.Header.Set("X-API-Key", apiKey)
		w := httptest.NewRecorder()
		s.Router.ServeHTTP(w, req)
		return w
	}

	// Valid read-only query caches on second call.
	q := `{"query":"query { viewer { login } }"}`
	if w := doGQL(q); w.Code != 200 || w.Header().Get("X-Gh-Proxy-Cache") != "miss" {
		t.Fatalf("first gql: %d %q", w.Code, w.Header().Get("X-Gh-Proxy-Cache"))
	}
	if w := doGQL(q); w.Code != 200 || w.Header().Get("X-Gh-Proxy-Cache") != "hit" {
		t.Fatalf("second gql: %d %q, want hit", w.Code, w.Header().Get("X-Gh-Proxy-Cache"))
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}

	// GraphQL response containing "errors" must NOT be cached.
	errQ := `{"query":"query { failField }"}`
	doGQL(errQ)
	doGQL(errQ)
	if calls.Load() != 3 {
		t.Errorf("error graphql response was cached: calls = %d, want 3", calls.Load())
	}

	// Mutations must never be cached.
	mutQ := `{"query":"mutation { addStar(input:{}) { clientMutationId } }"}`
	doGQL(mutQ)
	doGQL(mutQ)
	if calls.Load() != 5 {
		t.Errorf("graphql mutation was cached: calls = %d, want 5", calls.Load())
	}
}

func TestProxyETagRevalidation304AndNoCache(t *testing.T) {
	var calls atomic.Int32
	var sawIfNoneMatch atomic.Bool

	s, apiKey := newTestProxyServer(t, 60, 0, func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if inm := r.Header.Get("If-None-Match"); inm == `"etag-1"` {
			sawIfNoneMatch.Store(true)
			return &http.Response{
				StatusCode: http.StatusNotModified,
				Header:     ghHeaders(`"etag-1"`, false),
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}
		if n > 1 {
			t.Errorf("expected If-None-Match on call %d", n)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     ghHeaders(`"etag-1"`, false),
			Body:       io.NopCloser(strings.NewReader(`{"v":1}`)),
		}, nil
	})

	// Seed cache.
	req1 := httptest.NewRequest(http.MethodGet, "/gh/repos/hackclub/etag", nil)
	req1.Header.Set("X-API-Key", apiKey)
	w1 := httptest.NewRecorder()
	s.Router.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK || w1.Body.String() != `{"v":1}` {
		t.Fatalf("req1 = %d %q", w1.Code, w1.Body.String())
	}

	// Request with Cache-Control: no-cache triggers conditional If-None-Match -> 304 -> 200 revalidated.
	req2 := httptest.NewRequest(http.MethodGet, "/gh/repos/hackclub/etag", nil)
	req2.Header.Set("X-API-Key", apiKey)
	req2.Header.Set("Cache-Control", "no-cache")
	w2 := httptest.NewRecorder()
	s.Router.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK || w2.Header().Get("X-Gh-Proxy-Cache") != "revalidated" || w2.Body.String() != `{"v":1}` {
		t.Fatalf("req2 = %d cache=%q body=%q, want 200 revalidated", w2.Code, w2.Header().Get("X-Gh-Proxy-Cache"), w2.Body.String())
	}
	if !sawIfNoneMatch.Load() {
		t.Error("expected upstream request to carry If-None-Match")
	}
}

func TestWSHubBroadcastRecentNeverBlocks(t *testing.T) {
	h := newWSHub()
	// Zero connected clients: never sends to channel or blocks.
	for range 100 {
		h.broadcastRecent(map[string]any{"path": "/gh/zen"})
	}
	if len(h.broadcast) != 0 {
		t.Errorf("len(broadcast) = %d with 0 clients, want 0", len(h.broadcast))
	}

	// Even with clients connected and nobody draining broadcast, never blocks past buffer capacity.
	h.clientCount.Store(1)
	for range 100 {
		h.broadcastRecent(map[string]any{"path": "/gh/zen"})
	}
	if len(h.broadcast) != cap(h.broadcast) {
		t.Errorf("len(broadcast) = %d, want %d", len(h.broadcast), cap(h.broadcast))
	}
}

func TestProxyNegativeCaches404And301Not500(t *testing.T) {
	var calls atomic.Int32
	s, apiKey := newTestProxyServer(t, 60, 0, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		switch {
		case strings.Contains(r.URL.Path, "missing"):
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     ghHeaders("", false),
				Body:       io.NopCloser(strings.NewReader(`{"message":"Not Found"}`)),
			}, nil
		case strings.Contains(r.URL.Path, "moved"):
			return &http.Response{
				StatusCode: http.StatusMovedPermanently,
				Header:     ghHeaders("", false),
				Body:       io.NopCloser(strings.NewReader(`{"message":"Moved"}`)),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     ghHeaders("", false),
				Body:       io.NopCloser(strings.NewReader(`{"message":"oops"}`)),
			}, nil
		}
	})
	s.cfg = config.Load()
	s.cfg.BaseURL = testBaseURL
	s.cfg.MaxProxyBodyBytes = 1 << 20

	get := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("X-API-Key", apiKey)
		w := httptest.NewRecorder()
		s.Router.ServeHTTP(w, req)
		return w
	}

	// 404 caches on second call.
	if w := get("/gh/repos/a/missing"); w.Code != 404 || w.Header().Get("X-Gh-Proxy-Cache") != "miss" {
		t.Fatalf("first 404: %d %q", w.Code, w.Header().Get("X-Gh-Proxy-Cache"))
	}
	if w := get("/gh/repos/a/missing"); w.Code != 404 || w.Header().Get("X-Gh-Proxy-Cache") != "hit" {
		t.Fatalf("second 404: %d %q, want 404 hit", w.Code, w.Header().Get("X-Gh-Proxy-Cache"))
	}
	// 301 caches on second call.
	if w := get("/gh/repos/a/moved"); w.Code != 301 || w.Header().Get("X-Gh-Proxy-Cache") != "miss" {
		t.Fatalf("first 301: %d %q", w.Code, w.Header().Get("X-Gh-Proxy-Cache"))
	}
	if w := get("/gh/repos/a/moved"); w.Code != 301 || w.Header().Get("X-Gh-Proxy-Cache") != "hit" {
		t.Fatalf("second 301: %d %q, want 301 hit", w.Code, w.Header().Get("X-Gh-Proxy-Cache"))
	}
	// 500 must NEVER be cached.
	get("/gh/repos/a/boom")
	get("/gh/repos/a/boom")
	if got := calls.Load(); got != 4 {
		t.Errorf("upstream calls = %d, want 4 (1x404 + 1x301 + 2x500)", got)
	}
}

func TestProxyGraphQLCanonicalizesEquivalentBodies(t *testing.T) {
	var calls atomic.Int32
	s, apiKey := newTestProxyServer(t, 60, 0, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		h := ghHeaders("", false)
		h.Set("X-RateLimit-Resource", "graphql")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader(`{"data":{"ok":true}}`)),
		}, nil
	})

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/gh/graphql", strings.NewReader(body))
		req.Header.Set("X-API-Key", apiKey)
		w := httptest.NewRecorder()
		s.Router.ServeHTTP(w, req)
		return w
	}

	w1 := post(`{"variables":{"b":2,"a":1},"query":"  query { viewer { login } }  "}`)
	if w1.Code != 200 || w1.Header().Get("X-Gh-Proxy-Cache") != "miss" {
		t.Fatalf("first gql: %d %q", w1.Code, w1.Header().Get("X-Gh-Proxy-Cache"))
	}
	w2 := post(`{"query":"query { viewer { login } }","variables":{"a":1,"b":2}}`)
	if w2.Code != 200 || w2.Header().Get("X-Gh-Proxy-Cache") != "hit" {
		t.Fatalf("second equivalent gql: %d %q, want hit", w2.Code, w2.Header().Get("X-Gh-Proxy-Cache"))
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}
}

func TestLoggingResponseWriterForwardsFlush(t *testing.T) {
	rec := httptest.NewRecorder()
	lrw := &loggingResponseWriter{ResponseWriter: rec, status: 200}
	sw := newSwallowErrorWriter(lrw)
	if sw.flusher == nil {
		t.Fatal("expected loggingResponseWriter to implement http.Flusher")
	}
	_, _ = sw.Write([]byte("chunk"))
	if !rec.Flushed {
		t.Error("expected Write through swallowErrorWriter to flush underlying recorder")
	}
}

func TestPublicRoutesSendCacheControl(t *testing.T) {
	s := newDiscoveryServer(t)
	for _, p := range []string{"/openapi.json", "/docs", "/llms.txt", "/robots.txt", "/sitemap.xml", "/assets/favicon.svg"} {
		w := do(t, s, http.MethodGet, p, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, w.Code)
		}
		if cc := w.Header().Get("Cache-Control"); !strings.Contains(cc, "public") {
			t.Errorf("GET %s Cache-Control = %q, want public", p, cc)
		}
	}
}
