package github

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Client struct {
	pool       *pgxpool.Pool
	httpPool   []*http.Client
	httpNext   atomic.Uint64
	refreshing sync.Map

	tokens *tokenPool
	syncMu sync.Mutex

	ratesMu sync.Mutex
	rates   map[rateKey]limitCat
}

const (
	// httpPoolSize shards outbound requests across multiple HTTP/2 connections
	// to avoid single-TCP head-of-line blocking on high-RTT links.
	httpPoolSize = 4
	// maxAttempts bounds how many donated tokens one request may try.
	maxAttempts = 3
	// minCooldown prevents hot-looping a token when clocks are slightly skewed.
	minCooldown = 5 * time.Second
	// defaultSecondaryCooldown is used when GitHub reports a secondary rate
	// limit without a Retry-After header.
	defaultSecondaryCooldown = 60 * time.Second
	// maxSecondaryCooldown caps how long a Retry-After header can sideline a token.
	maxSecondaryCooldown = 5 * time.Minute
)

type rateKey struct{ tokenID, category string }

func New(pool *pgxpool.Pool) *Client {
	sessionCache := tls.NewLRUClientSessionCache(64)
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	clients := make([]*http.Client, httpPoolSize)
	for i := range clients {
		tr := &http.Transport{
			DialContext:           dialer.DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   50,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			DisableCompression:    true,
			TLSClientConfig: &tls.Config{
				MinVersion:         tls.VersionTLS13,
				ClientSessionCache: sessionCache,
			},
		}
		clients[i] = &http.Client{
			Timeout:   15 * time.Second, // Faster timeout for high throughput
			Transport: tr,
		}
	}

	return &Client{
		pool:     pool,
		httpPool: clients,
		tokens:   newTokenPool(),
		rates:    make(map[rateKey]limitCat),
	}
}

func (c *Client) httpClient() *http.Client {
	if len(c.httpPool) == 1 {
		return c.httpPool[0]
	}
	i := c.httpNext.Add(1) - 1
	return c.httpPool[i%uint64(len(c.httpPool))]
}

// Warmup establishes DNS, TCP, TLS 1.3, and HTTP/2 connections to api.github.com
// across the transport pool so early requests after startup skip cold handshakes.
func (c *Client) Warmup(ctx context.Context) {
	var wg sync.WaitGroup
	for _, hc := range c.httpPool {
		wg.Add(1)
		go func(hc *http.Client) {
			defer wg.Done()
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(wctx, http.MethodHead, "https://api.github.com/", nil)
			if err != nil {
				return
			}
			req.Header.Set("User-Agent", "gh-proxy/1.0")
			resp, err := hc.Do(req)
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}(hc)
	}
	wg.Wait()
}

type rateLimits struct {
	Core, Search, CodeSearch, GraphQL limitCat
}

type limitCat struct {
	Limit, Remaining int
	Reset            time.Time
}

type rateAPIResp struct {
	Resources map[string]struct {
		Limit     int   `json:"limit"`
		Used      int   `json:"used"`
		Remaining int   `json:"remaining"`
		Reset     int64 `json:"reset"`
	} `json:"resources"`
}

func (c *Client) refreshRate(tokenID string, token string) {
	if _, busy := c.refreshing.LoadOrStore(tokenID, struct{}{}); busy {
		return
	}
	defer c.refreshing.Delete(tokenID)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	req, _ := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/rate_limit", nil)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Accept-Encoding", "gzip")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	bodyReader := io.Reader(resp.Body)
	if IsGzip(resp.Header) {
		gz, gzErr := gzip.NewReader(resp.Body)
		if gzErr != nil {
			return
		}
		defer gz.Close()
		bodyReader = gz
	}
	var rr rateAPIResp
	_ = json.NewDecoder(bodyReader).Decode(&rr)
	// One connection, one round trip for every category.
	batch := &pgx.Batch{}
	for k, v := range rr.Resources {
		reset := time.Unix(v.Reset, 0)
		c.tokens.recordLimit(tokenID, k, limitCat{Limit: v.Limit, Remaining: v.Remaining, Reset: reset})
		batch.Queue(`INSERT INTO token_rate_limits(token_id,category,rate_limit,remaining,reset,updated_at) VALUES($1,$2,$3,$4,$5,now()) ON CONFLICT (token_id,category) DO UPDATE SET rate_limit=EXCLUDED.rate_limit, remaining=EXCLUDED.remaining, reset=EXCLUDED.reset, updated_at=now()`, tokenID, k, v.Limit, v.Remaining, reset)
	}
	if c.pool == nil {
		return
	}
	batch.Queue(`UPDATE donated_tokens SET last_ok_at=now() WHERE id=$1`, tokenID)
	_ = c.pool.SendBatch(ctx, batch).Close()
}

