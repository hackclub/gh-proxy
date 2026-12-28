package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"

	"gh-proxy/internal/cache"
	"gh-proxy/internal/config"
	gh "gh-proxy/internal/github"
)

type Server struct {
	Router *mux.Router
	pool   *pgxpool.Pool
	cfg    config.Config
	cache  *cache.MemoryCache
	gh     *gh.Client
	u      upgrader
	// metrics
	totalReq  atomic.Int64
	cacheHits atomic.Int64
	hub       *wsHub
	tmpl      *template.Template
	// rate limiting & request coalescing
	ratelimit    *rateLimiter
	apiKeys      *apiKeyCache
	sf           singleflight.Group
	revalidating singleflight.Group
	// cached homepage stats (30s TTL)
	indexMu      sync.RWMutex
	indexData    map[string]any
	indexExpires time.Time
	indexSF      singleflight.Group
	// buffered request logs and usage counters
	usage     *statsWriter
	stopUsage context.CancelFunc
}

func New(pool *pgxpool.Pool, cfg config.Config) *Server {
	s := &Server{
		pool:      pool,
		cfg:       cfg,
		cache:     cache.NewMemory(cfg.MaxCacheTime.Duration(), cfg.MaxCacheSizeMB, cfg.CacheStaleWhileReval.Duration()),
		gh:        gh.New(pool),
		hub:       newWSHub(),
		ratelimit: newRateLimiter(),
		apiKeys:   newAPIKeyCache(apiKeyCacheTTL),
		usage:     newStatsWriter(pool),
	}
	var usageCtx context.Context
	usageCtx, s.stopUsage = context.WithCancel(context.Background())
	go s.usage.run(usageCtx, time.Second)
	go s.gh.RunRateWriter(usageCtx, time.Second)
	go s.gh.RunTokenSync(usageCtx, 10*time.Second)
	go s.gh.Warmup(usageCtx)
	go s.broadcastStatsLoop(usageCtx, time.Second)
	s.u = upgrader{Upgrader: websocket.Upgrader{CheckOrigin: s.checkWebsocketOrigin}}
	s.tmpl = template.Must(template.ParseFS(templatesFS, "templates/*.html"))
	go s.hub.run()
	go s.cacheJanitor(usageCtx)

	s.Router = s.routes()
	return s
}

// Close stops background writers and flushes buffered request stats and rate
// limits. Call it after the HTTP server has stopped accepting requests.
func (s *Server) Close(ctx context.Context) error {
	s.stopUsage()
	return errors.Join(s.usage.flush(ctx), s.gh.FlushRates(ctx))
}

// routes builds the HTTP router. Kept separate from New so it can be
// exercised without a database.
func (s *Server) routes() *mux.Router {
	r := mux.NewRouter()
	r.Use(s.requestLogger)
	r.Use(s.rateLimitPolicyHeader)
	r.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}).Methods("GET")
	assets, err := fs.Sub(assetsFS, "assets")
	if err != nil {
		panic(err)
	}
	assetHandler := http.StripPrefix("/assets/", http.FileServer(http.FS(assets)))
	r.PathPrefix("/assets/").HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "public, max-age=300, stale-while-revalidate=600")
		assetHandler.ServeHTTP(w, r)
	}).Methods("GET", "HEAD")
	r.HandleFunc("/", s.handleIndex).Methods("GET", "HEAD")
	r.HandleFunc("/docs", s.handleDocs).Methods("GET", "HEAD")
	r.HandleFunc("/openapi.json", s.handleOpenAPI).Methods("GET", "HEAD")
	r.HandleFunc("/llms.txt", s.handleLLMsTxt).Methods("GET", "HEAD")
	r.HandleFunc("/robots.txt", s.handleRobotsTxt).Methods("GET", "HEAD")
	r.HandleFunc("/sitemap.xml", s.handleSitemap).Methods("GET", "HEAD")
	r.HandleFunc("/auth/github/login", s.handleGitHubLogin).Methods("GET")
	// support POST /auth/github to mimic provided form
	r.HandleFunc("/auth/github", s.handleGitHubLogin).Methods("POST")
	r.HandleFunc("/auth/github/callback", s.handleGitHubCallback).Methods("GET")

	ar := r.PathPrefix("/admin").Subrouter()
	ar.Use(s.basicAuth)
	ar.HandleFunc("", s.handleAdmin).Methods("GET")
	ar.HandleFunc("/ws", s.handleAdminWS)
	ar.HandleFunc("/apikeys", s.handleAPIKeys).Methods("POST")
	ar.HandleFunc("/apikeys/{id}/disable", s.handleDisableAPIKey).Methods("POST")
	ar.HandleFunc("/keys.json", s.handleAdminKeysJSON).Methods("GET")
	ar.HandleFunc("/keys_usage.json", s.handleAdminKeysUsageJSON).Methods("GET")
	ar.HandleFunc("/recent.json", s.handleAdminRecentJSON).Methods("GET")

	r.HandleFunc("/gh/{rest:.*}", s.handleProxyREST)
	r.HandleFunc("/gh/graphql", s.handleProxyGraphQL)

	// Unknown paths and wrong methods still get an actionable, machine
	// readable body instead of Go's bare "404 page not found".
	r.NotFoundHandler = s.wrapMiddleware(http.HandlerFunc(s.handleNotFound))
	r.MethodNotAllowedHandler = s.wrapMiddleware(http.HandlerFunc(s.handleMethodNotAllowed))

	return r
}

