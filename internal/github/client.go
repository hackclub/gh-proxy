package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Client struct {
	pool       *pgxpool.Pool
	http       *http.Client
	refreshing sync.Map

	tokens *tokenPool
	syncMu sync.Mutex

	ratesMu sync.Mutex
	rates   map[rateKey]limitCat
}

const (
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
	// Optimized HTTP client for high throughput
	transport := &http.Transport{
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   20,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}

	return &Client{
		pool:   pool,
		tokens: newTokenPool(),
		rates:  make(map[rateKey]limitCat),
		http: &http.Client{
			Timeout:   15 * time.Second, // Faster timeout for high throughput
			Transport: transport,
		},
	}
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
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var rr rateAPIResp
	_ = json.NewDecoder(resp.Body).Decode(&rr)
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

func (c *Client) Do(ctx context.Context, method, rawURL string, body []byte) (status int, headers http.Header, respBody []byte, donor string, err error) {
	parsed, perr := url.Parse(rawURL)
	if perr != nil {
		return 0, nil, nil, "", fmt.Errorf("invalid url: %w", perr)
	}
	if parsed.Scheme != "https" || parsed.Host != "api.github.com" {
		return 0, nil, nil, "", fmt.Errorf("disallowed request target")
	}
	safeURL := parsed.String()
	cat := categoryFor(safeURL)
	if err := c.ensureTokensLoaded(ctx); err != nil {
		return 0, nil, nil, "", err
	}

	tried := make(map[string]struct{}, maxAttempts)
	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		tok, release, earliestReset, perr := c.tokens.pick(cat, tried)
		if perr != nil {
			if status != 0 {
				return status, headers, respBody, donor, lastErr
			}
			if errors.Is(perr, errPoolExhausted) {
				return 0, nil, nil, "", &PoolExhaustedError{Category: cat, Reset: earliestReset}
			}
			return 0, nil, nil, "", perr
		}
		tried[tok.id] = struct{}{}

		st, hdr, b, sendErr := c.send(ctx, method, safeURL, body, tok, release)
		if sendErr != nil {
			return 0, nil, nil, "", sendErr
		}
		status, headers, respBody, donor = st, hdr, b, tok.user
		lastErr = nil

		if isRevokedResponse(st, b) {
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
			return status, headers, respBody, donor, lastErr
		}

		// GitHub reports the token's remaining quota on every response; only ask
		// /rate_limit when the headers are missing.
		if !c.recordRateHeaders(tok.id, cat, hdr) {
			go c.refreshRate(tok.id, tok.token)
		}

		now := c.tokens.now()
		resCat := responseResource(hdr, cat)

		if reset, exhausted := quotaReset(st, hdr); exhausted {
			until := reset
			if !until.After(now) {
				until = now.Add(minCooldown)
			}
			c.tokens.setCooldown(tok.id, resCat, until)
			if attempt < maxAttempts {
				continue
			}
			return status, headers, respBody, donor, nil
		}

		if isGraphQLRateLimited(cat, st, b) {
			until := now.Add(minCooldown)
			if reset, rerr := strconv.ParseInt(hdr.Get("X-RateLimit-Reset"), 10, 64); rerr == nil {
				if rt := time.Unix(reset, 0); rt.After(until) {
					until = rt
				}
			}
			c.tokens.setCooldown(tok.id, resCat, until)
			if attempt < maxAttempts {
				continue
			}
			return status, headers, respBody, donor, nil
		}

		if cd, isSecondary := secondaryCooldown(st, hdr, b, now); isSecondary {
			c.tokens.setCooldown(tok.id, resCat, now.Add(cd))
			return status, headers, respBody, donor, nil
		}

		return status, headers, respBody, donor, nil
	}

	return status, headers, respBody, donor, lastErr
}

func (c *Client) send(ctx context.Context, method, safeURL string, body []byte, tok tokenSelection, release func()) (int, http.Header, []byte, error) {
	defer release()
	req, err := http.NewRequestWithContext(ctx, method, safeURL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "gh-proxy/1.0")
	req.Header.Set("Authorization", "Bearer "+tok.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, b, nil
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
