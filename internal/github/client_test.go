package github

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func makeResp(status int, h http.Header, body string) *http.Response {
	if h == nil {
		h = http.Header{}
	}
	return &http.Response{
		StatusCode: status,
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func rateHeaders(limit, remaining, reset, resource string) http.Header {
	h := http.Header{}
	h.Set("X-RateLimit-Limit", limit)
	h.Set("X-RateLimit-Remaining", remaining)
	h.Set("X-RateLimit-Reset", reset)
	if resource != "" {
		h.Set("X-RateLimit-Resource", resource)
	}
	return h
}

func newTestClient(now *time.Time, rt roundTripFunc, snaps []tokenSnapshot) *Client {
	c := New(nil)
	c.tokens.now = func() time.Time { return *now }
	c.tokens.applySnapshot(snaps)
	if rt != nil {
		c.SetTransport(rt)
	}
	return c
}

func TestRecordRateHeaders(t *testing.T) {
	c := New(nil)
	if c.recordRateHeaders("t1", "core", http.Header{}) {
		t.Fatal("missing headers should report false")
	}
	if !c.recordRateHeaders("t1", "core", rateHeaders("5000", "4990", "1700000000", "")) {
		t.Fatal("valid headers should report true")
	}
	// X-RateLimit-Resource overrides the category guessed from the URL.
	c.recordRateHeaders("t1", "core", rateHeaders("30", "29", "1700000000", "search"))

	got := c.rates[rateKey{"t1", "core"}]
	if got.Limit != 5000 || got.Remaining != 4990 || !got.Reset.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("core = %+v", got)
	}
	if got := c.rates[rateKey{"t1", "search"}]; got.Remaining != 29 {
		t.Errorf("search = %+v", got)
	}
}

func TestRecordRateHeadersKeepsNewest(t *testing.T) {
	c := New(nil)
	k := rateKey{"t1", "core"}
	c.recordRateHeaders("t1", "core", rateHeaders("5000", "4000", "1000", "core"))
	// A slower response from earlier in the same window arrives late.
	c.recordRateHeaders("t1", "core", rateHeaders("5000", "4100", "1000", "core"))
	if r := c.rates[k].Remaining; r != 4000 {
		t.Errorf("remaining = %d, want 4000 (stale sample ignored)", r)
	}
	// The window reset: a later reset wins even with more remaining.
	c.recordRateHeaders("t1", "core", rateHeaders("5000", "4999", "4600", "core"))
	if r := c.rates[k].Remaining; r != 4999 {
		t.Errorf("remaining = %d, want 4999 after reset", r)
	}
	// A response from the previous window is ignored.
	c.recordRateHeaders("t1", "core", rateHeaders("5000", "3000", "1000", "core"))
	if r := c.rates[k].Remaining; r != 4999 {
		t.Errorf("remaining = %d, want 4999", r)
	}
}

func TestTokenPoolSpreadsAcrossPoolWithoutHotspottingFreshToken(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	reset := now.Add(30 * time.Minute)

	// 1 freshly reset token (100%) + 19 half-full tokens (50%).
	// P2C should prefer the fuller token moderately (~10%), NOT send 100% to it.
	snaps := make([]tokenSnapshot, 20)
	snaps[0] = tokenSnapshot{id: "fresh", token: "tok-fresh", user: "fresh"}
	for i := 1; i < 20; i++ {
		snaps[i] = tokenSnapshot{
			id:    fmt.Sprintf("half-%d", i),
			token: fmt.Sprintf("tok-%d", i),
			user:  fmt.Sprintf("user-%d", i),
			limits: map[string]limitCat{
				"core": {Limit: 5000, Remaining: 2500, Reset: reset},
			},
		}
	}

	p := newTokenPool()
	p.now = func() time.Time { return now }
	p.applySnapshot(snaps)

	counts := map[string]int{}
	const trials = 4000
	for range trials {
		sel, release, _, err := p.pick("core", nil)
		if err != nil {
			t.Fatalf("pick failed: %v", err)
		}
		counts[sel.id]++
		release()
	}

	// Expected share for the single fresh token under P2C is 2/20 = 10% (~400).
	freshShare := float64(counts["fresh"]) / trials
	if freshShare < 0.05 || freshShare > 0.20 {
		t.Errorf("fresh token share = %.2f%%, want ~10%% (spread without hotspotting)", freshShare*100)
	}
	if len(counts) < 20 {
		t.Errorf("only %d/20 tokens were used", len(counts))
	}
}

func TestTokenPoolSkipsExhaustedAndRecoversAfterReset(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	reset := now.Add(10 * time.Minute)

	p := newTokenPool()
	p.now = func() time.Time { return now }
	p.applySnapshot([]tokenSnapshot{
		{
			id: "empty", token: "tok-empty", user: "empty",
			limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 0, Reset: reset}},
		},
		{
			id: "unused", token: "tok-unused", user: "unused",
		},
	})

	for range 20 {
		sel, release, _, err := p.pick("core", nil)
		if err != nil {
			t.Fatalf("pick failed: %v", err)
		}
		if sel.id != "unused" {
			t.Fatalf("picked %q, want unused token (exhausted token must be skipped)", sel.id)
		}
		release()
	}

	// Advance past reset: empty token should recover automatically.
	now = reset.Add(time.Second)
	seen := map[string]bool{}
	for range 50 {
		sel, release, _, err := p.pick("core", nil)
		if err != nil {
			t.Fatalf("pick after reset failed: %v", err)
		}
		seen[sel.id] = true
		release()
	}
	if !seen["empty"] {
		t.Error("expected previously exhausted token to be eligible after reset")
	}
}

