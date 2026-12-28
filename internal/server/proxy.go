package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gh-proxy/internal/cache"
	gh "gh-proxy/internal/github"
)

const (
	// maxUnboundedCapture caps how much of a streamed response is buffered
	// when MAX_CACHE_SIZE_MB is 0 (unbounded), preventing huge downloads from
	// growing memory without bound.
	maxUnboundedCapture = 16 << 20
	// upstreamFetchTimeout bounds detached singleflight/revalidation fetches so
	// one disconnected client cannot hang or cancel coalesced callers.
	upstreamFetchTimeout = 20 * time.Second
)

type fetchResult struct {
	status      int
	headers     http.Header
	body        []byte
	encoding    string
	donor       string
	cacheStatus string
	truncated   bool
	readErr     error
}

type swallowErrorWriter struct {
	w       io.Writer
	flusher http.Flusher
	err     error
}

func newSwallowErrorWriter(w http.ResponseWriter) *swallowErrorWriter {
	flusher, _ := w.(http.Flusher)
	return &swallowErrorWriter{w: w, flusher: flusher}
}

func (s *swallowErrorWriter) Write(p []byte) (int, error) {
	if s.err != nil {
		return len(p), nil
	}
	n, err := s.w.Write(p)
	if err != nil {
		s.err = err
		return len(p), nil
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return n, nil
}

func clientAcceptsGzip(acceptEncoding string) bool {
	if acceptEncoding == "" {
		return false
	}
	for _, part := range strings.Split(acceptEncoding, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		enc, params, _ := strings.Cut(part, ";")
		enc = strings.TrimSpace(strings.ToLower(enc))
		if enc != "gzip" {
			continue
		}
		if qZero(params) {
			return false
		}
		return true
	}
	return false
}

func qZero(params string) bool {
	for _, p := range strings.Split(params, ";") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		return err == nil && q <= 0
	}
	return false
}

func requestDisablesCache(r *http.Request) bool {
	cc := strings.ToLower(r.Header.Get("Cache-Control"))
	return strings.Contains(cc, "no-cache") || strings.Contains(cc, "no-store")
}

func isCacheableRequest(method, fullTarget string, body []byte) bool {
	if method == http.MethodGet || method == http.MethodHead {
		return true
	}
	if method == http.MethodPost && ghCategory(fullTarget) == "graphql" && len(body) > 0 {
		return !isGraphQLMutation(body)
	}
	return false
}

func isGraphQLMutation(body []byte) bool {
	var payload struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return true
	}
	q := strings.TrimSpace(payload.Query)
	if q == "" {
		return true
	}
	for strings.HasPrefix(q, "#") {
		nl := strings.IndexByte(q, '\n')
		if nl < 0 {
			return true
		}
		q = strings.TrimSpace(q[nl+1:])
	}
	low := strings.ToLower(q)
	return strings.HasPrefix(low, "mutation") || strings.HasPrefix(low, "subscription")
}

func hasGraphQLErrors(hdr http.Header, body []byte) bool {
	plain := body
	if gh.IsGzip(hdr) && len(body) > 0 {
		var err error
		plain, err = gh.Gunzip(body)
		if err != nil {
			return true
		}
	}
	if !bytes.Contains(plain, []byte(`"errors"`)) {
		return false
	}
	var payload struct {
		Errors []json.RawMessage `json:"errors"`
	}
	if err := json.Unmarshal(plain, &payload); err != nil {
		return true
	}
	return len(payload.Errors) > 0
}

func canonicalCacheKey(method, fullTarget, cat string, body []byte) string {
	if method == http.MethodPost && cat == "graphql" && len(body) > 0 {
		if canon, ok := canonicalizeGraphQLBody(body); ok {
			return cache.Key(method, fullTarget, canon)
		}
	}
	return cache.Key(method, fullTarget, body)
}

