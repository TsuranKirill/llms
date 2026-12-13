// Package router implements a lightweight stdlib-only local OpenAI-compatible
// reverse proxy embedded inside llmsd. It routes requests by the JSON "model"
// field across live SSH-tunneled GPU slots with least-inflight load balancing,
// prompt-prefix sticky affinity for KV-cache reuse, immediate SSE streaming,
// and single-attempt failover on dead upstreams.
package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// MaxBodyBytes caps buffered request payloads (supports high-res base64 vision images).
	MaxBodyBytes = 64 << 20
	// stickyTTL keeps a conversation pinned to the same GPU slot while its KV cache is warm.
	stickyTTL       = 30 * time.Minute
	stickyMaxPrefix = 4096
)

// Upstream describes one local SSH-tunneled model server managed by llmsd.
type Upstream struct {
	Key    string  `json:"key"`
	Cloud  string  `json:"cloud"`
	Slot   int     `json:"slot"`
	ID     string  `json:"id,omitempty"`
	GPU    string  `json:"gpu,omitempty"`
	Model  string  `json:"model"`
	Port   int     `json:"port"`
	Ready  bool    `json:"ready"`
	DphRUB float64 `json:"dph_rub"`
}

// Source returns the current snapshot of all known server slots.
type Source interface {
	Upstreams() []Upstream
}

// UpstreamStatus enriches an Upstream with live router metrics.
type UpstreamStatus struct {
	Upstream
	Inflight      int64     `json:"inflight"`
	RequestsTotal int64     `json:"requests_total"`
	LastError     string    `json:"last_error,omitempty"`
	LastUsed      time.Time `json:"last_used,omitempty"`
}

// ModelSummary summarizes live serving capacity for one model ID.
type ModelSummary struct {
	ID       string `json:"id"`
	Ready    int    `json:"ready"`
	Inflight int64  `json:"inflight"`
}

// Snapshot is the read-only router view exposed to the web UI and CLI.
type Snapshot struct {
	Addr         string           `json:"addr"`
	BaseURL      string           `json:"base_url"`
	Running      bool             `json:"running"`
	Error        string           `json:"error,omitempty"`
	ActiveModels []ModelSummary   `json:"active_models"`
	Upstreams    []UpstreamStatus `json:"upstreams"`
}

type upstreamStats struct {
	inflight      int64
	requestsTotal int64
	lastError     string
	lastUsed      time.Time
}

type stickyEntry struct {
	upstreamKey string
	expires     time.Time
}

// Config configures a local Router instance.
type Config struct {
	Addr        string
	APIKey      string
	Source      Source
	KnownModel  func(string) bool
	OnChange    func()
	DialTimeout time.Duration
	MaxBody     int64
}

// Router serves the local OpenAI-compatible HTTP endpoint for ZCode.
type Router struct {
	cfg       Config
	transport *http.Transport
	server    *http.Server
	listener  net.Listener

	mu      sync.Mutex
	addr    string
	running bool
	lastErr string
	stats   map[string]*upstreamStats
	sticky  map[string]stickyEntry
	created int64
}

// New constructs a loopback-only Router. Call Start to bind and serve.
func New(cfg Config) (*Router, error) {
	if cfg.Source == nil {
		return nil, errors.New("router source is required")
	}
	if strings.TrimSpace(cfg.APIKey) == "" {
		return nil, errors.New("router api key is required")
	}
	if err := validateLoopbackAddr(cfg.Addr); err != nil {
		return nil, err
	}
	dialTimeout := cfg.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 5 * time.Second
	}
	if cfg.MaxBody <= 0 {
		cfg.MaxBody = MaxBodyBytes
	}

	r := &Router{
		cfg: cfg,
		transport: &http.Transport{
			Proxy: nil,
			DialContext: (&net.Dialer{
				Timeout:   dialTimeout,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   8,
			IdleConnTimeout:       90 * time.Second,
			ResponseHeaderTimeout: 0, // long prefill on 150k+ contexts may take >1 min before first byte
		},
		addr:    cfg.Addr,
		stats:   make(map[string]*upstreamStats),
		sticky:  make(map[string]stickyEntry),
		created: time.Now().Unix(),
	}
	r.server = &http.Server{
		Addr:              cfg.Addr,
		Handler:           r.guard(http.HandlerFunc(r.serveHTTP)),
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      0, // streaming SSE responses can run for minutes
	}
	return r, nil
}

func validateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("некорректный адрес роутера %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("роутер может слушать только loopback (получено %q)", host)
	}
	return nil
}