func TestTokenPoolInFlightBalancesConcurrencyAndGuardsLastRequest(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	reset := now.Add(30 * time.Minute)

	p := newTokenPool()
	p.now = func() time.Time { return now }
	p.applySnapshot([]tokenSnapshot{
		{id: "t1", token: "tok1", user: "u1", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 1, Reset: reset}}},
		{id: "t2", token: "tok2", user: "u2", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 1, Reset: reset}}},
	})

	sel1, rel1, _, err := p.pick("core", nil)
	if err != nil {
		t.Fatalf("first pick failed: %v", err)
	}
	// With 1 remaining and 1 in-flight on sel1, the next concurrent request must pick the other token.
	sel2, rel2, _, err := p.pick("core", nil)
	if err != nil {
		t.Fatalf("second pick failed: %v", err)
	}
	if sel2.id == sel1.id {
		t.Fatalf("picked %q twice while remaining=1 and in-flight=1", sel1.id)
	}
	// Third concurrent request sees both tokens at remaining-inFlight == 0.
	_, _, earliest, err := p.pick("core", nil)
	if !errors.Is(err, errPoolExhausted) {
		t.Fatalf("third pick err = %v, want errPoolExhausted", err)
	}
	if !earliest.Equal(reset) {
		t.Errorf("earliest reset = %v, want %v", earliest, reset)
	}
	rel1()
	rel2()
}

func TestTokenPoolSnapshotMergePreservesFresherLocalStateAndRedonation(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	reset := now.Add(30 * time.Minute)

	p := newTokenPool()
	p.now = func() time.Time { return now }
	p.applySnapshot([]tokenSnapshot{
		{id: "t1", token: "old-tok", user: "alice", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 4000, Reset: reset}}},
		{id: "t2", token: "tok2", user: "bob"},
	})

	// Local observation is fresher than DB, and t1 has an active cooldown.
	p.recordLimit("t1", "core", limitCat{Limit: 5000, Remaining: 3500, Reset: reset})
	p.setCooldown("t1", "core", now.Add(time.Minute))

	// Re-sync with stale DB sample for t1 and t2 removed.
	p.applySnapshot([]tokenSnapshot{
		{id: "t1", token: "old-tok", user: "alice", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 4000, Reset: reset}}},
	})
	if got := p.byID["t1"].limits["core"].Remaining; got != 3500 {
		t.Errorf("remaining = %d, want 3500 (fresher local sample preserved)", got)
	}
	if _, ok := p.byID["t2"]; ok {
		t.Error("expected removed token t2 to be dropped")
	}
	if _, ok := p.byID["t1"].cooldown["core"]; !ok {
		t.Error("expected active cooldown on unchanged token to be preserved")
	}

	// Donor re-authenticates with a new token string: cooldown should clear.
	p.applySnapshot([]tokenSnapshot{
		{id: "t1", token: "new-tok", user: "alice"},
	})
	if got := p.byID["t1"].token; got != "new-tok" {
		t.Errorf("token = %q, want new-tok", got)
	}
	if len(p.byID["t1"].cooldown) != 0 {
		t.Error("expected cooldown cleared after token re-donation")
	}
}