// SyncTokens refreshes the in-memory token pool from Postgres.
func (c *Client) SyncTokens(ctx context.Context) error {
	if c.pool == nil {
		return nil
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	return c.syncTokensLocked(ctx)
}

func (c *Client) ensureTokensLoaded(ctx context.Context) error {
	if c.tokens.isLoaded() || c.pool == nil {
		return nil
	}
	c.syncMu.Lock()
	defer c.syncMu.Unlock()
	if c.tokens.isLoaded() {
		return nil
	}
	return c.syncTokensLocked(ctx)
}

func (c *Client) syncTokensLocked(ctx context.Context) error {
	rows, err := c.pool.Query(ctx, `
		SELECT dt.id::text, dt.token, dt.github_user,
		       COALESCE(tr.category, ''), COALESCE(tr.rate_limit, 0), COALESCE(tr.remaining, 0), tr.reset
		FROM donated_tokens dt
		LEFT JOIN token_rate_limits tr ON tr.token_id = dt.id AND tr.reset > now()
		WHERE dt.revoked = false`)
	if err != nil {
		return err
	}
	defer rows.Close()

	byID := make(map[string]*tokenSnapshot)
	order := make([]string, 0)
	for rows.Next() {
		var id, token, user, cat string
		var limit, remaining int
		var reset *time.Time
		if err := rows.Scan(&id, &token, &user, &cat, &limit, &remaining, &reset); err != nil {
			return err
		}
		snap, ok := byID[id]
		if !ok {
			snap = &tokenSnapshot{
				id:     id,
				token:  token,
				user:   user,
				limits: make(map[string]limitCat),
			}
			byID[id] = snap
			order = append(order, id)
		}
		if cat != "" && reset != nil {
			snap.limits[cat] = limitCat{Limit: limit, Remaining: remaining, Reset: *reset}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	snaps := make([]tokenSnapshot, len(order))
	for i, id := range order {
		snaps[i] = *byID[id]
	}
	c.tokens.applySnapshot(snaps)
	return nil
}

// RunTokenSync keeps the in-memory token pool synced with Postgres until ctx is
// canceled, running an immediate sync at startup.
func (c *Client) RunTokenSync(ctx context.Context, every time.Duration) {
	syncOnce := func() {
		sctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if err := c.SyncTokens(sctx); err != nil {
			log.Printf("token pool sync failed: %v", err)
		}
		cancel()
	}
	syncOnce()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			syncOnce()
		}
	}
}

// StaticToken defines an in-memory token for standalone or test setups.
type StaticToken struct {
	ID    string
	Token string
	User  string
}

// SetStaticTokens loads a fixed token set into the in-memory pool.
func (c *Client) SetStaticTokens(tokens []StaticToken) {
	snaps := make([]tokenSnapshot, len(tokens))
	for i, t := range tokens {
		snaps[i] = tokenSnapshot{id: t.ID, token: t.Token, user: t.User}
	}
	c.tokens.applySnapshot(snaps)
}

// SetTransport replaces the underlying HTTP transport used for GitHub requests.
func (c *Client) SetTransport(rt http.RoundTripper) {
	for _, hc := range c.httpPool {
		hc.Transport = rt
	}
}

// InvalidateTokens triggers a background refresh of the in-memory token pool so
// newly donated or re-authenticated tokens become active right away.
func (c *Client) InvalidateTokens() {
	if c.pool == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := c.SyncTokens(ctx); err != nil {
			log.Printf("token pool refresh failed: %v", err)
		}
	}()
}