// wrapMiddleware applies the router-level middleware to handlers gorilla/mux
// invokes outside the normal match path (NotFound / MethodNotAllowed).
func (s *Server) wrapMiddleware(h http.Handler) http.Handler {
	return s.requestLogger(s.rateLimitPolicyHeader(h))
}

func (s *Server) cacheJanitor(ctx context.Context) {
	t := time.NewTicker(1 * time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.cache != nil {
				s.cache.Cleanup()
			}
		}
	}
}

func (s *Server) basicAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok ||
			subtle.ConstantTimeCompare([]byte(user), []byte(s.cfg.AdminUser)) != 1 ||
			subtle.ConstantTimeCompare([]byte(pass), []byte(s.cfg.AdminPass)) != 1 {
			w.Header().Set("WWW-Authenticate", "Basic realm=Restricted")
			if wantsJSON(r) {
				s.jsonError(w, "UNAUTHORIZED", "Admin authentication required", "Send HTTP Basic credentials for the admin user", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("Unauthorized"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

const indexStatsCacheTTL = 30 * time.Second

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	data := s.loadIndexStats(r.Context())
	w.Header().Set("Cache-Control", "public, max-age=30, stale-while-revalidate=60")
	s.render(w, "index.html", data)
}

func (s *Server) loadIndexStats(ctx context.Context) map[string]any {
	s.indexMu.RLock()
	if s.indexData != nil && time.Now().Before(s.indexExpires) {
		cached := s.indexData
		s.indexMu.RUnlock()
		return cached
	}
	s.indexMu.RUnlock()

	v, _, _ := s.indexSF.Do("index", func() (any, error) {
		var donors int
		var totalRequests, requests7Days, requests24Hours, latencyUs24Hours, latencySamples24Hours int64
		var lastUser, lastURL, lastAgo string
		var lastAt *time.Time
		statsTrackingStartedAt := time.Now()
		qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		_ = s.pool.QueryRow(qctx, `SELECT COUNT(*) FROM donated_tokens WHERE revoked=false`).Scan(&donors)
		_ = s.pool.QueryRow(qctx, `SELECT github_user, created_at FROM donated_tokens WHERE revoked=false ORDER BY created_at DESC LIMIT 1`).Scan(&lastUser, &lastAt)
		_ = s.pool.QueryRow(qctx, `
			SELECT
				COALESCE((SELECT total_requests FROM system_stats WHERE id = 1), 0),
				COALESCE(SUM(requests) FILTER (WHERE hour >= date_trunc('hour', now()) - interval '167 hours'), 0),
				COALESCE(SUM(requests) FILTER (WHERE hour >= date_trunc('hour', now()) - interval '23 hours'), 0),
				COALESCE(SUM(latency_us_sum) FILTER (WHERE hour >= date_trunc('hour', now()) - interval '23 hours'), 0),
				COALESCE(SUM(latency_samples) FILTER (WHERE hour >= date_trunc('hour', now()) - interval '23 hours'), 0),
				COALESCE((SELECT stats_tracking_started_at FROM system_stats WHERE id = 1), now())
			FROM request_stats_hourly
		`).Scan(&totalRequests, &requests7Days, &requests24Hours, &latencyUs24Hours, &latencySamples24Hours, &statsTrackingStartedAt)
		if lastUser != "" {
			lastURL = "https://github.com/" + lastUser
		}
		if lastAt != nil {
			lastAgo = humanizeDuration(time.Since(*lastAt))
		}
		requests7DaysLabel := "since tracking began"
		if time.Since(statsTrackingStartedAt) >= 7*24*time.Hour {
			requests7DaysLabel = "in the past 7 days"
		}
		requests24HoursLabel := "since tracking began"
		if time.Since(statsTrackingStartedAt) >= 24*time.Hour {
			requests24HoursLabel = "in the past 24 hours"
		}
		data := map[string]any{
			"Donors":               donors,
			"LastUser":             lastUser,
			"LastURL":              lastURL,
			"LastAgo":              lastAgo,
			"TotalRequests":        formatNumber(totalRequests),
			"Requests7Days":        formatNumber(requests7Days),
			"Requests7DaysLabel":   requests7DaysLabel,
			"Requests24Hours":      formatNumber(requests24Hours),
			"Requests24HoursLabel": requests24HoursLabel,
			"AvgLatency":           formatLatency(latencyUs24Hours, latencySamples24Hours),
		}
		s.indexMu.Lock()
		s.indexData = data
		s.indexExpires = time.Now().Add(indexStatsCacheTTL)
		s.indexMu.Unlock()
		return data, nil
	})
	return v.(map[string]any)
}

func (s *Server) handleDocs(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=300")
	data := map[string]any{
		"BaseURL": s.cfg.BaseURL,
	}
	s.render(w, "docs.html", data)
}

func (s *Server) handleOpenAPI(w http.ResponseWriter, r *http.Request) {
	data, err := fs.ReadFile(openapiFS, "openapi.json")
	if err != nil {
		s.jsonError(w, "INTERNAL_ERROR", "Failed to load OpenAPI specification", "", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func formatNumber(n int64) string {
	s := strconv.FormatInt(n, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// formatLatency renders an average response time from a microsecond sum and
// sample count, e.g. "0.84 ms", "12.3 ms", "240 ms" or "1.52 s".
func formatLatency(sumUs, samples int64) string {
	if samples <= 0 {
		return "—"
	}
	ms := float64(sumUs) / float64(samples) / 1000
	switch {
	case ms < 1:
		return fmt.Sprintf("%.2f ms", ms)
	case ms < 100:
		return fmt.Sprintf("%.1f ms", ms)
	case ms < 1000:
		return fmt.Sprintf("%.0f ms", ms)
	default:
		return fmt.Sprintf("%.2f s", ms/1000)
	}
}

func humanizeDuration(d time.Duration) string {
	if d < time.Minute {
		return "just now"
	}
	if d < time.Hour {
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	}
	days := int(d.Hours() / 24)
	if days < 30 {
		return fmt.Sprintf("%d days ago", days)
	}
	months := days / 30
	if months < 12 {
		return fmt.Sprintf("%d months ago", months)
	}
	years := months / 12
	return fmt.Sprintf("%d years ago", years)
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// issue CSRF token cookie and pass value to template
	csrf := s.issueCSRFCookie(w, r)
	data := s.stats()
	data["csrf"] = csrf
	s.render(w, "admin.html", data)
}

func (s *Server) handleAdminWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.u.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("admin ws upgrade failed: %v", err)
		return
	}
	client := &wsClient{conn: conn, send: make(chan []byte, 16)}
	s.hub.register <- client
	go client.writePump(s.hub)
	go client.readPump(s.hub)
}

func (s *Server) handleAPIKeys(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		s.jsonError(w, "INVALID_REQUEST", "Failed to parse form data", err.Error(), 400)
		return
	}
	if !s.checkCSRF(r) {
		s.jsonError(w, "CSRF_FAILED", "Invalid CSRF token", "Please refresh the page and try again", 403)
		return
	}
	hc := r.FormValue("hc_username")
	app := r.FormValue("app_name")
	machine := r.FormValue("machine")
	rl := r.FormValue("rate_limit")
	if hc == "" || app == "" || machine == "" {
		s.jsonError(w, "MISSING_FIELDS", "Missing required fields", "Provide hc_username, app_name, and machine", 400)
		return
	}
	per := defaultRateLimitPerSec
	if rl != "" {
		if x, err := strconv.Atoi(rl); err == nil && x > 0 {
			per = x
		}
	}
	prefix := fmt.Sprintf("%s_%s_%s_", hc, app, machine)
	suffix := randString(24)
	key := prefix + suffix
	keyHash := sha256Hex(key)
	// random segment is after last underscore
	randSeg := ""
	if i := strings.LastIndex(key, "_"); i >= 0 && i+1 < len(key) {
		randSeg = key[i+1:]
	}
	hint := randSeg
	if len(hint) > 6 {
		hint = hint[:6]
	}
	_, err := s.pool.Exec(r.Context(), `INSERT INTO api_keys(key_hash,key_hint,hc_username,app_name,machine,rate_limit_per_sec) VALUES($1,$2,$3,$4,$5,$6)`, keyHash, hint, hc, app, machine, per)
	if err != nil {
		s.jsonError(w, "DB_ERROR", "Failed to create API key", err.Error(), 500)
		return
	}
	log.Printf("created api key for %s/%s on %s: %s", hc, app, machine, maskKey(key))
	// Show the key once to the admin immediately
	w.Header().Set("Cache-Control", "no-store")
	s.render(w, "key-created.html", map[string]any{
		"Username": hc, "App": app, "Machine": machine, "Key": key,
	})
}

func (s *Server) handleDisableAPIKey(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err == nil {
		if !s.checkCSRF(r) {
			s.jsonError(w, "CSRF_FAILED", "Invalid CSRF token", "Please refresh the page and try again", 403)
			return
		}
	}
	id := mux.Vars(r)["id"]
	var keyHash string
	err := s.pool.QueryRow(r.Context(), `UPDATE api_keys SET disabled=true WHERE id::text=$1 RETURNING key_hash`, id).Scan(&keyHash)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		s.jsonError(w, "DB_ERROR", "Failed to disable API key", err.Error(), 500)
		return
	}
	// Other instances pick this up when their cached copy expires.
	s.apiKeys.forget(keyHash)
	log.Printf("disabled api key id=%s", id)
	http.Redirect(w, r, "/admin", http.StatusSeeOther)
}

func (s *Server) handleProxyREST(w http.ResponseWriter, r *http.Request) {
	s.serveProxy(w, r, "https://api.github.com/"+mux.Vars(r)["rest"])
}

func (s *Server) handleProxyGraphQL(w http.ResponseWriter, r *http.Request) {
	s.serveProxy(w, r, "https://api.github.com/graphql")
}

func (s *Server) serveProxy(w http.ResponseWriter, r *http.Request, target string) {
	start := time.Now()
	apiKey := parseAPIKey(r.Header.Get("X-API-Key"))
	if apiKey == "" {
		setRateLimitHeaders(w.Header(), defaultRateLimitState())
		s.jsonError(w, "MISSING_API_KEY", "Missing X-API-Key header", "Include your API key in the X-API-Key header", 401)
		return
	}
	// rate limit and disabled check
	apiKeyHash := sha256Hex(apiKey)
	key, err := s.lookupAPIKey(r.Context(), apiKeyHash)
	if errors.Is(err, pgx.ErrNoRows) {
		log.Printf("deny unknown key: %s", maskKey(apiKey))
		setRateLimitHeaders(w.Header(), defaultRateLimitState())
		s.jsonError(w, "INVALID_API_KEY", "Unknown API key", "Check the X-API-Key header value, or ask an administrator for a key", 401)
		return
	}
	if err != nil {
		log.Printf("api key lookup failed: %v", err)
		s.jsonError(w, "DB_ERROR", "Could not verify the API key", "Transient server error; retry with backoff", http.StatusServiceUnavailable)
		return
	}
	if key.disabled {
		log.Printf("deny disabled key: %s", maskKey(apiKey))
		setRateLimitHeaders(w.Header(), rateLimitState{Limit: key.perSec, Remaining: 0, Reset: 0})
		s.jsonError(w, "API_KEY_DISABLED", "API key disabled", "Contact an administrator to re-enable your key", 403)
		return
	}
	display := key.display
	allowed, rlState := s.ratelimit.Allow(apiKeyHash, key.perSec)
	if !allowed {
		log.Printf("429 rate limit for key %s", maskKey(apiKey))
		setRateLimitHeaders(w.Header(), rlState)
		w.Header().Set("Retry-After", strconv.Itoa(retryAfterSeconds(rlState)))
		s.jsonError(w, "RATE_LIMIT_EXCEEDED", "Rate limit exceeded", fmt.Sprintf("This key allows %d requests/second; retry after %d second(s) and back off exponentially", rlState.Limit, retryAfterSeconds(rlState)), 429)
		return
	}

	// bound body size for safety (configurable)
	if r.ContentLength > 0 && s.cfg.MaxProxyBodyBytes > 0 && r.ContentLength > s.cfg.MaxProxyBodyBytes {
		setRateLimitHeaders(w.Header(), rlState)
		s.jsonError(w, "REQUEST_TOO_LARGE", "Request body too large", fmt.Sprintf("Maximum allowed size is %d bytes", s.cfg.MaxProxyBodyBytes), http.StatusRequestEntityTooLarge)
		return
	}
	var body []byte
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.ContentLength != 0 {
		if s.cfg.MaxProxyBodyBytes > 0 {
			r.Body = http.MaxBytesReader(w, r.Body, s.cfg.MaxProxyBodyBytes)
		}
		body, _ = io.ReadAll(r.Body)
	}
	defer r.Body.Close()

	fullTarget := targetWithQuery(target, r.URL.RawQuery)
	cat := ghCategory(fullTarget)
	acceptsGzip := clientAcceptsGzip(r.Header.Get("Accept-Encoding"))
	cacheable := isCacheableRequest(r.Method, fullTarget, body)
	noCache := requestDisablesCache(r)

	var cacheKey, ifNoneMatch string
	var staleEntry cache.Entry
	var hasStale bool

	if cacheable && s.cache != nil {
		cacheKey = canonicalCacheKey(r.Method, fullTarget, cat, body)
		entry, state := s.cache.Lookup(cacheKey)
		if noCache {
			if entry.ETag != "" && state != cache.LookupMiss {
				state = cache.LookupExpiredWithETag
			} else {
				state = cache.LookupMiss
			}
		}
		switch state {
		case cache.LookupFresh:
			sendGzip := entry.ContentEncoding == "gzip" && acceptsGzip
			writeProxyHeaders(w.Header(), entry.Headers, "hit", cat, display, "", rlState, sendGzip)
			w.WriteHeader(entry.Status)
			writeProxyBody(w, r.Method, entry.Body, entry.ContentEncoding, sendGzip)
			s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, entry.Status, true)
			return
		case cache.LookupStale:
			sendGzip := entry.ContentEncoding == "gzip" && acceptsGzip
			writeProxyHeaders(w.Header(), entry.Headers, "stale", cat, display, "", rlState, sendGzip)
			w.WriteHeader(entry.Status)
			writeProxyBody(w, r.Method, entry.Body, entry.ContentEncoding, sendGzip)
			s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, entry.Status, true)
			s.revalidateAsync(cacheKey, r.Method, fullTarget, body, entry.ETag)
			return
		case cache.LookupExpiredWithETag:
			ifNoneMatch = entry.ETag
			staleEntry = entry
			hasStale = true
		}
	}

	if !cacheable {
		s.proxyDirect(w, r, start, apiKeyHash, display, fullTarget, cat, body, rlState, acceptsGzip, false, "", "", cache.Entry{}, false)
		return
	}

	// Coalesce concurrent misses for the same cacheable request so bursts share
	// one upstream round trip. The leader streams directly to its client while
	// capturing the body for the cache and coalesced followers.
	streamed := false
	streamStatus := 0
	val, err, _ := s.sf.Do(cacheKey, func() (any, error) {
		fctx, cancel := context.WithTimeout(context.Background(), upstreamFetchTimeout)
		defer cancel()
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
				sw := newSwallowErrorWriter(w)
				if sw.flusher != nil {
					sw.flusher.Flush()
				}
				return sw, upstreamGzip && !acceptsGzip, s.maxCaptureBytes(true)
			},
		}
		res, doErr := s.gh.DoWithOptions(fctx, opts)
		if doErr != nil {
			log.Println("proxy error:", doErr)
		}
		if res.Status == 0 {
			return nil, doErr
		}
		if res.Status == http.StatusNotModified && hasStale && s.cache != nil {
			refreshed, ok := s.cache.Refresh(cacheKey, res.Headers)
			if !ok {
				refreshed = staleEntry
			}
			return &fetchResult{
				status:      refreshed.Status,
				headers:     refreshed.Headers,
				body:        refreshed.Body,
				encoding:    refreshed.ContentEncoding,
				donor:       res.Donor,
				cacheStatus: "revalidated",
			}, nil
		}
		s.storeCacheResponse(cacheKey, r.Method, cat, res)
		return &fetchResult{
			status:      res.Status,
			headers:     res.Headers.Clone(),
			body:        res.Body,
			encoding:    res.ContentEncoding,
			donor:       res.Donor,
			cacheStatus: "miss",
			truncated:   res.Truncated,
			readErr:     res.ReadErr,
		}, nil
	})

	if streamed {
		s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, streamStatus, false)
		return
	}
	if err != nil || val == nil {
		s.writeUpstreamError(w, r, start, apiKeyHash, display, rlState, err)
		return
	}
	res := val.(*fetchResult)
	if res.truncated || res.readErr != nil {
		// Leader response was too large to capture or failed mid-stream; fetch directly.
		s.proxyDirect(w, r, start, apiKeyHash, display, fullTarget, cat, body, rlState, acceptsGzip, true, cacheKey, "", cache.Entry{}, false)
		return
	}
	sendGzip := res.encoding == "gzip" && acceptsGzip
	writeProxyHeaders(w.Header(), res.headers, res.cacheStatus, cat, display, res.donor, rlState, sendGzip)
	w.WriteHeader(res.status)
	writeProxyBody(w, r.Method, res.body, res.encoding, sendGzip)
	s.afterRequest(r.Context(), start, apiKeyHash, display, r.Method, r.URL.Path, res.status, false)
}

