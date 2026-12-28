package github

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
)

var (
	errNoTokens      = errors.New("no donated tokens")
	errPoolExhausted = errors.New("all donated tokens are rate limited")
)

// PoolExhaustedError is returned when every active donated token is known to
// be exhausted or cooling down for the requested category, avoiding unnecessary
// upstream calls to GitHub.
type PoolExhaustedError struct {
	Category string
	Reset    time.Time
}

func (e *PoolExhaustedError) Error() string {
	if e.Reset.IsZero() {
		return fmt.Sprintf("all donated tokens are rate limited for %s", e.Category)
	}
	return fmt.Sprintf("all donated tokens are rate limited for %s until %s", e.Category, e.Reset.UTC().Format(time.RFC3339))
}

type tokenSelection struct {
	id    string
	token string
	user  string
}

type tokenSnapshot struct {
	id     string
	token  string
	user   string
	limits map[string]limitCat
}

type tokenEntry struct {
	id          string
	token       string
	user        string
	inFlight    int
	inFlightCat map[string]int
	limits      map[string]limitCat
	cooldown    map[string]time.Time
}

// tokenPool holds active donated tokens and their rate-limit state in memory
// so the hot path does not query Postgres on every cache miss. It is synced
// periodically from Postgres and updated immediately from response headers.
type tokenPool struct {
	mu     sync.Mutex
	tokens []*tokenEntry
	byID   map[string]*tokenEntry
	loaded bool
	now    func() time.Time
}

func newTokenPool() *tokenPool {
	return &tokenPool{
		byID: make(map[string]*tokenEntry),
		now:  time.Now,
	}
}

func (p *tokenPool) isLoaded() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.loaded
}

// applySnapshot merges active tokens and rate limits from Postgres into the
// pool, keeping in-flight counts, active cooldowns, and fresher local samples.
func (p *tokenPool) applySnapshot(rows []tokenSnapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()

	now := p.now()
	nextByID := make(map[string]*tokenEntry, len(rows))
	nextTokens := make([]*tokenEntry, 0, len(rows))

	for _, r := range rows {
		if existing, ok := p.byID[r.id]; ok {
			existing.user = r.user
			if existing.token != r.token {
				// Donor re-authenticated with a new token: discard old cooldowns/limits.
				existing.token = r.token
				existing.cooldown = make(map[string]time.Time)
				existing.limits = make(map[string]limitCat, len(r.limits))
				for cat, lim := range r.limits {
					if lim.Reset.After(now) {
						existing.limits[cat] = lim
					}
				}
			} else {
				for cat, cd := range existing.cooldown {
					if !cd.After(now) {
						delete(existing.cooldown, cat)
					}
				}
				for cat, lim := range existing.limits {
					if !lim.Reset.After(now) {
						delete(existing.limits, cat)
					}
				}
				for cat, lim := range r.limits {
					if !lim.Reset.After(now) {
						continue
					}
					if cur, ok := existing.limits[cat]; !ok || newerRate(lim, cur) {
						existing.limits[cat] = lim
					}
				}
			}
			nextByID[r.id] = existing
			nextTokens = append(nextTokens, existing)
			continue
		}

		e := &tokenEntry{
			id:          r.id,
			token:       r.token,
			user:        r.user,
			inFlightCat: make(map[string]int),
			limits:      make(map[string]limitCat, len(r.limits)),
			cooldown:    make(map[string]time.Time),
		}
		for cat, lim := range r.limits {
			if lim.Reset.After(now) {
				e.limits[cat] = lim
			}
		}
		nextByID[r.id] = e
		nextTokens = append(nextTokens, e)
	}

	p.byID = nextByID
	p.tokens = nextTokens
	p.loaded = true
}

