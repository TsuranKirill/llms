package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TsuranKirill/llms/internal/app"
)

//go:embed static/*
var staticFS embed.FS

// Server serves the embedded Web UI, REST API, and SSE stream on loopback.
type Server struct {
	hub        *app.Hub
	token      string
	addr       string
	allowAny   bool
	indexBytes []byte
	staticSub  fs.FS
	mux        *http.ServeMux
	onShutdown func()

	mu   sync.Mutex
	srv  *http.Server
	ln   net.Listener
	done chan struct{}
}

func isLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func randomToken() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

// NewServer constructs the web UI & control HTTP server bound to loopback (default 127.0.0.1:18010).
func NewServer(hub *app.Hub, addr string, onShutdown func()) (*Server, error) {
	if addr == "" {
		addr = app.DefaultWebAddr
	}
	allowAny := os.Getenv("LLMS_ALLOW_REMOTE") == "1"
	if !allowAny && !isLoopbackAddr(addr) {
		return nil, fmt.Errorf("веб-панель разрешено слушать только на loopback-адресе, получено %q", addr)
	}
	tok, err := randomToken()
	if err != nil {
		return nil, err
	}
	rawIndex, err := staticFS.ReadFile("static/index.html")
	if err != nil {
		return nil, err
	}
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		return nil, err
	}
	injected := bytes.ReplaceAll(rawIndex, []byte("__LLMS_CSRF_TOKEN__"), []byte(tok))
	s := &Server{
		hub:        hub,
		token:      tok,
		addr:       addr,
		allowAny:   allowAny,
		indexBytes: injected,
		staticSub:  sub,
		mux:        http.NewServeMux(),
		onShutdown: onShutdown,
		done:       make(chan struct{}),
	}
	s.routes()
	return s, nil
}

func (s *Server) Token() string { return s.token }

func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return s.ln.Addr().String()
	}
	return s.addr
}

func (s *Server) Handler() http.Handler {
	return s.guard(s.mux)
}

func (s *Server) Start() error {
	ln, err := net.Listen("tcp", s.addr)
	if err != nil {
		return err
	}
	actual := ln.Addr().String()
	s.hub.SetAddr(actual)
	if err := app.WriteDaemonControl(s.hub.RootDir, app.DaemonControlInfo{
		Addr:       actual,
		RouterAddr: s.hub.RouterAddr(),
		Token:      s.token,
		PID:        os.Getpid(),
		Version:    s.hub.Version,
	}); err != nil {
		ln.Close()
		return err
	}
	srv := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	s.mu.Lock()
	s.ln = ln
	s.srv = srv
	s.mu.Unlock()
	go func() {
		defer close(s.done)
		_ = srv.Serve(ln)
	}()
	return nil
}

func (s *Server) Close(ctx context.Context) error {
	app.RemoveDaemonControl(s.hub.RootDir)
	s.mu.Lock()
	srv := s.srv
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	err := srv.Shutdown(ctx)
	<-s.done
	return err
}

func (s *Server) routes() {
	fileSrv := http.FileServer(http.FS(s.staticSub))
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(s.indexBytes)
	})
	s.mux.Handle("/static/", http.StripPrefix("/static/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		fileSrv.ServeHTTP(w, r)
	})))

	s.mux.HandleFunc("/api/v1/health", s.handleHealth)
	s.mux.HandleFunc("/api/v1/status", s.handleStatus)
	s.mux.HandleFunc("/api/v1/router", s.handleRouter)
	s.mux.HandleFunc("/api/v1/zcode/sync", s.handleZCodeSync)
	s.mux.HandleFunc("/api/v1/offers", s.handleOffers)
	s.mux.HandleFunc("/api/v1/up", s.handleUp)
	s.mux.HandleFunc("/api/v1/down", s.handleDown)
	s.mux.HandleFunc("/api/v1/reconnect", s.handleReconnect)
	s.mux.HandleFunc("/api/v1/refresh", s.handleRefresh)
	s.mux.HandleFunc("/api/v1/rate", s.handleRate)
	s.mux.HandleFunc("/api/v1/logs", s.handleLogs)
	s.mux.HandleFunc("/api/v1/remote-logs", s.handleRemoteLogs)
	s.mux.HandleFunc("/api/v1/ssh", s.handleSSH)
	s.mux.HandleFunc("/api/v1/config", s.handleConfig)
	s.mux.HandleFunc("/api/v1/unblock", s.handleUnblock)
	s.mux.HandleFunc("/api/v1/doctor", s.handleDoctor)
	s.mux.HandleFunc("/api/v1/commands", s.handleCommands)
	s.mux.HandleFunc("/api/v1/exec", s.handleExec)
	s.mux.HandleFunc("/api/v1/events", s.handleEvents)
	s.mux.HandleFunc("/api/v1/shutdown", s.handleShutdown)
}