// afterRequest runs once the response has been written; start is when the
// proxy handler received the request.
func (s *Server) afterRequest(ctx context.Context, start time.Time, apiKeyHash, display, method, path string, status int, hit bool) {
	if hit {
		s.cacheHits.Add(1)
	}
	s.totalReq.Add(1)
	s.usage.record(apiKeyHash, method, path, status, hit, time.Since(start))
	s.hub.broadcastRecent(map[string]any{"method": method, "path": path, "created_at": time.Now(), "display": display})
}

// broadcastStatsLoop pushes dashboard stats to websocket viewers on a timer
// rather than per request, so the numbers keep up with flushed counters and
// rate limits, including writes from other instances. It queries only while
// someone is watching and sends only when something changed.
func (s *Server) broadcastStatsLoop(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	var last []byte
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if s.hub.clientCount.Load() == 0 {
			last = nil
			continue
		}
		b, err := json.Marshal(map[string]any{"type": "stats", "data": s.stats()})
		if err != nil || bytes.Equal(b, last) {
			continue
		}
		last = b
		s.hub.broadcast <- b
	}
}

// prune request_logs to keep only latest N rows periodically (avoid doing it on hot path)
func (s *Server) LogsJanitor() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for range t.C {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		// Detailed logs are bounded by row count; hourly graph data is bounded by age.
		_, _ = s.pool.Exec(ctx, `DELETE FROM request_logs WHERE id <= GREATEST((SELECT COALESCE(MAX(id),0) FROM request_logs) - 1000, 0)`)
		_, _ = s.pool.Exec(ctx, `DELETE FROM request_stats_hourly WHERE hour < date_trunc('hour', now()) - interval '8 days'`)
		cancel()
	}
}