// Start binds the TCP listener and begins serving requests in a background goroutine.
func (r *Router) Start() error {
	ln, err := net.Listen("tcp", r.cfg.Addr)
	if err != nil {
		r.mu.Lock()
		r.running = false
		r.lastErr = err.Error()
		r.mu.Unlock()
		return err
	}
	r.mu.Lock()
	r.listener = ln
	r.addr = ln.Addr().String()
	r.running = true
	r.lastErr = ""
	r.mu.Unlock()

	go func() {
		err := r.server.Serve(ln)
		r.mu.Lock()
		r.running = false
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			r.lastErr = err.Error()
		}
		r.mu.Unlock()
	}()
	return nil
}

// Close gracefully shuts down the router HTTP server.
func (r *Router) Close(ctx context.Context) error {
	r.mu.Lock()
	r.running = false
	r.mu.Unlock()
	r.transport.CloseIdleConnections()
	return r.server.Shutdown(ctx)
}

// Addr returns the bound loopback host:port.
func (r *Router) Addr() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.addr
}

// BaseURL returns the OpenAI-compatible base URL (http://host:port/v1).
func (r *Router) BaseURL() string {
	return "http://" + r.Addr() + "/v1"
}

// Handler returns the guarded HTTP handler (useful for unit tests with httptest).
func (r *Router) Handler() http.Handler {
	return r.server.Handler
}

// Snapshot returns live router state and per-upstream metrics for the UI and CLI.
func (r *Router) Snapshot() Snapshot {
	ups := r.cfg.Source.Upstreams()
	r.mu.Lock()
	addr := r.addr
	running := r.running
	lastErr := r.lastErr

	outUps := make([]UpstreamStatus, 0, len(ups))
	modelIdx := make(map[string]*ModelSummary)
	for _, u := range ups {
		us := UpstreamStatus{Upstream: u}
		if st, ok := r.stats[u.Key]; ok {
			us.Inflight = st.inflight
			us.RequestsTotal = st.requestsTotal
			us.LastError = st.lastError
			us.LastUsed = st.lastUsed
		}
		outUps = append(outUps, us)
		if u.Ready && u.Model != "" {
			ms := modelIdx[u.Model]
			if ms == nil {
				ms = &ModelSummary{ID: u.Model}
				modelIdx[u.Model] = ms
			}
			ms.Ready++
			ms.Inflight += us.Inflight
		}
	}
	r.mu.Unlock()

	models := make([]ModelSummary, 0, len(modelIdx))
	for _, ms := range modelIdx {
		models = append(models, *ms)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].ID < models[j].ID })

	return Snapshot{
		Addr:         addr,
		BaseURL:      "http://" + addr + "/v1",
		Running:      running,
		Error:        lastErr,
		ActiveModels: models,
		Upstreams:    outUps,
	}
}

func (r *Router) hostAllowed(hostHeader string) bool {
	if hostHeader == "" {
		return false
	}
	h, port, err := net.SplitHostPort(hostHeader)
	if err != nil {
		return false
	}
	_, boundPort, err := net.SplitHostPort(r.Addr())
	if err != nil || (boundPort != "0" && port != boundPort) {
		return false
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func (r *Router) validKey(req *http.Request) bool {
	auth := strings.TrimSpace(req.Header.Get("Authorization"))
	if len(auth) <= len("Bearer ") || !strings.EqualFold(auth[:len("Bearer ")], "Bearer ") {
		return false
	}
	cand := strings.TrimSpace(auth[len("Bearer "):])
	return len(cand) == len(r.cfg.APIKey) && subtle.ConstantTimeCompare([]byte(cand), []byte(r.cfg.APIKey)) == 1
}

func (r *Router) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")

		if !r.hostAllowed(req.Host) {
			writeOpenAIError(w, http.StatusForbidden, "invalid_request_error", "forbidden_host", "недопустимый заголовок Host")
			return
		}
		if strings.TrimSpace(req.Header.Get("Origin")) != "" {
			writeOpenAIError(w, http.StatusForbidden, "invalid_request_error", "forbidden_origin", "браузерные Origin-запросы к роутеру запрещены")
			return
		}
		if sfs := strings.TrimSpace(req.Header.Get("Sec-Fetch-Site")); sfs != "" && sfs != "none" {
			writeOpenAIError(w, http.StatusForbidden, "invalid_request_error", "forbidden_origin", "кросс-сайтовые запросы к роутеру запрещены")
			return
		}
		if !r.validKey(req) {
			writeOpenAIError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "требуется действительный ключ роутера LLMS")
			return
		}
		next.ServeHTTP(w, req)
	})
}

func (r *Router) serveHTTP(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	switch {
	case req.Method == http.MethodGet && (path == "/v1/models" || path == "/v1/models/"):
		r.handleModels(w)
	case req.Method == http.MethodGet && strings.HasPrefix(path, "/v1/models/"):
		id := strings.TrimPrefix(path, "/v1/models/")
		r.handleModelGet(w, id)
	case req.Method == http.MethodPost && strings.HasPrefix(path, "/v1/"):
		r.handleProxyPost(w, req)
	default:
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "not_found", fmt.Sprintf("маршрут %s %s не поддерживается роутером LLMS", req.Method, path))
	}
}

