package cache

import (
	"container/list"
	"net/http"
	"sync"
	"time"
)

// emptyBodyHash avoids running SHA-256 on every GET/HEAD request with no body.
var emptyBodyHash = hash(nil)

// LookupState classifies how fresh a MemoryCache lookup result is.
type LookupState int

const (
	// LookupMiss means no entry exists (or it has aged past ETag retention).
	LookupMiss LookupState = iota
	// LookupFresh means the entry is within maxAge and ready to serve.
	LookupFresh
	// LookupStale means the entry is past maxAge but within staleWhileRevalidate.
	LookupStale
	// LookupExpiredWithETag means the entry is too stale to serve directly,
	// but still has an ETag for conditional If-None-Match revalidation.
	LookupExpiredWithETag
)

// Entry is an immutable snapshot of a cached upstream response.
type Entry struct {
	Status          int
	Headers         http.Header
	Body            []byte
	ContentEncoding string // "" or "gzip"
	ETag            string
	CreatedAt       time.Time
	ExpiresAt       time.Time
}

type memItem struct {
	key        string
	entry      Entry
	staleUntil time.Time
	retainTilt time.Time
	sizeBytes  int64
}

// MemoryCache is a byte-budgeted LRU + TTL cache that keeps headers parsed,
// stores compressed response bytes as received, and retains expired entries
// with ETags for conditional revalidation and stale-while-revalidate.
type MemoryCache struct {
	mu                   sync.Mutex
	maxAge               time.Duration
	staleWhileRevalidate time.Duration
	etagRetention        time.Duration
	maxBytes             int64
	usedBytes            int64
	lru                  *list.List
	items                map[string]*list.Element
	now                  func() time.Time
}

// NewMemory creates an in-memory cache. maxAgeSeconds <= 0 disables expiry;
// maxSizeMB <= 0 disables the byte budget; swrSeconds <= 0 disables
// stale-while-revalidate while keeping ETag retention for conditional 304s.
func NewMemory(maxAgeSeconds, maxSizeMB, swrSeconds int64) *MemoryCache {
	maxAge := time.Duration(maxAgeSeconds) * time.Second
	swr := time.Duration(swrSeconds) * time.Second
	if swr < 0 {
		swr = 0
	}
	// Keep expired ETag entries long enough to turn repeat fetches into fast
	// zero-quota 304s, bounded so idle entries don't sit around forever.
	retain := max(maxAge*2, 10*time.Minute)
	if retain < swr {
		retain = swr
	}
	if retain > 30*time.Minute {
		retain = 30 * time.Minute
	}
	return &MemoryCache{
		maxAge:               maxAge,
		staleWhileRevalidate: swr,
		etagRetention:        retain,
		maxBytes:             maxSizeMB * 1024 * 1024,
		lru:                  list.New(),
		items:                make(map[string]*list.Element),
		now:                  time.Now,
	}
}

// Key builds the canonical cache key for a request.
func Key(method, url string, body []byte) string {
	h := emptyBodyHash
	if len(body) > 0 {
		h = hash(body)
	}
	return method + "\x00" + url + "\x00" + h
}

// Lookup finds an entry by canonical key and classifies its freshness.
func (m *MemoryCache) Lookup(key string) (Entry, LookupState) {
	m.mu.Lock()
	defer m.mu.Unlock()

	el, ok := m.items[key]
	if !ok {
		return Entry{}, LookupMiss
	}
	it := el.Value.(*memItem)
	now := m.now()

	if it.entry.ExpiresAt.IsZero() || now.Before(it.entry.ExpiresAt) {
		m.lru.MoveToFront(el)
		return it.entry, LookupFresh
	}
	if !it.staleUntil.IsZero() && now.Before(it.staleUntil) {
		m.lru.MoveToFront(el)
		return it.entry, LookupStale
	}
	if it.entry.ETag != "" && !it.retainTilt.IsZero() && now.Before(it.retainTilt) {
		m.lru.MoveToFront(el)
		return it.entry, LookupExpiredWithETag
	}

	m.removeElement(el)
	return Entry{}, LookupMiss
}

// Put inserts or updates a cached response under key, copying body so callers
// may safely mutate their slice afterward. Oversized entries are ignored
// without evicting existing entries.
func (m *MemoryCache) Put(key string, status int, headers http.Header, body []byte, contentEncoding string) {
	bodyCopy := make([]byte, len(body))
	copy(bodyCopy, body)
	m.putInternal(key, status, headers, bodyCopy, contentEncoding, m.maxAge, m.staleWhileRevalidate, m.etagRetention)
}

// PutOwned stores body without copying; callers must not mutate body afterward.
func (m *MemoryCache) PutOwned(key string, status int, headers http.Header, body []byte, contentEncoding string) {
	m.putInternal(key, status, headers, body, contentEncoding, m.maxAge, m.staleWhileRevalidate, m.etagRetention)
}