// lookupAPIKey returns the key's settings from memory when fresh, otherwise
// from api_keys. It returns pgx.ErrNoRows for unknown keys.
func (s *Server) lookupAPIKey(ctx context.Context, hash string) (apiKeyInfo, error) {
	if info, ok := s.apiKeys.get(hash); ok {
		return info, nil
	}
	var info apiKeyInfo
	var hc, app, machine, hint string
	err := s.pool.QueryRow(ctx, `SELECT disabled, rate_limit_per_sec, hc_username, app_name, machine, COALESCE(key_hint,'') FROM api_keys WHERE key_hash=$1`, hash).Scan(&info.disabled, &info.perSec, &hc, &app, &machine, &hint)
	if err != nil {
		return apiKeyInfo{}, err
	}
	info.display = formatKeyDisplay(hc, app, machine, hint)
	s.apiKeys.put(hash, info)
	return info, nil
}

func (s *Server) stats() map[string]any {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	// One round trip: this runs every second while the dashboard is open.
	// GitHub exposes separate quotas by resource. Core covers normal REST API
	// traffic, so keep it separate from search and GraphQL's smaller pools.
	// Once a recorded window has elapsed, estimate that token as refilled.
	var totalRequests, totalCached, todayRequests, activeDonated int64
	var coreRateLimit, coreRateRemaining, coreRateTracked int64
	var coreRateReset, coreRateUpdatedAt *time.Time
	var latencyUs, latencySamples int64
	_ = s.pool.QueryRow(ctx, `
		SELECT COALESCE(ss.total_requests, 0), COALESCE(ss.total_cached_requests, 0), COALESCE(ss.today_requests, 0),
		       (SELECT count(*) FROM donated_tokens WHERE revoked = false),
		       core.rate_limit, core.remaining, core.tracked, core.next_reset, core.oldest_update,
		       latency.us_sum, latency.samples
		FROM (
			SELECT COALESCE(SUM(tr.rate_limit), 0)::bigint AS rate_limit,
			       COALESCE(SUM(CASE WHEN tr.reset <= now() THEN tr.rate_limit ELSE tr.remaining END), 0)::bigint AS remaining,
			       COUNT(*)::bigint AS tracked,
			       MIN(tr.reset) FILTER (WHERE tr.reset > now()) AS next_reset,
			       MIN(tr.updated_at) AS oldest_update
			FROM token_rate_limits tr
			JOIN donated_tokens dt ON dt.id = tr.token_id
			WHERE dt.revoked = false AND tr.category = 'core'
		) core
		CROSS JOIN (
			SELECT COALESCE(SUM(latency_us_sum), 0)::bigint AS us_sum, COALESCE(SUM(latency_samples), 0)::bigint AS samples
			FROM request_stats_hourly
			WHERE hour >= date_trunc('hour', now()) - interval '23 hours'
		) latency
		LEFT JOIN system_stats ss ON ss.id = 1
	`).Scan(&totalRequests, &totalCached, &todayRequests, &activeDonated,
		&coreRateLimit, &coreRateRemaining, &coreRateTracked, &coreRateReset, &coreRateUpdatedAt,
		&latencyUs, &latencySamples)

	// Calculate cache hit rate from cumulative stats
	var hitPct float64
	if totalRequests > 0 {
		hitPct = float64(totalCached) * 100.0 / float64(totalRequests)
	}

	var coreRateResetUnix, coreRateUpdatedUnix int64
	if coreRateReset != nil {
		coreRateResetUnix = coreRateReset.Unix()
	}
	if coreRateUpdatedAt != nil {
		coreRateUpdatedUnix = coreRateUpdatedAt.Unix()
	}

	return map[string]any{
		"totalRequests":       totalRequests,
		"cacheHitRate":        fmt.Sprintf("%.1f%%", hitPct),
		"today":               todayRequests,
		"activeTokens":        activeDonated,
		"avgLatency":          formatLatency(latencyUs, latencySamples),
		"coreRateLimit":       coreRateLimit,
		"coreRateRemaining":   coreRateRemaining,
		"coreRateTracked":     coreRateTracked,
		"coreRateResetUnix":   coreRateResetUnix,
		"coreRateUpdatedUnix": coreRateUpdatedUnix,
	}
}