func canonicalizeGraphQLBody(body []byte) ([]byte, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var raw map[string]any
	if err := dec.Decode(&raw); err != nil || raw == nil {
		return nil, false
	}
	if q, ok := raw["query"].(string); ok {
		raw["query"] = strings.TrimSpace(q)
	}
	canon, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	return canon, true
}

func (s *Server) storeCacheResponse(key, method, cat string, res gh.Response) {
	if s.cache == nil || res.ReadErr != nil || res.Truncated {
		return
	}
	cc := strings.ToLower(res.Headers.Get("Cache-Control"))
	if strings.Contains(cc, "no-cache") || strings.Contains(cc, "no-store") {
		return
	}
	if res.Status == http.StatusOK {
		if cat == "graphql" && hasGraphQLErrors(res.Headers, res.Body) {
			return
		}
		s.cache.PutOwned(key, res.Status, res.Headers, res.Body, res.ContentEncoding)
		return
	}
	if (method == http.MethodGet || method == http.MethodHead) &&
		(res.Status == http.StatusNotFound || res.Status == http.StatusGone || res.Status == http.StatusMovedPermanently) {
		if ttl := time.Duration(s.cfg.NegativeCacheTime.Duration()) * time.Second; ttl > 0 {
			s.cache.PutOwnedWithTTL(key, res.Status, res.Headers, res.Body, res.ContentEncoding, ttl)
		}
	}
}

func addVaryHeader(h http.Header, token string) {
	for _, existing := range h.Values("Vary") {
		for _, part := range strings.Split(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(part), token) {
				return
			}
		}
	}
	h.Add("Vary", token)
}

func writeProxyHeaders(dst http.Header, src http.Header, cacheStatus, category, display, donor string, rlState rateLimitState, sendGzip bool) {
	wHeaderCopy(dst, src)
	if sendGzip {
		dst.Set("Content-Encoding", "gzip")
		addVaryHeader(dst, "Accept-Encoding")
	} else {
		dst.Del("Content-Encoding")
	}
	dst.Set("X-Gh-Proxy-Cache", cacheStatus)
	dst.Set("X-Gh-Proxy-Category", category)
	setRateLimitHeaders(dst, rlState)
	dst.Set("X-Gh-Proxy-Client", display)
	if donor != "" {
		dst.Set("X-Gh-Proxy-Donor", donor)
	}
}

func writeProxyBody(w http.ResponseWriter, method string, body []byte, bodyEncoding string, sendGzip bool) {
	if method == http.MethodHead || len(body) == 0 {
		return
	}
	if bodyEncoding == "gzip" && !sendGzip {
		gz, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			_, _ = w.Write(body)
			return
		}
		defer gz.Close()
		_, _ = io.Copy(w, gz)
		return
	}
	_, _ = w.Write(body)
}

func (s *Server) maxCaptureBytes(cacheable bool) int64 {
	if !cacheable {
		return -1
	}
	if s.cache != nil {
		if maxB := s.cache.MaxBytes(); maxB > 0 {
			return maxB
		}
	}
	return maxUnboundedCapture
}

func (s *Server) revalidateAsync(key, method, fullTarget string, body []byte, etag string) {
	if s.cache == nil || s.gh == nil {
		return
	}
	go func() {
		_, _, _ = s.revalidating.Do(key, func() (any, error) {
			ctx, cancel := context.WithTimeout(context.Background(), upstreamFetchTimeout)
			defer cancel()
			cat := ghCategory(fullTarget)
			res, err := s.gh.DoWithOptions(ctx, gh.RequestOptions{
				Method:      method,
				URL:         fullTarget,
				Body:        body,
				IfNoneMatch: etag,
			})
			if err != nil {
				return nil, err
			}
			if res.Status == http.StatusNotModified {
				s.cache.Refresh(key, res.Headers)
				return nil, nil
			}
			s.storeCacheResponse(key, method, cat, res)
			return nil, nil
		})
	}()
}