func (r *Router) handleModels(w http.ResponseWriter) {
	ups := r.cfg.Source.Upstreams()
	seen := map[string]bool{}
	var ids []string
	for _, u := range ups {
		if u.Ready && u.Model != "" && !seen[u.Model] {
			seen[u.Model] = true
			ids = append(ids, u.Model)
		}
	}
	sort.Strings(ids)
	data := make([]map[string]any, 0, len(ids))
	for _, id := range ids {
		data = append(data, map[string]any{
			"id":       id,
			"object":   "model",
			"created":  r.created,
			"owned_by": "llms",
		})
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"object": "list",
		"data":   data,
	})
}

func (r *Router) handleModelGet(w http.ResponseWriter, id string) {
	for _, u := range r.cfg.Source.Upstreams() {
		if u.Ready && u.Model == id {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":       id,
				"object":   "model",
				"created":  r.created,
				"owned_by": "llms",
			})
			return
		}
	}
	writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", fmt.Sprintf("модель %q сейчас не активна", id))
}

func (r *Router) handleProxyPost(w http.ResponseWriter, req *http.Request) {
	if req.Body == nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_body", "пустое тело запроса")
		return
	}
	limited := io.LimitReader(req.Body, r.cfg.MaxBody+1)
	body, err := io.ReadAll(limited)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "read_error", "ошибка чтения тела запроса: "+err.Error())
		return
	}
	if int64(len(body)) > r.cfg.MaxBody {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "payload_too_large", "размер запроса превышает лимит роутера")
		return
	}

	model, stickyKey, err := extractRoutingInfo(body)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", err.Error())
		return
	}
	if model == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "missing_model", "в запросе не указано поле model")
		return
	}
	if r.cfg.KnownModel != nil && !r.cfg.KnownModel(model) {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "model_not_found", fmt.Sprintf("неизвестная модель %q", model))
		return
	}

	allUps := r.cfg.Source.Upstreams()
	candidates := r.pickCandidates(allUps, model, stickyKey)
	if len(candidates) == 0 {
		writeOpenAIError(w, http.StatusServiceUnavailable, "model_not_available", "model_not_available", unavailableMessage(model, allUps))
		return
	}

	maxAttempts := len(candidates)
	if maxAttempts > 2 {
		maxAttempts = 2
	}

	var lastProxyErr error
	for i := 0; i < maxAttempts; i++ {
		target := candidates[i]
		tw := &trackWriter{ResponseWriter: w}
		proxyErr := r.forwardOnce(tw, req, body, target)
		if proxyErr == nil {
			if stickyKey != "" {
				r.rememberSticky(stickyKey, target.Key)
			}
			return
		}
		lastProxyErr = proxyErr
		if tw.wroteHeader || req.Context().Err() != nil {
			return
		}
	}

	msg := "не удалось подключиться к серверу модели"
	if lastProxyErr != nil {
		msg = fmt.Sprintf("сервер модели %s недоступен: %v", model, lastProxyErr)
	}
	writeOpenAIError(w, http.StatusBadGateway, "upstream_error", "upstream_unavailable", msg)
}

func (r *Router) forwardOnce(tw *trackWriter, orig *http.Request, body []byte, target Upstream) error {
	r.beginRequest(target.Key)
	var proxyErr error
	defer func() {
		r.endRequest(target.Key, proxyErr)
	}()

	targetURL := &url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("127.0.0.1:%d", target.Port),
	}

	outReq := orig.Clone(orig.Context())
	outReq.Body = io.NopCloser(bytes.NewReader(body))
	outReq.ContentLength = int64(len(body))
	outReq.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(body)), nil
	}
	outReq.Host = targetURL.Host
	outReq.RequestURI = ""
	outReq.Header.Del("Authorization")

	proxy := &httputil.ReverseProxy{
		Transport:     r.transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = targetURL.Host
		},
		ErrorHandler: func(_ http.ResponseWriter, _ *http.Request, err error) {
			proxyErr = err
		},
	}
	proxy.ServeHTTP(tw, outReq)
	return proxyErr
}