func percent(a, b int64) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) * 100 / float64(b)
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	s.renderStatus(w, http.StatusOK, name, data)
}

func (s *Server) renderStatus(w http.ResponseWriter, status int, name string, data any) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "no-referrer")
	// Primer uses inline style attributes; all executable JavaScript is served locally.
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' https: data:; style-src 'self' 'unsafe-inline'; script-src 'self'; connect-src 'self'")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.tmpl.ExecuteTemplate(w, name, data); err != nil {
		log.Printf("template %s failed: %v", name, err)
	}
}

// utilities

func targetWithQuery(target, raw string) string {
	if raw == "" {
		return target
	}
	if strings.Contains(target, "?") {
		return target + "&" + raw
	}
	return target + "?" + raw
}

func ghCategory(u string) string {
	if strings.Contains(u, "/graphql") {
		return "graphql"
	}
	if strings.Contains(u, "/search/code") {
		return "code_search"
	}
	if strings.Contains(u, "/search/") {
		return "search"
	}
	return "core"
}

func wHeaderCopy(dst http.Header, src http.Header) {
	for k, v := range src {
		if isHopByHop(k) || isBlockedResponseHeader(k) {
			continue
		}
		for _, vv := range v {
			dst.Add(k, vv)
		}
	}
}

func isHopByHop(h string) bool {
	switch strings.ToLower(h) {
	case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "transfer-encoding", "upgrade":
		return true
	default:
		return false
	}
}