func TestClientDoRetriesExhaustedToken(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(20*time.Minute).Unix(), 10)

	var calls int
	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") == "Bearer tok-empty" {
			return makeResp(http.StatusForbidden, rateHeaders("5000", "0", resetUnix, "core"), `{"message":"API rate limit exceeded"}`), nil
		}
		return makeResp(http.StatusOK, rateHeaders("5000", "4999", resetUnix, "core"), `{"ok":true}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok-empty", user: "alice"},
		{id: "t2", token: "tok-good", user: "bob"},
	})

	// Force t1 to look slightly fuller initially so it gets chosen first.
	c.tokens.recordLimit("t2", "core", limitCat{Limit: 5000, Remaining: 4000, Reset: now.Add(20 * time.Minute)})

	status, _, body, donor, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/repos/hackclub/gh-proxy", nil)
	if err != nil {
		t.Fatalf("Do failed: %v", err)
	}
	if status != http.StatusOK || donor != "bob" || string(body) != `{"ok":true}` {
		t.Fatalf("got status=%d donor=%q body=%q, want 200 bob", status, donor, body)
	}
	if calls != 2 {
		t.Errorf("calls = %d, want 2 (1 exhausted + 1 retry)", calls)
	}

	// Subsequent call must skip t1 immediately without hitting GitHub for it.
	calls = 0
	status, _, _, donor, err = c.Do(context.Background(), http.MethodGet, "https://api.github.com/repos/hackclub/gh-proxy", nil)
	if err != nil || status != http.StatusOK || donor != "bob" || calls != 1 {
		t.Fatalf("follow-up got status=%d donor=%q calls=%d err=%v, want 200 bob calls=1", status, donor, calls, err)
	}
}

func TestClientDoMarksExhaustedOn200ZeroRemaining(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)

	used := map[string]int{}
	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		auth := r.Header.Get("Authorization")
		used[auth]++
		if auth == "Bearer tok1" {
			return makeResp(http.StatusOK, rateHeaders("5000", "0", resetUnix, "core"), `{}`), nil
		}
		return makeResp(http.StatusOK, rateHeaders("5000", "4500", resetUnix, "core"), `{}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice"},
		{id: "t2", token: "tok2", user: "bob", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 4500, Reset: now.Add(30 * time.Minute)}}},
	})

	// First request picks t1 (unused=1.0 > t2=0.9), succeeds with 200 and remaining=0.
	status, _, _, donor, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/zen", nil)
	if err != nil || status != http.StatusOK || donor != "alice" {
		t.Fatalf("first call got status=%d donor=%q err=%v", status, donor, err)
	}
	// Next 10 requests must never touch t1 again before reset.
	for range 10 {
		status, _, _, donor, err = c.Do(context.Background(), http.MethodGet, "https://api.github.com/zen", nil)
		if err != nil || status != http.StatusOK || donor != "bob" {
			t.Fatalf("follow-up got status=%d donor=%q err=%v, want 200 bob", status, donor, err)
		}
	}
	if used["Bearer tok1"] != 1 {
		t.Errorf("tok1 used %d times, want 1", used["Bearer tok1"])
	}
}