// pick selects an eligible token for cat using Power-of-Two-Choices over all
// non-exhausted, non-cooling-down tokens not in skip. It increments in-flight
// counters and returns a release func that must be called when the request ends.
func (p *tokenPool) pick(cat string, skip map[string]struct{}) (sel tokenSelection, release func(), earliestReset time.Time, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if len(p.tokens) == 0 {
		return tokenSelection{}, nil, time.Time{}, errNoTokens
	}

	now := p.now()
	var c1, c2 *tokenEntry
	eligible := 0

	for _, e := range p.tokens {
		if _, skipped := skip[e.id]; skipped {
			continue
		}
		if until, blocked := e.blockedUntil(cat, now); blocked {
			if !until.IsZero() && (earliestReset.IsZero() || until.Before(earliestReset)) {
				earliestReset = until
			}
			continue
		}
		eligible++
		switch {
		case eligible == 1:
			c1 = e
		case eligible == 2:
			c2 = e
		default:
			// Reservoir sampling (k=2): uniform pair without allocations.
			j := rand.IntN(eligible)
			if j == 0 {
				c1 = e
			} else if j == 1 {
				c2 = e
			}
		}
	}

	if eligible == 0 {
		return tokenSelection{}, nil, earliestReset, errPoolExhausted
	}

	chosen := c1
	if c2 != nil {
		s1 := c1.score(cat, now)
		s2 := c2.score(cat, now)
		if s2 > s1 || (s2 == s1 && rand.IntN(2) == 0) {
			chosen = c2
		}
	}

	chosen.inFlight++
	chosen.inFlightCat[cat]++
	sel = tokenSelection{id: chosen.id, token: chosen.token, user: chosen.user}

	released := false
	release = func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if released {
			return
		}
		released = true
		if chosen.inFlight > 0 {
			chosen.inFlight--
		}
		if n := chosen.inFlightCat[cat]; n > 1 {
			chosen.inFlightCat[cat] = n - 1
		} else {
			delete(chosen.inFlightCat, cat)
		}
	}
	return sel, release, time.Time{}, nil
}

func (e *tokenEntry) blockedUntil(cat string, now time.Time) (time.Time, bool) {
	var until time.Time
	blocked := false

	if cd, ok := e.cooldown[cat]; ok && cd.After(now) {
		until = cd
		blocked = true
	}
	if lim, ok := e.limits[cat]; ok && lim.Reset.After(now) {
		if lim.Remaining-e.inFlightCat[cat] <= 0 {
			if !blocked || lim.Reset.After(until) {
				until = lim.Reset
			}
			blocked = true
		}
	}
	return until, blocked
}

// score prefers tokens with more remaining quota and fewer concurrent requests.
// Unused tokens and tokens whose window has reset score as full (1.0).
func (e *tokenEntry) score(cat string, now time.Time) float64 {
	ratio := 1.0
	if lim, ok := e.limits[cat]; ok && lim.Reset.After(now) && lim.Limit > 0 {
		rem := lim.Remaining - e.inFlightCat[cat]
		if rem < 0 {
			rem = 0
		}
		ratio = float64(rem) / float64(lim.Limit)
	}
	return ratio / float64(1+e.inFlight)
}

func (p *tokenPool) recordLimit(tokenID, category string, sample limitCat) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byID[tokenID]
	if !ok {
		return
	}
	if cur, exists := e.limits[category]; !exists || newerRate(sample, cur) {
		e.limits[category] = sample
	}
}

func (p *tokenPool) setCooldown(tokenID, category string, until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byID[tokenID]
	if !ok {
		return
	}
	if cur, exists := e.cooldown[category]; !exists || until.After(cur) {
		e.cooldown[category] = until
	}
}

func (p *tokenPool) remove(tokenID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.byID[tokenID]; !ok {
		return
	}
	delete(p.byID, tokenID)
	for i, e := range p.tokens {
		if e.id == tokenID {
			last := len(p.tokens) - 1
			p.tokens[i] = p.tokens[last]
			p.tokens[last] = nil
			p.tokens = p.tokens[:last]
			return
		}
	}
}