func (s *Server) hostAllowed(hostHeader string) bool {
	if s.allowAny {
		return true
	}
	h := strings.TrimSpace(hostHeader)
	if h == "" {
		return false
	}
	hostname := h
	if parsedHost, _, err := net.SplitHostPort(h); err == nil {
		hostname = parsedHost
	}
	hostname = strings.Trim(hostname, "[]")
	if strings.EqualFold(hostname, "localhost") {
		return true
	}
	ip := net.ParseIP(hostname)
	return ip != nil && ip.IsLoopback()
}

func (s *Server) validToken(r *http.Request) bool {
	cand := strings.TrimSpace(r.Header.Get("X-LLMS-Token"))
	if cand == "" {
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			cand = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	return len(cand) == len(s.token) && subtle.ConstantTimeCompare([]byte(cand), []byte(s.token)) == 1
}

func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "no-referrer")

		if !s.hostAllowed(r.Host) {
			writeErr(w, http.StatusForbidden, "недопустимый заголовок Host")
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
				u, err := url.Parse(origin)
				if err != nil || !strings.EqualFold(u.Host, r.Host) {
					writeErr(w, http.StatusForbidden, "кросс-доменный Origin запрещён")
					return
				}
			}
			if sfs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")); sfs != "" && sfs != "same-origin" && sfs != "none" {
				writeErr(w, http.StatusForbidden, "кросс-сайтовый запрос запрещён")
				return
			}
			if s.allowAny && !s.validToken(r) {
				writeErr(w, http.StatusUnauthorized, "требуется действительный CSRF/Bearer токен")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": msg})
}

func readJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"version":         s.hub.Version,
		"pid":             os.Getpid(),
		"addr":            s.Addr(),
		"router_addr":     s.hub.RouterAddr(),
		"uptime_sec":      int64(time.Since(s.hub.StartedAt).Seconds()),
		"active_machines": s.hub.ActiveMachineCount(),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.hub.Status(r.Context()))
}

func (s *Server) handleRouter(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	st := s.hub.Status(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"router":        s.hub.RouterSnapshot(),
		"zcode_pending": st.ZCodePending,
		"zcode_error":   st.ZCodeError,
	})
}

func (s *Server) handleZCodeSync(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	pending, changed, err := s.hub.SyncZCode()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"pending": pending,
		"changed": changed,
		"status":  s.hub.Status(r.Context()),
	})
}

func (s *Server) handleOffers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	cloud := q.Get("cloud")
	gpu := q.Get("gpu")
	model := q.Get("model")
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 300
	}
	rejected := q.Get("rejected") == "1" || q.Get("rejected") == "true"
	writeJSON(w, http.StatusOK, s.hub.Offers(r.Context(), cloud, gpu, model, limit, rejected))
}