func isBlockedResponseHeader(h string) bool {
	switch strings.ToLower(h) {
	case "set-cookie", "strict-transport-security", "public-key-pins", "content-length":
		return true
	default:
		return false
	}
}

// Build display form for a key: hc_app_machine_hint (hint optional)
func formatKeyDisplay(hc, app, machine, hint string) string {
	base := fmt.Sprintf("%s_%s_%s", hc, app, machine)
	if hint == "" {
		return base
	}
	return base + "_" + hint
}

func parseAPIKey(v string) string { return strings.TrimSpace(v) }

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func maskKey(k string) string {
	k = strings.TrimSpace(k)
	if len(k) <= 6 {
		return "***"
	}
	return k[:6] + "…" + k[len(k)-4:]
}

// cryptographically secure random string in [a-z0-9]
func randString(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyz0123456789"
	rb := make([]byte, n)
	if _, err := rand.Read(rb); err != nil {
		panic(err)
	}
	for i := range rb {
		rb[i] = letters[int(rb[i])%len(letters)]
	}
	return string(rb)
}

// WebSocket hub

type wsHub struct {
	clients     map[*wsClient]bool
	clientCount atomic.Int32 // mirrors len(clients) for readers outside run()
	broadcast   chan []byte
	register    chan *wsClient
	unregister  chan *wsClient
}