func TestClientDoRetriesRevokedToken(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)

	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer tok-revoked" {
			return makeResp(http.StatusUnauthorized, nil, `{"message":"Bad credentials"}`), nil
		}
		return makeResp(http.StatusOK, rateHeaders("5000", "4999", resetUnix, "core"), `{"ok":true}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok-revoked", user: "alice"},
		{id: "t2", token: "tok-valid", user: "bob", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 4000, Reset: now.Add(30 * time.Minute)}}},
	})

	status, _, _, donor, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/user", nil)
	if err != nil || status != http.StatusOK || donor != "bob" {
		t.Fatalf("got status=%d donor=%q err=%v, want 200 bob", status, donor, err)
	}
	if _, ok := c.tokens.byID["t1"]; ok {
		t.Error("expected revoked token t1 to be removed from pool")
	}
}

func TestClientDoRetriesGraphQLRateLimited(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(15*time.Minute).Unix(), 10)

	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer tok1" {
			// GraphQL can return 200 with RATE_LIMITED even when remaining > 0 if query cost exceeds remaining.
			return makeResp(http.StatusOK, rateHeaders("5000", "3", resetUnix, "graphql"), `{"errors":[{"type":"RATE_LIMITED","message":"API rate limit exceeded"}]}`), nil
		}
		return makeResp(http.StatusOK, rateHeaders("5000", "4995", resetUnix, "graphql"), `{"data":{"viewer":{"login":"bob"}}}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice"},
		{id: "t2", token: "tok2", user: "bob", limits: map[string]limitCat{"graphql": {Limit: 5000, Remaining: 4000, Reset: now.Add(15 * time.Minute)}}},
	})

	status, _, body, donor, err := c.Do(context.Background(), http.MethodPost, "https://api.github.com/graphql", []byte(`{"query":"{ viewer { login } }"}`))
	if err != nil || status != http.StatusOK || donor != "bob" || !strings.Contains(string(body), `"viewer"`) {
		t.Fatalf("got status=%d donor=%q body=%q err=%v, want 200 bob", status, donor, body, err)
	}
}

func TestClientDoSecondaryRateLimitCoolsDownWithoutRetrying(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)

	var calls int
	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") == "Bearer tok1" {
			h := rateHeaders("5000", "4900", resetUnix, "core")
			h.Set("Retry-After", "45")
			return makeResp(http.StatusForbidden, h, `{"message":"You have exceeded a secondary rate limit"}`), nil
		}
		return makeResp(http.StatusOK, rateHeaders("5000", "4000", resetUnix, "core"), `{"ok":true}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice"},
		{id: "t2", token: "tok2", user: "bob", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 4000, Reset: now.Add(30 * time.Minute)}}},
	})

	// Secondary rate limit must NOT retry within the same request.
	status, _, _, donor, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/repos/hackclub/gh-proxy", nil)
	if err != nil || status != http.StatusForbidden || donor != "alice" || calls != 1 {
		t.Fatalf("got status=%d donor=%q calls=%d err=%v, want 403 alice calls=1", status, donor, calls, err)
	}

	// Subsequent requests must skip t1 until Retry-After (45s) elapses.
	for range 5 {
		status, _, _, donor, err = c.Do(context.Background(), http.MethodGet, "https://api.github.com/repos/hackclub/gh-proxy", nil)
		if err != nil || status != http.StatusOK || donor != "bob" {
			t.Fatalf("during cooldown got status=%d donor=%q err=%v, want 200 bob", status, donor, err)
		}
	}

	// After 46s, t1 becomes eligible again.
	now = now.Add(46 * time.Second)
	status, _, _, donor, err = c.Do(context.Background(), http.MethodGet, "https://api.github.com/repos/hackclub/gh-proxy", nil)
	if err != nil || status != http.StatusForbidden || donor != "alice" {
		t.Fatalf("after cooldown expected t1 to be eligible again, got status=%d donor=%q err=%v", status, donor, err)
	}
}

func TestClientDoClockSkewDoesNotRetrySameToken(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	// Reset timestamp is 2 seconds in the past (clock skew).
	pastReset := strconv.FormatInt(now.Add(-2*time.Second).Unix(), 10)

	var t1Calls int
	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer tok1" {
			t1Calls++
			return makeResp(http.StatusForbidden, rateHeaders("5000", "0", pastReset, "core"), `{"message":"rate limit exceeded"}`), nil
		}
		return makeResp(http.StatusOK, rateHeaders("5000", "4500", strconv.FormatInt(now.Add(time.Hour).Unix(), 10), "core"), `{}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice"},
		{id: "t2", token: "tok2", user: "bob", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 4000, Reset: now.Add(time.Hour)}}},
	})

	status, _, _, donor, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/zen", nil)
	if err != nil || status != http.StatusOK || donor != "bob" {
		t.Fatalf("got status=%d donor=%q err=%v, want 200 bob", status, donor, err)
	}
	if t1Calls != 1 {
		t.Errorf("t1 called %d times, want 1", t1Calls)
	}
}

