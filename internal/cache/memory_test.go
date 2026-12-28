package cache

import (
	"bytes"
	"net/http"
	"testing"
	"time"
)

func TestMemoryCacheFreshStaleETagLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	m := NewMemory(60, 10, 30)
	m.now = func() time.Time { return now }

	key := Key(http.MethodGet, "https://api.github.com/repos/hackclub/gh-proxy", nil)
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")
	hdr.Set("Content-Encoding", "gzip")
	hdr.Set("ETag", `"abc123"`)
	m.Put(key, http.StatusOK, hdr, []byte("compressed-bytes"), "gzip")

	// Fresh within 60s maxAge.
	now = now.Add(30 * time.Second)
	e, state := m.Lookup(key)
	if state != LookupFresh || e.Status != http.StatusOK || string(e.Body) != "compressed-bytes" || e.ContentEncoding != "gzip" {
		t.Fatalf("fresh lookup = (%+v, %v)", e, state)
	}

	// Past 60s maxAge, within 30s SWR -> LookupStale.
	now = now.Add(45 * time.Second) // t+75s
	e, state = m.Lookup(key)
	if state != LookupStale || e.ETag != `"abc123"` {
		t.Fatalf("stale lookup = (%+v, %v), want LookupStale", e, state)
	}

	// Past SWR (t+95s), still within ETag retention -> LookupExpiredWithETag.
	now = now.Add(20 * time.Second)
	e, state = m.Lookup(key)
	if state != LookupExpiredWithETag || e.ETag != `"abc123"` {
		t.Fatalf("etag lookup = (%+v, %v), want LookupExpiredWithETag", e, state)
	}

	// Refresh via 304 extends TTL and preserves payload metadata while updating headers.
	refreshHdr := http.Header{}
	refreshHdr.Set("ETag", `"def456"`)
	refreshHdr.Set("X-RateLimit-Remaining", "4999")
	refreshHdr.Set("Content-Type", "text/plain") // must not overwrite cached payload Content-Type
	refreshed, ok := m.Refresh(key, refreshHdr)
	if !ok {
		t.Fatal("Refresh returned false")
	}
	if refreshed.Headers.Get("Content-Type") != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", refreshed.Headers.Get("Content-Type"))
	}
	if refreshed.Headers.Get("X-RateLimit-Remaining") != "4999" || refreshed.ETag != `"def456"` {
		t.Errorf("refreshed headers/etag = %+v / %q", refreshed.Headers, refreshed.ETag)
	}
	if _, state := m.Lookup(key); state != LookupFresh {
		t.Fatalf("after refresh state = %v, want LookupFresh", state)
	}

	// Past ETag retention -> LookupMiss and Cleanup removes it.
	now = now.Add(time.Hour)
	if removed := m.Cleanup(); removed != 1 {
		t.Errorf("Cleanup removed %d, want 1", removed)
	}
	if _, state := m.Lookup(key); state != LookupMiss {
		t.Fatalf("after cleanup state = %v, want LookupMiss", state)
	}
}

func TestMemoryCacheLRUEvictionAndOversizedSkip(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	m := NewMemory(300, 1, 0) // 1 MiB budget
	m.now = func() time.Time { return now }

	chunk := bytes.Repeat([]byte("a"), 400*1024)
	k1 := Key("GET", "/1", nil)
	k2 := Key("GET", "/2", nil)
	k3 := Key("GET", "/3", nil)
	m.Put(k1, 200, http.Header{}, chunk, "")
	m.Put(k2, 200, http.Header{}, chunk, "")

	// Touch k1 so k2 becomes least-recently used.
	if _, st := m.Lookup(k1); st != LookupFresh {
		t.Fatalf("k1 state = %v, want LookupFresh", st)
	}

	// Inserting k3 (400KB) exceeds 1 MiB -> k2 must be evicted, k1 and k3 retained.
	m.Put(k3, 200, http.Header{}, chunk, "")
	if _, st := m.Lookup(k2); st != LookupMiss {
		t.Errorf("k2 state = %v, want LookupMiss (evicted)", st)
	}
	if _, st := m.Lookup(k1); st != LookupFresh {
		t.Errorf("k1 state = %v, want LookupFresh", st)
	}
	if _, st := m.Lookup(k3); st != LookupFresh {
		t.Errorf("k3 state = %v, want LookupFresh", st)
	}

	// Oversized entry (>1 MiB) must be ignored without evicting k1 or k3.
	m.Put(Key("GET", "/huge", nil), 200, http.Header{}, bytes.Repeat([]byte("z"), 1024*1024), "")
	if _, st := m.Lookup(k1); st != LookupFresh {
		t.Errorf("oversized entry evicted k1")
	}
	if _, st := m.Lookup(k3); st != LookupFresh {
		t.Errorf("oversized entry evicted k3")
	}
}

func TestMemoryCacheKeyDifferentiatesRequests(t *testing.T) {
	if Key("GET", "/a", nil) != Key("GET", "/a", []byte{}) {
		t.Error("nil and empty body should share cache key")
	}
	if Key("GET", "/a", nil) == Key("HEAD", "/a", nil) {
		t.Error("different methods must not share cache key")
	}
	if Key("POST", "/graphql", []byte(`{"query":"{a}"}`)) == Key("POST", "/graphql", []byte(`{"query":"{b}"}`)) {
		t.Error("different GraphQL bodies must not share cache key")
	}
}

func TestMemoryCachePutOwnedWithTTLExpiresWithoutSWR(t *testing.T) {
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	// Even with maxAge=0 (unbounded normal entries), explicit TTL entries must expire.
	m := NewMemory(0, 10, 60)
	m.now = func() time.Time { return now }

	key := Key("GET", "/missing", nil)
	hdr := http.Header{}
	hdr.Set("ETag", `"neg-etag"`)
	m.PutOwnedWithTTL(key, http.StatusNotFound, hdr, []byte(`{"message":"Not Found"}`), "", 30*time.Second)

	if e, st := m.Lookup(key); st != LookupFresh || e.Status != http.StatusNotFound {
		t.Fatalf("within TTL got (%+v, %v), want 404 LookupFresh", e, st)
	}

	// Past 30s: must expire immediately with no SWR and no ETag retention.
	now = now.Add(31 * time.Second)
	if _, st := m.Lookup(key); st != LookupMiss {
		t.Fatalf("after negative TTL got state %v, want LookupMiss", st)
	}
}