func (s *Server) handleUp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Cloud      string `json:"cloud"`
		OfferID    string `json:"offer_id"`
		Model      string `json:"model"`
		GPU        string `json:"gpu"`
		Cheapest   bool   `json:"cheapest"`
		Additional bool   `json:"additional"`
		Wait       bool   `json:"wait"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "некорректный JSON: "+err.Error())
		return
	}
	cloud, err := app.ParseCloud(req.Cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.OfferID) == "" && !req.Cheapest {
		writeErr(w, http.StatusBadRequest, "укажите offer_id или cheapest=true")
		return
	}
	panel, err := s.hub.Panel(cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	// Automatically allocate a new server slot if this cloud already has an active machine.
	additional := req.Additional
	if !additional && len(panel.StatusReport(r.Context(), true, os.Getpid()).Machines) > 0 {
		additional = true
	}
	opts := app.UpOptions{
		OfferID:    strings.TrimSpace(req.OfferID),
		Model:      strings.TrimSpace(req.Model),
		GPU:        strings.TrimSpace(req.GPU),
		Cheapest:   req.Cheapest,
		Additional: additional,
		Wait:       req.Wait,
	}
	if req.Wait {
		// Detach the boot context from the HTTP request so a client timeout never orphans a renting VM mid-download.
		done := make(chan error, 1)
		panel.Go("аренда", func() {
			err := panel.UpWith(context.Background(), opts)
			if err != nil {
				panel.Log("ошибка аренды: " + err.Error())
			}
			done <- err
		})
		select {
		case err := <-done:
			if err != nil {
				writeJSON(w, http.StatusConflict, map[string]any{
					"ok":     false,
					"error":  err.Error(),
					"status": s.hub.Status(r.Context()),
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.hub.Status(r.Context())})
		case <-r.Context().Done():
		}
		return
	}
	panel.Go("аренда", func() {
		if err := panel.UpWith(context.Background(), opts); err != nil {
			panel.Log("ошибка аренды: " + err.Error())
		}
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": true, "status": s.hub.Status(r.Context())})
}

func (s *Server) handleDown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Cloud    string `json:"cloud"`
		Instance string `json:"instance"`
		All      bool   `json:"all"`
		Async    bool   `json:"async"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "некорректный JSON: "+err.Error())
		return
	}
	if strings.EqualFold(strings.TrimSpace(req.Cloud), "all") && req.All {
		if req.Async {
			for _, cl := range app.AllClouds() {
				p, err := s.hub.Panel(cl)
				if err != nil || p.Config().Key == "" {
					continue
				}
				panel := p
				panel.MarkStopping("", true)
				panel.Go("удаление", func() {
					if err := panel.RemoveServer(context.Background(), "", true); err != nil {
						panel.Log("ошибка удаления: " + err.Error())
					}
				})
			}
			writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": true, "status": s.hub.Status(r.Context())})
			return
		}
		var errs []string
		for _, cl := range app.AllClouds() {
			p, err := s.hub.Panel(cl)
			if err != nil || p.Config().Key == "" {
				continue
			}
			if err := p.RemoveServer(r.Context(), "", true); err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", cl.Name(), err))
			}
		}
		if len(errs) > 0 {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":     false,
				"error":  strings.Join(errs, "; "),
				"status": s.hub.Status(r.Context()),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.hub.Status(r.Context())})
		return
	}
	cloud, err := app.ParseCloud(req.Cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	panel, err := s.hub.Panel(cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	inst := strings.TrimSpace(req.Instance)
	if req.Async {
		panel.MarkStopping(inst, req.All)
		panel.Go("удаление", func() {
			if err := panel.RemoveServer(context.Background(), inst, req.All); err != nil {
				panel.Log("ошибка удаления: " + err.Error())
			}
		})
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accepted": true, "status": s.hub.Status(r.Context())})
		return
	}
	if err := panel.RemoveServer(r.Context(), inst, req.All); err != nil {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":     false,
			"error":  err.Error(),
			"status": s.hub.Status(r.Context()),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.hub.Status(r.Context())})
}