func TestClientDoAllExhaustedReturnsPoolExhaustedErrorWithoutCallingGitHub(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	earlier := now.Add(5 * time.Minute)
	later := now.Add(25 * time.Minute)

	var calls int
	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		calls++
		return makeResp(http.StatusOK, nil, `{}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 0, Reset: later}}},
		{id: "t2", token: "tok2", user: "bob", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 0, Reset: earlier}}},
	})

	status, _, _, _, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/zen", nil)
	if status != 0 {
		t.Fatalf("status = %d, want 0", status)
	}
	var poolErr *PoolExhaustedError
	if !errors.As(err, &poolErr) {
		t.Fatalf("err = %v, want *PoolExhaustedError", err)
	}
	if !poolErr.Reset.Equal(earlier) || poolErr.Category != "core" {
		t.Errorf("poolErr = %+v, want reset=%v category=core", poolErr, earlier)
	}
	if calls != 0 {
		t.Errorf("made %d upstream calls when pool was already exhausted, want 0", calls)
	}
}

func TestClientDoResourceMismatchDoesNotPoisonCore(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)

	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "special") {
			return makeResp(http.StatusForbidden, rateHeaders("50", "0", resetUnix, "integration_manifest"), `{"message":"rate limit"}`), nil
		}
		return makeResp(http.StatusOK, rateHeaders("5000", "4999", resetUnix, "core"), `{}`), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice"},
	})

	// Request exhausts "integration_manifest", NOT "core".
	status, _, _, _, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/special", nil)
	if err != nil || status != http.StatusForbidden {
		t.Fatalf("special got status=%d err=%v, want 403", status, err)
	}

	// Core requests must still succeed using t1.
	status, _, _, donor, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/zen", nil)
	if err != nil || status != http.StatusOK || donor != "alice" {
		t.Fatalf("core got status=%d donor=%q err=%v, want 200 alice", status, donor, err)
	}
}

func TestClientDoConcurrentRace(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)

	snaps := make([]tokenSnapshot, 10)
	for i := range snaps {
		snaps[i] = tokenSnapshot{
			id:    fmt.Sprintf("t%d", i),
			token: fmt.Sprintf("tok%d", i),
			user:  fmt.Sprintf("u%d", i),
		}
	}

	var okCount atomic.Int64
	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		return makeResp(http.StatusOK, rateHeaders("5000", "4999", resetUnix, "core"), `{}`), nil
	}, snaps)

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				st, _, _, _, err := c.Do(context.Background(), http.MethodGet, "https://api.github.com/zen", nil)
				if err == nil && st == http.StatusOK {
					okCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 32*20 {
		t.Errorf("okCount = %d, want %d", okCount.Load(), 32*20)
	}
}

func gzipString(t *testing.T, s string) []byte {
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

func TestTransportEnablesHTTP2AndDisablesAutoDecompression(t *testing.T) {
	c := New(nil)
	if len(c.httpPool) != httpPoolSize {
		t.Fatalf("len(httpPool) = %d, want %d", len(c.httpPool), httpPoolSize)
	}
	var sharedCache tls.ClientSessionCache
	for i, hc := range c.httpPool {
		tr, ok := hc.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("pool[%d] transport = %T, want *http.Transport", i, hc.Transport)
		}
		if !tr.ForceAttemptHTTP2 {
			t.Errorf("pool[%d]: expected ForceAttemptHTTP2 to be true", i)
		}
		if !tr.DisableCompression {
			t.Errorf("pool[%d]: expected DisableCompression to be true", i)
		}
		if tr.TLSClientConfig == nil || tr.TLSClientConfig.MinVersion != tls.VersionTLS13 {
			t.Errorf("pool[%d]: expected TLS 1.3 MinVersion", i)
		}
		if tr.TLSClientConfig.ClientSessionCache == nil {
			t.Errorf("pool[%d]: expected shared ClientSessionCache", i)
		}
		if i == 0 {
			sharedCache = tr.TLSClientConfig.ClientSessionCache
		} else if tr.TLSClientConfig.ClientSessionCache != sharedCache {
			t.Errorf("pool[%d]: expected all transports to share one TLS session cache", i)
		}
	}

	// Verify round-robin distributes across every pooled client.
	seen := map[*http.Client]int{}
	for range httpPoolSize * 3 {
		seen[c.httpClient()]++
	}
	if len(seen) != httpPoolSize {
		t.Errorf("round-robin hit %d clients, want %d", len(seen), httpPoolSize)
	}
}

func TestClientWarmupHitsAllPooledTransports(t *testing.T) {
	var hits atomic.Int32
	c := New(nil)
	c.SetTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodHead || r.URL.Host != "api.github.com" {
			t.Errorf("unexpected warmup req: %s %s", r.Method, r.URL)
		}
		hits.Add(1)
		return makeResp(http.StatusOK, nil, ""), nil
	}))
	c.Warmup(context.Background())
	if got := hits.Load(); got != httpPoolSize {
		t.Errorf("warmup hits = %d, want %d", got, httpPoolSize)
	}
}

func TestClientDoWithOptionsGzipPassThroughAndGzippedErrorRetry(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)
	badCredsGZ := gzipString(t, `{"message":"Bad credentials"}`)
	okGZ := gzipString(t, `{"ok":true}`)

	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") == "Bearer tok-revoked" {
			h := http.Header{"Content-Encoding": {"gzip"}}
			return &http.Response{
				StatusCode: http.StatusForbidden,
				Header:     h,
				Body:       io.NopCloser(bytes.NewReader(badCredsGZ)),
			}, nil
		}
		h := rateHeaders("5000", "4999", resetUnix, "core")
		h.Set("Content-Encoding", "gzip")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(bytes.NewReader(okGZ)),
		}, nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok-revoked", user: "alice"},
		{id: "t2", token: "tok-good", user: "bob", limits: map[string]limitCat{"core": {Limit: 5000, Remaining: 4000, Reset: now.Add(30 * time.Minute)}}},
	})

	res, err := c.DoWithOptions(context.Background(), RequestOptions{
		Method: http.MethodGet,
		URL:    "https://api.github.com/repos/hackclub/gh-proxy",
	})
	if err != nil {
		t.Fatalf("DoWithOptions failed: %v", err)
	}
	if res.Status != http.StatusOK || res.Donor != "bob" || res.ContentEncoding != "gzip" {
		t.Fatalf("got status=%d donor=%q enc=%q, want 200 bob gzip", res.Status, res.Donor, res.ContentEncoding)
	}
	if !bytes.Equal(res.Body, okGZ) {
		t.Error("expected raw gzip bytes preserved for pass-through")
	}
}

func TestClientDoWithOptionsStreamingDecompressAndCapture(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)
	plain := `{"tree":[1,2,3,4,5]}`
	gzBody := gzipString(t, plain)

	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		h := rateHeaders("5000", "4999", resetUnix, "core")
		h.Set("Content-Encoding", "gzip")
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(bytes.NewReader(gzBody)),
		}, nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice"},
	})

	// Stream decompressed to a non-gzip client while capturing compact gzip bytes.
	var streamedOut bytes.Buffer
	res, err := c.DoWithOptions(context.Background(), RequestOptions{
		Method: http.MethodGet,
		URL:    "https://api.github.com/repos/hackclub/gh-proxy/git/trees/HEAD",
		StreamTo: func(status int, headers http.Header, donor string) (io.Writer, bool, int64) {
			return &streamedOut, true, 1024
		},
	})
	if err != nil {
		t.Fatalf("DoWithOptions stream failed: %v", err)
	}
	if !res.Streamed || res.Truncated || res.ReadErr != nil {
		t.Fatalf("res flags = streamed:%v truncated:%v readErr:%v", res.Streamed, res.Truncated, res.ReadErr)
	}
	if streamedOut.String() != plain {
		t.Errorf("streamedOut = %q, want %q", streamedOut.String(), plain)
	}
	if !bytes.Equal(res.Body, gzBody) || res.ContentEncoding != "gzip" {
		t.Error("expected captured Body to keep raw gzip bytes")
	}

	// Verify maxCapture truncation stops buffering without aborting stream.
	streamedOut.Reset()
	res, err = c.DoWithOptions(context.Background(), RequestOptions{
		Method: http.MethodGet,
		URL:    "https://api.github.com/repos/hackclub/gh-proxy/git/trees/HEAD",
		StreamTo: func(status int, headers http.Header, donor string) (io.Writer, bool, int64) {
			return &streamedOut, true, 4 // smaller than gzBody
		},
	})
	if err != nil {
		t.Fatalf("truncated stream failed: %v", err)
	}
	if !res.Streamed || !res.Truncated || len(res.Body) != 0 {
		t.Fatalf("expected Streamed=true Truncated=true Body=empty, got %+v", res)
	}
	if streamedOut.String() != plain {
		t.Errorf("truncated stream still must deliver full body to client, got %q", streamedOut.String())
	}
}

func TestClientDoWithOptionsIfNoneMatch304SkipsStream(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	resetUnix := strconv.FormatInt(now.Add(30*time.Minute).Unix(), 10)
	var gotINM string

	c := newTestClient(&now, func(r *http.Request) (*http.Response, error) {
		gotINM = r.Header.Get("If-None-Match")
		return makeResp(http.StatusNotModified, rateHeaders("5000", "4999", resetUnix, "core"), ""), nil
	}, []tokenSnapshot{
		{id: "t1", token: "tok1", user: "alice"},
	})

	streamCalled := false
	res, err := c.DoWithOptions(context.Background(), RequestOptions{
		Method:      http.MethodGet,
		URL:         "https://api.github.com/repos/hackclub/gh-proxy",
		IfNoneMatch: `"etag-abc"`,
		StreamTo: func(status int, headers http.Header, donor string) (io.Writer, bool, int64) {
			streamCalled = true
			return io.Discard, false, 1024
		},
	})
	if err != nil {
		t.Fatalf("DoWithOptions failed: %v", err)
	}
	if gotINM != `"etag-abc"` {
		t.Errorf("If-None-Match = %q, want %q", gotINM, `"etag-abc"`)
	}
	if res.Status != http.StatusNotModified || streamCalled {
		t.Errorf("status=%d streamCalled=%v, want 304 false", res.Status, streamCalled)
	}
}

func TestParseGitHubURLValidation(t *testing.T) {
	bad := []string{
		"http://api.github.com/zen",
		"https://evil.example.com/zen",
		"https://user@api.github.com/zen",
		"https://api.github.com/repos/a/b/../../admin",
	}
	for _, u := range bad {
		if _, err := parseGitHubURL(u); err == nil {
			t.Errorf("parseGitHubURL(%q) unexpectedly succeeded", u)
		}
	}

	got, err := parseGitHubURL("https://api.github.com/repos/hackclub/gh-proxy/git/trees/HEAD?recursive=1")
	if err != nil {
		t.Fatalf("valid URL failed: %v", err)
	}
	if got.Path != "/repos/hackclub/gh-proxy/git/trees/HEAD" || got.RawQuery != "recursive=1" {
		t.Errorf("got = %+v", got)
	}
}