func categoryFor(url string) string {
	if strings.Contains(url, "/graphql") {
		return "graphql"
	}
	if strings.Contains(url, "/search/code") {
		return "code_search"
	}
	if strings.Contains(url, "/search/") {
		return "search"
	}
	return "core"
}

func responseResource(h http.Header, fallback string) string {
	if r := h.Get("X-RateLimit-Resource"); r != "" {
		return r
	}
	return fallback
}

// quotaReset reports when a token can be used again if GitHub refused the
// request because its primary quota is exhausted. Secondary limits carry
// Retry-After (or non-zero remaining) and are handled separately.
func quotaReset(status int, h http.Header) (time.Time, bool) {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return time.Time{}, false
	}
	if h.Get("X-RateLimit-Remaining") != "0" || h.Get("Retry-After") != "" {
		return time.Time{}, false
	}
	reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(reset, 0), true
}

// isGraphQLRateLimited checks whether a GraphQL 200 OK response failed due to
// GitHub's GraphQL rate limiter before executing the query.
func isGraphQLRateLimited(cat string, status int, body []byte) bool {
	if cat != "graphql" || status != http.StatusOK || !bytes.Contains(body, []byte("RATE_LIMITED")) {
		return false
	}
	var payload struct {
		Errors []struct {
			Type string `json:"type"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return false
	}
	for _, e := range payload.Errors {
		if e.Type == "RATE_LIMITED" {
			return true
		}
	}
	return false
}

// secondaryCooldown reports how long to avoid a token when GitHub returns a
// secondary rate limit. Secondary limits are per-token (concurrent requests or
// points/min), so we cool down that token without retrying the failing request.
func secondaryCooldown(status int, h http.Header, body []byte, now time.Time) (time.Duration, bool) {
	if status != http.StatusForbidden && status != http.StatusTooManyRequests {
		return 0, false
	}
	if d, ok := parseRetryAfter(h.Get("Retry-After"), now); ok {
		return clampCooldown(d), true
	}
	if bytes.Contains(bytes.ToLower(body), []byte("secondary rate limit")) {
		return defaultSecondaryCooldown, true
	}
	return 0, false
}

func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			secs = 0
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

func clampCooldown(d time.Duration) time.Duration {
	if d < minCooldown {
		return minCooldown
	}
	if d > maxSecondaryCooldown {
		return maxSecondaryCooldown
	}
	return d
}

func isRevokedResponse(status int, body []byte) bool {
	if status == http.StatusUnauthorized {
		return true
	}
	if status == http.StatusForbidden {
		var em struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(body, &em)
		return strings.Contains(strings.ToLower(em.Message), "bad credentials")
	}
	return false
}

// IsGzip reports whether h carries Content-Encoding: gzip.
func IsGzip(h http.Header) bool {
	return strings.EqualFold(strings.TrimSpace(h.Get("Content-Encoding")), "gzip")
}

// Gunzip decompresses a gzipped payload.
func Gunzip(b []byte) ([]byte, error) {
	if len(b) == 0 {
		return nil, nil
	}
	r, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func gunzipIfNeeded(h http.Header, b []byte) []byte {
	if !IsGzip(h) || len(b) == 0 {
		return b
	}
	plain, err := Gunzip(b)
	if err != nil {
		return b
	}
	return plain
}

// RequestOptions configures an upstream GitHub API call.
type RequestOptions struct {
	Method      string
	URL         string
	Body        []byte
	IfNoneMatch string
	// StreamTo, when non-nil, is called as soon as headers arrive for
	// non-retryable REST responses (not 304, 401, 403, 429, or GraphQL 200).
	// If it returns a non-nil writer, the response body is streamed straight to
	// dst (decompressed if decompressStream is true) while up to maxCapture raw
	// bytes are captured into Response.Body for caching and coalesced callers.
	StreamTo func(status int, headers http.Header, donor string) (dst io.Writer, decompressStream bool, maxCapture int64)
}

// Response is returned by DoWithOptions.
type Response struct {
	Status          int
	Headers         http.Header
	Body            []byte
	ContentEncoding string // "" or "gzip"
	Donor           string
	Streamed        bool
	Truncated       bool
	ReadErr         error
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.limit < 0 {
		l.truncated = true
		return len(p), nil
	}
	if l.truncated {
		return len(p), nil
	}
	if l.limit > 0 && int64(l.buf.Len())+int64(len(p)) > l.limit {
		l.truncated = true
		l.buf.Reset()
		return len(p), nil
	}
	_, _ = l.buf.Write(p)
	return len(p), nil
}

func (c *Client) Do(ctx context.Context, method, rawURL string, body []byte) (status int, headers http.Header, respBody []byte, donor string, err error) {
	res, err := c.DoWithOptions(ctx, RequestOptions{
		Method: method,
		URL:    rawURL,
		Body:   body,
	})
	return res.Status, res.Headers, res.Body, res.Donor, err
}

func (c *Client) DoWithOptions(ctx context.Context, opts RequestOptions) (Response, error) {
	parsed, perr := parseGitHubURL(opts.URL)
	if perr != nil {
		return Response{}, perr
	}
	cat := categoryFor(parsed.Path)
	if err := c.ensureTokensLoaded(ctx); err != nil {
		return Response{}, err
	}

	tried := make(map[string]struct{}, maxAttempts)
	var lastRes Response
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		tok, release, earliestReset, perr := c.tokens.pick(cat, tried)
		if perr != nil {
			if lastRes.Status != 0 {
				return lastRes, lastErr
			}
			if errors.Is(perr, errPoolExhausted) {
				return Response{}, &PoolExhaustedError{Category: cat, Reset: earliestReset}
			}
			return Response{}, perr
		}
		tried[tok.id] = struct{}{}

		res, sendErr := c.send(ctx, opts, parsed, cat, tok, release)
		if sendErr != nil {
			return Response{}, sendErr
		}
		lastRes = res
		lastErr = nil

		if res.Streamed {
			return res, nil
		}

		// Inspect decompressed body only when checking error or GraphQL payloads.
		if res.Status == http.StatusUnauthorized || res.Status == http.StatusForbidden {
			plain := gunzipIfNeeded(res.Headers, res.Body)
			if isRevokedResponse(res.Status, plain) {
				c.tokens.remove(tok.id)
				if c.pool != nil {
					_, _ = c.pool.Exec(ctx, `UPDATE donated_tokens SET revoked=true WHERE id=$1`, tok.id)
				}
				logMsg := "token unauthorized; marked revoked"
				if tok.user != "" {
					logMsg += " (@" + tok.user + ")"
				}
				log.Println(logMsg)
				lastErr = errors.New(logMsg)
				if attempt < maxAttempts {
					continue
				}
				return res, lastErr
			}
		}

		now := c.tokens.now()
		resCat := responseResource(res.Headers, cat)

		if reset, exhausted := quotaReset(res.Status, res.Headers); exhausted {
			until := reset
			if !until.After(now) {
				until = now.Add(minCooldown)
			}
			c.tokens.setCooldown(tok.id, resCat, until)
			if attempt < maxAttempts {
				continue
			}
			return res, nil
		}

		if cat == "graphql" && res.Status == http.StatusOK {
			plain := gunzipIfNeeded(res.Headers, res.Body)
			if isGraphQLRateLimited(cat, res.Status, plain) {
				until := now.Add(minCooldown)
				if reset, rerr := strconv.ParseInt(res.Headers.Get("X-RateLimit-Reset"), 10, 64); rerr == nil {
					if rt := time.Unix(reset, 0); rt.After(until) {
						until = rt
					}
				}
				c.tokens.setCooldown(tok.id, resCat, until)
				if attempt < maxAttempts {
					continue
				}
				return res, nil
			}
		}

		if res.Status == http.StatusForbidden || res.Status == http.StatusTooManyRequests {
			plain := gunzipIfNeeded(res.Headers, res.Body)
			if cd, isSecondary := secondaryCooldown(res.Status, res.Headers, plain, now); isSecondary {
				c.tokens.setCooldown(tok.id, resCat, now.Add(cd))
				return res, nil
			}
		}

		return res, nil
	}

	return lastRes, lastErr
}

func canStreamResponse(method, cat string, status int) bool {
	if status == http.StatusNotModified ||
		status == http.StatusUnauthorized ||
		status == http.StatusForbidden ||
		status == http.StatusTooManyRequests {
		return false
	}
	if cat == "graphql" && status == http.StatusOK {
		return false
	}
	return true
}

type githubTarget struct {
	Path     string
	RawPath  string
	RawQuery string
}

func parseGitHubURL(rawURL string) (githubTarget, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return githubTarget{}, fmt.Errorf("invalid url: %w", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "api.github.com" || parsed.User != nil || parsed.Opaque != "" {
		return githubTarget{}, fmt.Errorf("disallowed request target")
	}
	// Reject path traversal segments so callers cannot escape intended API paths.
	for _, seg := range strings.Split(parsed.Path, "/") {
		if seg == ".." {
			return githubTarget{}, fmt.Errorf("disallowed request path")
		}
	}
	cleanPath := "/"
	if parsed.Path != "" {
		cleanPath = path.Clean("/" + parsed.Path)
		if strings.HasSuffix(parsed.Path, "/") && cleanPath != "/" {
			cleanPath += "/"
		}
	}
	rawPath := ""
	if parsed.RawPath != "" && !strings.Contains(parsed.RawPath, "..") && parsed.EscapedPath() == parsed.RawPath {
		rawPath = parsed.RawPath
	}
	return githubTarget{
		Path:     cleanPath,
		RawPath:  rawPath,
		RawQuery: parsed.RawQuery,
	}, nil
}

func (c *Client) send(ctx context.Context, opts RequestOptions, target githubTarget, cat string, tok tokenSelection, release func()) (Response, error) {
	defer release()
	req, err := http.NewRequestWithContext(ctx, opts.Method, "https://api.github.com/", bytes.NewReader(opts.Body))
	if err != nil {
		return Response{}, err
	}
	req.URL.Path = target.Path
	req.URL.RawPath = target.RawPath
	req.URL.RawQuery = target.RawQuery
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gh-proxy/1.0")
	req.Header.Set("Authorization", "Bearer "+tok.token)
	if opts.IfNoneMatch != "" && (opts.Method == http.MethodGet || opts.Method == http.MethodHead) {
		req.Header.Set("If-None-Match", opts.IfNoneMatch)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Response{}, err
	}
	defer resp.Body.Close()

	// Record rate limit headers as soon as headers arrive, unless the token
	// might be revoked (401/403 bad credentials is checked by the caller).
	if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
		if !c.recordRateHeaders(tok.id, cat, resp.Header) {
			go c.refreshRate(tok.id, tok.token)
		}
	}

	enc := ""
	if IsGzip(resp.Header) {
		enc = "gzip"
	}

	if opts.StreamTo != nil && canStreamResponse(opts.Method, cat, resp.StatusCode) {
		if dst, decompressStream, maxCapture := opts.StreamTo(resp.StatusCode, resp.Header, tok.user); dst != nil {
			capBuf := &limitedBuffer{limit: maxCapture}
			var readErr error
			hasBody := opts.Method != http.MethodHead && resp.StatusCode != http.StatusNoContent
			if hasBody {
				tee := io.TeeReader(resp.Body, capBuf)
				if decompressStream && enc == "gzip" {
					gz, gzErr := gzip.NewReader(tee)
					if gzErr != nil {
						if !errors.Is(gzErr, io.EOF) {
							readErr = gzErr
						}
					} else {
						_, readErr = io.Copy(dst, gz)
						_ = gz.Close()
					}
				} else {
					_, readErr = io.Copy(dst, tee)
				}
			}
			return Response{
				Status:          resp.StatusCode,
				Headers:         resp.Header,
				Body:            capBuf.buf.Bytes(),
				ContentEncoding: enc,
				Donor:           tok.user,
				Streamed:        true,
				Truncated:       capBuf.truncated,
				ReadErr:         readErr,
			}, nil
		}
	}

	b, readErr := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusForbidden {
		plain := gunzipIfNeeded(resp.Header, b)
		if !isRevokedResponse(resp.StatusCode, plain) {
			if !c.recordRateHeaders(tok.id, cat, resp.Header) {
				go c.refreshRate(tok.id, tok.token)
			}
		}
	}
	return Response{
		Status:          resp.StatusCode,
		Headers:         resp.Header,
		Body:            b,
		ContentEncoding: enc,
		Donor:           tok.user,
		ReadErr:         readErr,
	}, nil
}

func (c *Client) recordRateHeaders(tokenID, category string, h http.Header) bool {
	limit, err1 := strconv.Atoi(h.Get("X-RateLimit-Limit"))
	remaining, err2 := strconv.Atoi(h.Get("X-RateLimit-Remaining"))
	reset, err3 := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	category = responseResource(h, category)
	sample := limitCat{Limit: limit, Remaining: remaining, Reset: time.Unix(reset, 0)}
	c.tokens.recordLimit(tokenID, category, sample)
	k := rateKey{tokenID, category}
	c.ratesMu.Lock()
	if cur, ok := c.rates[k]; !ok || newerRate(sample, cur) {
		c.rates[k] = sample
	}
	c.ratesMu.Unlock()
	return true
}

// newerRate reports whether a supersedes b. Responses can finish out of
// order, but within one window remaining only goes down.
func newerRate(a, b limitCat) bool {
	if !a.Reset.Equal(b.Reset) {
		return a.Reset.After(b.Reset)
	}
	return a.Remaining < b.Remaining
}

// RunRateWriter flushes recorded rate limits every interval until ctx is canceled.
func (c *Client) RunRateWriter(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			if err := c.FlushRates(fctx); err != nil {
				log.Printf("rate limit flush failed, will retry: %v", err)
			}
			cancel()
		}
	}
}

// FlushRates writes the recorded rate limits in one batch. On failure they
// are kept, unless a newer sample arrived meanwhile, for the next flush.
func (c *Client) FlushRates(ctx context.Context) error {
	c.ratesMu.Lock()
	rates := c.rates
	c.rates = make(map[rateKey]limitCat)
	c.ratesMu.Unlock()
	if len(rates) == 0 {
		return nil
	}
	var ids, cats, tokens []string
	var limits, remaining []int32
	var resets []time.Time
	seen := map[string]bool{}
	for k, v := range rates {
		ids = append(ids, k.tokenID)
		cats = append(cats, k.category)
		limits = append(limits, int32(v.Limit))
		remaining = append(remaining, int32(v.Remaining))
		resets = append(resets, v.Reset)
		if !seen[k.tokenID] {
			seen[k.tokenID] = true
			tokens = append(tokens, k.tokenID)
		}
	}
	batch := &pgx.Batch{}
	// The join skips tokens deleted since the request. The WHERE keeps another
	// instance's older sample from overwriting a newer one.
	batch.Queue(`
		INSERT INTO token_rate_limits (token_id, category, rate_limit, remaining, reset, updated_at)
		SELECT dt.id, v.category, v.rate_limit, v.remaining, v.reset, now()
		FROM unnest($1::text[], $2::text[], $3::int[], $4::int[], $5::timestamptz[]) AS v(token_id, category, rate_limit, remaining, reset)
		JOIN donated_tokens dt ON dt.id = v.token_id::uuid
		ON CONFLICT (token_id, category) DO UPDATE SET
			rate_limit = EXCLUDED.rate_limit, remaining = EXCLUDED.remaining, reset = EXCLUDED.reset, updated_at = now()
		WHERE EXCLUDED.reset > token_rate_limits.reset
		   OR (EXCLUDED.reset = token_rate_limits.reset AND EXCLUDED.remaining <= token_rate_limits.remaining)
	`, ids, cats, limits, remaining, resets)
	batch.Queue(`UPDATE donated_tokens SET last_ok_at = now() WHERE id = ANY($1::text[]::uuid[])`, tokens)
	if err := c.pool.SendBatch(ctx, batch).Close(); err != nil {
		c.ratesMu.Lock()
		for k, v := range rates {
			if cur, ok := c.rates[k]; !ok || newerRate(v, cur) {
				c.rates[k] = v
			}
		}
		c.ratesMu.Unlock()
		return err
	}
	return nil
}