func (s *Server) handleReconnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Cloud    string `json:"cloud"`
		Instance string `json:"instance"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cloud, err := app.ParseCloud(req.Cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	panel, err := s.hub.Panel(cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	panel.Go("переподключение", func() {
		if err := panel.ReconnectServer(context.Background(), strings.TrimSpace(req.Instance)); err != nil {
			panel.Log("переподключение: " + err.Error())
		}
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.hub.Status(r.Context())})
}

func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Cloud string `json:"cloud"`
	}
	_ = readJSON(r, &req)
	targets := app.AllClouds()
	if req.Cloud != "" && req.Cloud != "all" {
		cl, err := app.ParseCloud(req.Cloud)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		targets = []app.Cloud{cl}
	}
	var errs []string
	for _, cl := range targets {
		p, err := s.hub.Panel(cl)
		if err != nil {
			continue
		}
		if err := p.RefreshServers(r.Context()); err != nil {
			errs = append(errs, cl.Name()+": "+err.Error())
		}
		p.Go("баланс", func() {
			p.Tick()
		})
	}
	out := map[string]any{"ok": len(errs) == 0, "status": s.hub.Status(r.Context())}
	if len(errs) > 0 {
		out["error"] = strings.Join(errs, "; ")
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	for _, cl := range app.AllClouds() {
		if p, err := s.hub.Panel(cl); err == nil {
			p.RefreshRate()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": s.hub.Status(r.Context())})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	tail, _ := strconv.Atoi(q.Get("tail"))
	writeJSON(w, http.StatusOK, map[string]any{"logs": s.hub.Logs(q.Get("cloud"), tail)})
}

func (s *Server) handleRemoteLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	cloud, err := app.ParseCloud(q.Get("cloud"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	tail, _ := strconv.Atoi(q.Get("tail"))
	if tail <= 0 {
		tail = 80
	}
	out, err := s.hub.RemoteLogsOn(r.Context(), cloud, q.Get("instance"), tail)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"cloud":    string(cloud),
		"instance": q.Get("instance"),
		"output":   out,
	})
}

func (s *Server) handleSSH(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Cloud    string `json:"cloud"`
		Instance string `json:"instance"`
		Command  string `json:"command"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cloud, err := app.ParseCloud(req.Cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		writeErr(w, http.StatusBadRequest, "укажите команду SSH")
		return
	}
	out, err := s.hub.ExecSSHOn(r.Context(), cloud, req.Instance, req.Command)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"ok": false, "error": err.Error(), "output": out})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out})
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		cloudParam := r.URL.Query().Get("cloud")
		if cloudParam == "" || cloudParam == "all" {
			configs := map[string]any{}
			blocked := map[string][]app.Block{}
			for _, cl := range app.AllClouds() {
				p, _ := s.hub.Panel(cl)
				configs[string(cl)] = p.ConfigReport()
				blocked[string(cl)] = s.hub.Blocked(cl)
			}
			writeJSON(w, http.StatusOK, map[string]any{"configs": configs, "blocked": blocked})
			return
		}
		cl, err := app.ParseCloud(cloudParam)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		p, _ := s.hub.Panel(cl)
		writeJSON(w, http.StatusOK, map[string]any{"config": p.ConfigReport(), "blocked": s.hub.Blocked(cl)})

	case http.MethodPost:
		var req struct {
			Cloud string `json:"cloud"`
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		if err := readJSON(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		cl, err := app.ParseCloud(req.Cloud)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		p, _ := s.hub.Panel(cl)
		cfg, err := p.SetConfigField(req.Key, req.Value)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "config": cfg})

	default:
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleUnblock(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Cloud     string `json:"cloud"`
		MachineID int64  `json:"machine_id"`
		All       bool   `json:"all"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cl, err := app.ParseCloud(req.Cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	target := req.MachineID
	if req.All {
		target = 0
	}
	removed, err := s.hub.ClearBlocks(cl, target)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": removed, "blocked": s.hub.Blocked(cl)})
}

func (s *Server) handleDoctor(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	writeJSON(w, http.StatusOK, s.hub.Doctor(r.Context(), r.URL.Query().Get("cloud")))
}

func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	cloudParam := r.URL.Query().Get("cloud")
	if cloudParam == "" || cloudParam == "all" {
		out := map[string][]app.CommandInfo{}
		for _, cl := range app.AllClouds() {
			p, _ := s.hub.Panel(cl)
			out[string(cl)] = p.Commands(true)
		}
		writeJSON(w, http.StatusOK, map[string]any{"commands": out})
		return
	}
	cl, err := app.ParseCloud(cloudParam)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, _ := s.hub.Panel(cl)
	writeJSON(w, http.StatusOK, p.Commands(true))
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Cloud   string         `json:"cloud"`
		Command string         `json:"command"`
		Params  map[string]any `json:"params"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	cl, err := app.ParseCloud(req.Cloud)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	p, _ := s.hub.Panel(cl)
	val, err := p.ExecuteCommand(r.Context(), true, os.Getpid(), req.Command, req.Params)
	res := app.CommandResult{Command: req.Command, OK: err == nil, Result: val}
	code := http.StatusOK
	if err != nil {
		res.Error = err.Error()
		code = http.StatusBadRequest
	}
	writeJSON(w, code, res)
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	sendEvent := func(name string, payload any) bool {
		raw, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", name, raw); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Send initial snapshot immediately.
	if !sendEvent("status", s.hub.Status(r.Context())) {
		return
	}

	ch, unsub := s.hub.Subscribe()
	defer unsub()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case ev := <-ch:
			if ev.Type == "log" && ev.Log != nil {
				if !sendEvent("log", ev.Log) {
					return
				}
			} else {
				if !sendEvent("status", s.hub.Status(r.Context())) {
					return
				}
			}
		}
	}
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	var req struct {
		Force bool `json:"force"`
	}
	_ = readJSON(r, &req)
	if active := s.hub.ActiveMachineCount(); active > 0 && !req.Force {
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":              false,
			"active_machines": active,
			"error":           fmt.Sprintf("есть активные арендованные машины (%d); сначала остановите их или передайте force=true", active),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "останавливаю llmsd"})
	if s.onShutdown != nil {
		go func() {
			time.Sleep(150 * time.Millisecond)
			s.onShutdown()
		}()
	}
}

// ErrUnavailable indicates no live daemon was reached.
var ErrUnavailable = errors.New("llmsd не запущен")