func (r *Router) beginRequest(key string) {
	r.mu.Lock()
	st := r.stats[key]
	if st == nil {
		st = &upstreamStats{}
		r.stats[key] = st
	}
	st.inflight++
	st.requestsTotal++
	st.lastUsed = time.Now()
	cb := r.cfg.OnChange
	r.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (r *Router) endRequest(key string, err error) {
	r.mu.Lock()
	if st := r.stats[key]; st != nil {
		if st.inflight > 0 {
			st.inflight--
		}
		if err != nil && !errors.Is(err, context.Canceled) {
			st.lastError = err.Error()
		} else if err == nil {
			st.lastError = ""
		}
	}
	cb := r.cfg.OnChange
	r.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (r *Router) rememberSticky(stickyKey, upstreamKey string) {
	now := time.Now()
	r.mu.Lock()
	if len(r.sticky) > 512 {
		for k, v := range r.sticky {
			if now.After(v.expires) {
				delete(r.sticky, k)
			}
		}
	}
	r.sticky[stickyKey] = stickyEntry{
		upstreamKey: upstreamKey,
		expires:     now.Add(stickyTTL),
	}
	r.mu.Unlock()
}

func (r *Router) pickCandidates(all []Upstream, model, stickyKey string) []Upstream {
	var cands []Upstream
	for _, u := range all {
		if u.Ready && u.Model == model && u.Port > 0 {
			cands = append(cands, u)
		}
	}
	if len(cands) <= 1 {
		return cands
	}

	now := time.Now()
	r.mu.Lock()
	stickyTarget := ""
	if stickyKey != "" {
		if entry, ok := r.sticky[stickyKey]; ok {
			if now.Before(entry.expires) {
				stickyTarget = entry.upstreamKey
			} else {
				delete(r.sticky, stickyKey)
			}
		}
	}
	inflight := make(map[string]int64, len(cands))
	for _, u := range cands {
		if st := r.stats[u.Key]; st != nil {
			inflight[u.Key] = st.inflight
		}
	}
	r.mu.Unlock()

	sort.SliceStable(cands, func(i, j int) bool {
		a, b := cands[i], cands[j]
		ia, ib := inflight[a.Key], inflight[b.Key]
		sa, sb := a.Key == stickyTarget, b.Key == stickyTarget

		// Prefer idle sticky upstream to hit hot Strata KV prefix cache.
		if sa && ia == 0 && !(sb && ib == 0) {
			return true
		}
		if sb && ib == 0 && !(sa && ia == 0) {
			return false
		}
		if ia != ib {
			return ia < ib
		}
		if sa != sb {
			return sa
		}
		if a.DphRUB != b.DphRUB {
			return a.DphRUB < b.DphRUB
		}
		return a.Key < b.Key
	})
	return cands
}

func extractRoutingInfo(body []byte) (model, stickyKey string, err error) {
	var payload struct {
		Model    string `json:"model"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return "", "", fmt.Errorf("некорректный JSON запроса: %w", err)
	}
	model = strings.TrimSpace(payload.Model)
	if model == "" || len(payload.Messages) == 0 {
		return model, "", nil
	}

	var sysMsg, userMsg []byte
	for _, m := range payload.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if (role == "system" || role == "developer") && len(sysMsg) == 0 {
			sysMsg = trimBytes(m.Content, stickyMaxPrefix)
		} else if role == "user" && len(userMsg) == 0 {
			userMsg = trimBytes(m.Content, stickyMaxPrefix)
		}
		if len(sysMsg) > 0 && len(userMsg) > 0 {
			break
		}
	}
	if len(sysMsg) == 0 && len(userMsg) == 0 {
		return model, "", nil
	}
	h := sha256.New()
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write(sysMsg)
	h.Write([]byte{0})
	h.Write(userMsg)
	return model, hex.EncodeToString(h.Sum(nil)), nil
}

func trimBytes(b []byte, limit int) []byte {
	b = bytes.TrimSpace(b)
	if len(b) > limit {
		return b[:limit]
	}
	return b
}

func unavailableMessage(model string, all []Upstream) string {
	var active []string
	for _, u := range all {
		if u.Ready && u.Model != "" {
			active = append(active, fmt.Sprintf("%s (%s)", u.Model, u.Key))
		}
	}
	if len(active) == 0 {
		return fmt.Sprintf("Модель %s сейчас не запущена (нет готовых серверов). Откройте панель LLMS и арендуйте GPU.", model)
	}
	sort.Strings(active)
	return fmt.Sprintf("Модель %s сейчас не запущена. Активны: %s.", model, strings.Join(active, ", "))
}

func writeOpenAIError(w http.ResponseWriter, status int, errType, code, msg string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"message": msg,
			"type":    errType,
			"code":    code,
		},
	})
}

type trackWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (t *trackWriter) WriteHeader(code int) {
	t.wroteHeader = true
	t.ResponseWriter.WriteHeader(code)
}

func (t *trackWriter) Write(p []byte) (int, error) {
	t.wroteHeader = true
	return t.ResponseWriter.Write(p)
}

func (t *trackWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (t *trackWriter) Unwrap() http.ResponseWriter {
	return t.ResponseWriter
}