// request logger middleware
func (s *Server) requestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		lrw := &loggingResponseWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(lrw, r)
		dur := time.Since(start)
		apiKey := maskKey(r.Header.Get("X-API-Key"))
		if cacheState := lrw.Header().Get("X-Gh-Proxy-Cache"); cacheState != "" {
			log.Printf("%s %s %d (%s) cache=%s ua=%q key=%s", r.Method, r.URL.Path, lrw.status, dur.Truncate(time.Millisecond), cacheState, r.UserAgent(), apiKey)
			return
		}
		log.Printf("%s %s %d (%s) ua=%q key=%s", r.Method, r.URL.Path, lrw.status, dur.Truncate(time.Millisecond), r.UserAgent(), apiKey)
	})
}

type loggingResponseWriter struct {
	http.ResponseWriter
	status int
}

func (l *loggingResponseWriter) WriteHeader(code int) {
	l.status = code
	l.ResponseWriter.WriteHeader(code)
}

func (l *loggingResponseWriter) Flush() {
	if f, ok := l.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (l *loggingResponseWriter) Unwrap() http.ResponseWriter {
	return l.ResponseWriter
}

// Ensure websocket upgrades work through our wrapper
func (l *loggingResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hj, ok := l.ResponseWriter.(http.Hijacker); ok {
		return hj.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

// errorLink points an agent at somewhere it can recover from an error.
type errorLink struct {
	Rel         string `json:"rel"`
	Href        string `json:"href"`
	Description string `json:"description,omitempty"`
}

// errorBody is the single error envelope used by every JSON error response.
// It is mirrored by components/schemas/Error in openapi.json.
type errorBody struct {
	Error struct {
		Code             string      `json:"code"`
		Message          string      `json:"message"`
		Hint             string      `json:"hint,omitempty"`
		DocumentationURL string      `json:"documentation_url,omitempty"`
		Links            []errorLink `json:"links,omitempty"`
	} `json:"error"`
}

// jsonError writes a structured JSON error response
func (s *Server) jsonError(w http.ResponseWriter, code, message, hint string, status int) {
	s.jsonErrorLinks(w, code, message, hint, status, nil)
}

// jsonErrorLinks writes a structured JSON error response with recovery links.
func (s *Server) jsonErrorLinks(w http.ResponseWriter, code, message, hint string, status int, links []errorLink) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	r := errorBody{}
	r.Error.Code = code
	r.Error.Message = message
	r.Error.Hint = hint
	r.Error.DocumentationURL = s.docsURL()
	r.Error.Links = links
	_ = json.NewEncoder(w).Encode(r)
}

// Rate limit policy advertised to clients. The window is one second and the
// quota is the per-key rate_limit_per_sec column (defaultRateLimitPerSec when
// a key has not overridden it).
const (
	defaultRateLimitPerSec = 10
	rateLimitWindowSeconds = 1
	rateLimitPolicyName    = "default"
)

// rateLimitState is a snapshot of a key's quota, rendered into the RFC-style
// RateLimit response headers.
type rateLimitState struct {
	Limit     int // requests allowed per window
	Remaining int // requests still available right now
	Reset     int // seconds until the quota is fully replenished
}

// defaultRateLimitState describes the policy that applies to a request we
// could not attribute to a key (missing or unknown X-API-Key). No quota was
// consumed, so the full default allowance is reported.
func defaultRateLimitState() rateLimitState {
	return rateLimitState{Limit: defaultRateLimitPerSec, Remaining: defaultRateLimitPerSec, Reset: 0}
}

// setRateLimitHeaders writes both the widely deployed RateLimit-* triple and
// the current IETF draft RateLimit / RateLimit-Policy fields, so agents can
// self-throttle whichever convention they understand.
func setRateLimitHeaders(h http.Header, st rateLimitState) {
	if st.Limit <= 0 {
		return
	}
	if st.Remaining < 0 {
		st.Remaining = 0
	}
	if st.Reset < 0 {
		st.Reset = 0
	}
	h.Set("RateLimit-Limit", strconv.Itoa(st.Limit))
	h.Set("RateLimit-Remaining", strconv.Itoa(st.Remaining))
	h.Set("RateLimit-Reset", strconv.Itoa(st.Reset))
	h.Set("RateLimit-Policy", fmt.Sprintf("%q;q=%d;w=%d", rateLimitPolicyName, st.Limit, rateLimitWindowSeconds))
	h.Set("RateLimit", fmt.Sprintf("%q;r=%d;t=%d", rateLimitPolicyName, st.Remaining, st.Reset))
}

// retryAfterSeconds is the Retry-After value to pair with a 429.
func retryAfterSeconds(st rateLimitState) int {
	if st.Reset > 0 {
		return st.Reset
	}
	return rateLimitWindowSeconds
}

// rateLimitPolicyHeader advertises the API rate limit policy on every
// response. Live counters are added per request by serveProxy.
func (s *Server) rateLimitPolicyHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("RateLimit-Policy", fmt.Sprintf("%q;q=%d;w=%d", rateLimitPolicyName, defaultRateLimitPerSec, rateLimitWindowSeconds))
		next.ServeHTTP(w, r)
	})
}