func (s *Server) writeUpstreamError(w http.ResponseWriter, r *http.Request, start time.Time, apiKeyHash, display string, rlState rateLimitState, err error) {
	var poolErr *gh.PoolExhaustedError
	if errors.As(err, &poolErr) {
		setRateLimitHeaders(w.Header(), rlState)
		wait := 1
		if !poolErr.Reset.IsZero() {
			if secs := int(math.Ceil(time.Until(poolErr.Reset).Seconds())); secs > wait {
				wait = secs
			}
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(poolErr.Reset.Unix(), 10))
		}
		w.Header().Set("Retry-After", strconv.Itoa(wait))
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Resource", poolErr.Category)
		s.jsonError(w, "UPSTREAM_RATE_LIMITED", "All donated GitHub tokens are temporarily rate limited", fmt.Sprintf("Retry after %d second(s) when the next token quota resets", wait), http.StatusTooManyRequests)
		s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, http.StatusTooManyRequests, false)
		return
	}
	setRateLimitHeaders(w.Header(), rlState)
	s.jsonError(w, "UPSTREAM_ERROR", "Could not reach the GitHub API", "The proxy could not complete the upstream request; retry with backoff", http.StatusBadGateway)
	s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, http.StatusBadGateway, false)
}

func (s *Server) proxyDirect(w http.ResponseWriter, r *http.Request, start time.Time, apiKeyHash, display, fullTarget, cat string, body []byte, rlState rateLimitState, acceptsGzip, cacheable bool, cacheKey, ifNoneMatch string, staleEntry cache.Entry, hasStale bool) {
	streamed := false
	streamStatus := 0
	var sw *swallowErrorWriter

	opts := gh.RequestOptions{
		Method:      r.Method,
		URL:         fullTarget,
		Body:        body,
		IfNoneMatch: ifNoneMatch,
		StreamTo: func(status int, headers http.Header, donor string) (io.Writer, bool, int64) {
			streamed = true
			streamStatus = status
			upstreamGzip := gh.IsGzip(headers)
			sendGzip := upstreamGzip && acceptsGzip
			writeProxyHeaders(w.Header(), headers, "miss", cat, display, donor, rlState, sendGzip)
			w.WriteHeader(status)
			sw = newSwallowErrorWriter(w)
			if sw.flusher != nil {
				sw.flusher.Flush()
			}
			return sw, upstreamGzip && !acceptsGzip, s.maxCaptureBytes(cacheable)
		},
	}

	res, err := s.gh.DoWithOptions(r.Context(), opts)
	if err != nil {
		log.Println("proxy error:", err)
	}
	if streamed {
		if cacheable {
			s.storeCacheResponse(cacheKey, r.Method, cat, res)
		}
		s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, streamStatus, false)
		return
	}
	if res.Status == 0 {
		s.writeUpstreamError(w, r, start, apiKeyHash, display, rlState, err)
		return
	}
	if res.Status == http.StatusNotModified && hasStale && s.cache != nil {
		refreshed, ok := s.cache.Refresh(cacheKey, res.Headers)
		if !ok {
			refreshed = staleEntry
		}
		sendGzip := refreshed.ContentEncoding == "gzip" && acceptsGzip
		writeProxyHeaders(w.Header(), refreshed.Headers, "revalidated", cat, display, res.Donor, rlState, sendGzip)
		w.WriteHeader(refreshed.Status)
		writeProxyBody(w, r.Method, refreshed.Body, refreshed.ContentEncoding, sendGzip)
		s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, refreshed.Status, false)
		return
	}
	if cacheable {
		s.storeCacheResponse(cacheKey, r.Method, cat, res)
	}
	sendGzip := res.ContentEncoding == "gzip" && acceptsGzip
	writeProxyHeaders(w.Header(), res.Headers, "miss", cat, display, res.Donor, rlState, sendGzip)
	w.WriteHeader(res.Status)
	writeProxyBody(w, r.Method, res.Body, res.ContentEncoding, sendGzip)
	s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, res.Status, false)
}