// PutOwnedWithTTL stores body without copying under an explicit TTL with no
// stale-while-revalidate or ETag retention (used for short-TTL negative caches
// such as 404/301).
func (m *MemoryCache) PutOwnedWithTTL(key string, status int, headers http.Header, body []byte, contentEncoding string, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	m.putInternal(key, status, headers, body, contentEncoding, ttl, 0, 0)
}

func (m *MemoryCache) putInternal(key string, status int, headers http.Header, body []byte, contentEncoding string, ttl, swr, etagRetain time.Duration) {
	now := m.now()
	hdrCopy := headers.Clone()

	entry := Entry{
		Status:          status,
		Headers:         hdrCopy,
		Body:            body,
		ContentEncoding: contentEncoding,
		ETag:            hdrCopy.Get("ETag"),
		CreatedAt:       now,
	}
	size := estimateItemBytes(key, entry)

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.maxBytes > 0 && size > m.maxBytes {
		return
	}

	var staleUntil, retainUntil time.Time
	if ttl > 0 {
		entry.ExpiresAt = now.Add(ttl)
		staleUntil = entry.ExpiresAt.Add(swr)
		retainUntil = entry.ExpiresAt.Add(etagRetain)
	}

	if el, ok := m.items[key]; ok {
		it := el.Value.(*memItem)
		m.usedBytes -= it.sizeBytes
		it.entry = entry
		it.staleUntil = staleUntil
		it.retainTilt = retainUntil
		it.sizeBytes = size
		m.usedBytes += size
		m.lru.MoveToFront(el)
	} else {
		it := &memItem{
			key:        key,
			entry:      entry,
			staleUntil: staleUntil,
			retainTilt: retainUntil,
			sizeBytes:  size,
		}
		el := m.lru.PushFront(it)
		m.items[key] = el
		m.usedBytes += size
	}

	m.evictLocked()
}

// Refresh extends the TTL of an existing entry after a 304 Not Modified and
// merges refreshed response headers while keeping the cached status and body.
func (m *MemoryCache) Refresh(key string, freshHeaders http.Header) (Entry, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	el, ok := m.items[key]
	if !ok {
		return Entry{}, false
	}
	it := el.Value.(*memItem)
	now := m.now()

	merged := it.entry.Headers.Clone()
	for k, vals := range freshHeaders {
		// Preserve payload metadata from the cached 200 response; update
		// rate-limit, ETag, Cache-Control, Date, etc. from the 304.
		switch http.CanonicalHeaderKey(k) {
		case "Content-Type", "Content-Encoding", "Content-Length":
			continue
		}
		merged[k] = append([]string(nil), vals...)
	}

	m.usedBytes -= it.sizeBytes
	it.entry.Headers = merged
	if etag := merged.Get("ETag"); etag != "" {
		it.entry.ETag = etag
	}
	it.entry.CreatedAt = now
	if m.maxAge > 0 {
		it.entry.ExpiresAt = now.Add(m.maxAge)
		it.staleUntil = it.entry.ExpiresAt.Add(m.staleWhileRevalidate)
		it.retainTilt = it.entry.ExpiresAt.Add(m.etagRetention)
	}
	it.sizeBytes = estimateItemBytes(key, it.entry)
	m.usedBytes += it.sizeBytes
	m.lru.MoveToFront(el)
	m.evictLocked()
	return it.entry, true
}

// Cleanup drops entries that are past both SWR and ETag retention.
func (m *MemoryCache) Cleanup() int {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	removed := 0
	for el := m.lru.Back(); el != nil; {
		prev := el.Prev()
		it := el.Value.(*memItem)
		if it.entry.ExpiresAt.IsZero() {
			el = prev
			continue
		}
		keepUntil := it.entry.ExpiresAt
		if it.staleUntil.After(keepUntil) {
			keepUntil = it.staleUntil
		}
		if it.entry.ETag != "" && it.retainTilt.After(keepUntil) {
			keepUntil = it.retainTilt
		}
		if !now.Before(keepUntil) {
			m.removeElement(el)
			removed++
		}
		el = prev
	}
	return removed
}

// MaxBytes returns the configured byte budget (0 if unbounded).
func (m *MemoryCache) MaxBytes() int64 {
	return m.maxBytes
}

func (m *MemoryCache) evictLocked() {
	if m.maxBytes <= 0 {
		return
	}
	for m.usedBytes > m.maxBytes {
		tail := m.lru.Back()
		if tail == nil {
			break
		}
		m.removeElement(tail)
	}
}

func (m *MemoryCache) removeElement(el *list.Element) {
	it := el.Value.(*memItem)
	delete(m.items, it.key)
	m.lru.Remove(el)
	m.usedBytes -= it.sizeBytes
}

func estimateItemBytes(key string, e Entry) int64 {
	var n int64 = 128 + int64(len(key)) + int64(len(e.Body)) + int64(len(e.ETag)) + int64(len(e.ContentEncoding))
	for k, vals := range e.Headers {
		n += int64(len(k)) + 16
		for _, v := range vals {
			n += int64(len(v)) + 16
		}
	}
	return n
}