// simple in-memory token bucket per API key
type rateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	capacity int
	tokens   float64
	last     time.Time
}

func newRateLimiter() *rateLimiter { return &rateLimiter{buckets: make(map[string]*bucket)} }

// Allow consumes one token for key and reports whether the request may
// proceed, along with the resulting quota snapshot.
func (rl *rateLimiter) Allow(key string, perSec int) (bool, rateLimitState) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if perSec <= 0 {
		return false, rateLimitState{}
	} // do not create buckets for invalid/disabled keys
	b := rl.buckets[key]
	if b == nil {
		b = &bucket{capacity: perSec, tokens: float64(perSec), last: time.Now()}
		rl.buckets[key] = b
	}
	// a key's configured limit can change while its bucket is alive
	if b.capacity != perSec {
		b.capacity = perSec
		if b.tokens > float64(perSec) {
			b.tokens = float64(perSec)
		}
	}
	// refill
	now := time.Now()
	dt := now.Sub(b.last).Seconds()
	b.last = now
	b.tokens += dt * float64(perSec)
	if b.tokens > float64(b.capacity) {
		b.tokens = float64(b.capacity)
	}
	allowed := b.tokens >= 1
	if allowed {
		b.tokens -= 1
	}
	return allowed, b.state()
}

// state snapshots the bucket. Reset is how long until the bucket is full
// again, rounded up to whole seconds.
func (b *bucket) state() rateLimitState {
	remaining := int(math.Floor(b.tokens))
	if remaining < 0 {
		remaining = 0
	}
	reset := 0
	if rate := float64(b.capacity); rate > 0 && b.tokens < rate {
		reset = int(math.Ceil((rate - b.tokens) / rate))
	}
	return rateLimitState{Limit: b.capacity, Remaining: remaining, Reset: reset}
}

// CSRF helpers for admin (double-submit cookie)
func (s *Server) issueCSRFCookie(w http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie("admin_csrf"); err == nil && len(c.Value) >= 20 {
		return c.Value
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	http.SetCookie(w, &http.Cookie{
		Name:     "admin_csrf",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   strings.HasPrefix(s.cfg.BaseURL, "https://"),
		MaxAge:   86400 * 7,
	})
	return token
}

func (s *Server) checkCSRF(r *http.Request) bool {
	c, err := r.Cookie("admin_csrf")
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(c.Value), []byte(r.FormValue("csrf"))) == 1
}

func (s *Server) checkWebsocketOrigin(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return false
	}
	base, err := url.Parse(s.cfg.BaseURL)
	if err != nil {
		return false
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	return u.Scheme == base.Scheme && u.Host == base.Host
}

func newWSHub() *wsHub {
	return &wsHub{clients: map[*wsClient]bool{}, broadcast: make(chan []byte, 16), register: make(chan *wsClient), unregister: make(chan *wsClient)}
}

func (h *wsHub) run() {
	for {
		select {
		case c := <-h.register:
			h.clients[c] = true
		case c := <-h.unregister:
			if _, ok := h.clients[c]; ok {
				delete(h.clients, c)
				close(c.send)
			}
		case msg := <-h.broadcast:
			for c := range h.clients {
				select {
				case c.send <- msg:
				default:
					delete(h.clients, c)
					close(c.send)
				}
			}
		}
		h.clientCount.Store(int32(len(h.clients)))
	}
}

func (h *wsHub) broadcastRecent(v any) {
	if h.clientCount.Load() == 0 {
		return
	}
	b, _ := json.Marshal(map[string]any{"type": "recent", "data": v})
	select {
	case h.broadcast <- b:
	default:
	}
}

type wsClient struct {
	conn *websocket.Conn
	send chan []byte
}

func (c *wsClient) readPump(h *wsHub) {
	defer func() { h.unregister <- c; c.conn.Close() }()
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			break
		}
	}
}

func (c *wsClient) writePump(h *wsHub) {
	ticker := time.NewTicker(10 * time.Second)
	defer func() { ticker.Stop(); c.conn.Close() }()
	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			_ = c.conn.WriteMessage(websocket.TextMessage, msg)
		case <-ticker.C:
			_ = c.conn.WriteControl(websocket.PingMessage, []byte("ping"), time.Now().Add(5*time.Second))
		}
	}
}

// templates

//go:embed templates/*.html
var templatesFS embed.FS

//go:embed openapi.json
var openapiFS embed.FS

type upgrader struct{ websocket.Upgrader }

//go:embed assets/*
var assetsFS embed.FS
