package web_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TsuranKirill/llms/internal/app"
	"github.com/TsuranKirill/llms/internal/cli"
	"github.com/TsuranKirill/llms/internal/profiles"
	"github.com/TsuranKirill/llms/internal/router"
	"github.com/TsuranKirill/llms/internal/web"
)

func setupTestHub(t *testing.T) (string, *app.Hub, *web.Server) {
	t.Helper()
	dir := t.TempDir()
	vastDir := filepath.Join(dir, "vast")
	qpDir := filepath.Join(dir, "quickpod")
	if err := os.MkdirAll(vastDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(qpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vastDir, "vast.config.json"),
		[]byte(`{"vast_api_key":"super-secret-vast-key-xyz","local_port":8080,"grafana_port":3001,"log_retention_days":30}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(qpDir, "quickpod.config.json"),
		[]byte(`{"quickpod_api_key":"super-secret-qp-key-xyz","quickpod_template_uuid":"tpl-1","local_port":8081,"grafana_port":3002,"log_retention_days":30}`), 0o600); err != nil {
		t.Fatal(err)
	}
	hub := app.NewHub(dir, "5.0.0-test")
	for _, cl := range app.AllClouds() {
		p, _ := hub.Panel(cl)
		_, _ = p.EnsureLoaded()
	}
	srv, err := web.NewServer(hub, "127.0.0.1:0", nil)
	if err != nil {
		t.Fatal(err)
	}
	return dir, hub, srv
}

func TestWebServerRejectsNonLoopback(t *testing.T) {
	hub := app.NewHub(t.TempDir(), "test")
	if _, err := web.NewServer(hub, "0.0.0.0:18010", nil); err == nil {
		t.Fatal("expected non-loopback bind address to be refused")
	}
}

func TestWebServerSecurityAndStaticAssets(t *testing.T) {
	_, _, srv := setupTestHub(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Embedded index.html carries injected CSRF token.
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d", resp.StatusCode)
	}
	if !strings.Contains(string(body), `content="`+srv.Token()+`"`) {
		t.Fatal("index.html missing injected CSRF token")
	}
	if strings.Contains(string(body), "__LLMS_CSRF_TOKEN__") {
		t.Fatal("index.html left placeholder token unreplaced")
	}
	if !strings.Contains(string(body), "Strata 0.1.99") {
		t.Fatal("index.html should display updated Strata 0.1.99 subtitle")
	}
	if strings.Contains(string(body), `id="cloudBars"`) {
		t.Fatal("index.html should not contain removed cloudBars on main servers tab")
	}
	// Navigation tabs and "+ Арендовать GPU" must be real hash links for native middle-click / Ctrl+Click.
	for _, want := range []string{
		`<a class="tab active" href="#servers" data-tab="servers">`,
		`<a class="tab" href="#market" data-tab="market">`,
		`<a class="tab" href="#logs" data-tab="logs">`,
		`<a class="tab" href="#settings" data-tab="settings">`,
		`<a id="btnGoMarket" class="btn btn-primary" href="#market">`,
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("index.html missing native hash link %q", want)
		}
	}
	// Router bar belongs in Settings tab, after tab-settings opens.
	tabSettingsIdx := strings.Index(string(body), `id="tab-settings"`)
	routerBarIdx := strings.Index(string(body), `id="routerBar"`)
	if tabSettingsIdx < 0 || routerBarIdx < tabSettingsIdx {
		t.Fatalf("routerBar must be placed inside tab-settings (tabSettings=%d, routerBar=%d)", tabSettingsIdx, routerBarIdx)
	}

	// 2. Embedded CSS & JS assets are served.
	for _, asset := range []string{"/static/app.css", "/static/app.js"} {
		r, err := http.Get(ts.URL + asset)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", asset, r.StatusCode)
		}
	}

	// 3. Invalid Host header is rejected (DNS rebinding protection).
	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/v1/health", nil)
	req.Host = "evil.example:18010"
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("evil Host expected 403, got %d", resp.StatusCode)
	}

	// 4. Local loopback POST works WITHOUT auth/CSRF token (loopback-only local API).
	resp, err = http.Post(ts.URL+"/api/v1/config", "application/json", strings.NewReader(`{"cloud":"vast","key":"log_retention_days","value":"21"}`))
	if err != nil {
		t.Fatal(err)
	}
	rawNoTok, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawNoTok), `"log_retention_days":21`) {
		t.Fatalf("local loopback POST without token expected 200, got %d: %s", resp.StatusCode, rawNoTok)
	}

	// 5. Cross-origin POST even WITH valid token is rejected with 403.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/config", strings.NewReader(`{"cloud":"vast","key":"log_retention_days","value":"14"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-LLMS-Token", srv.Token())
	req.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST expected 403, got %d", resp.StatusCode)
	}

	// 6. Cross-site Sec-Fetch-Site is rejected with 403.
	req, _ = http.NewRequest(http.MethodPost, ts.URL+"/api/v1/config", strings.NewReader(`{"cloud":"vast","key":"log_retention_days","value":"14"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-LLMS-Token", srv.Token())
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site Sec-Fetch-Site expected 403, got %d", resp.StatusCode)
	}
}

func TestWebServerAPIRedactionCommandsAndSSE(t *testing.T) {
	_, _, srv := setupTestHub(t)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// Config endpoint never leaks plaintext API keys.
	resp, err := http.Get(ts.URL + "/api/v1/config?cloud=all")
	if err != nil {
		t.Fatal(err)
	}
	rawCfg, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v1/config status = %d", resp.StatusCode)
	}
	if strings.Contains(string(rawCfg), "super-secret-vast-key-xyz") || strings.Contains(string(rawCfg), "super-secret-qp-key-xyz") {
		t.Fatalf("API secret leaked in /api/v1/config response: %s", rawCfg)
	}

	// Valid authenticated POST /api/v1/config updates a safe field.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/config", strings.NewReader(`{"cloud":"vast","key":"log_retention_days","value":"14"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-LLMS-Token", srv.Token())
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	rawUpd, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawUpd), `"log_retention_days":14`) {
		t.Fatalf("POST /api/v1/config failed: status=%d body=%s", resp.StatusCode, rawUpd)
	}

	// Status returns both clouds and both models.
	resp, err = http.Get(ts.URL + "/api/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	var st app.HubStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(st.Clouds) != 2 || len(st.Models) != 4 {
		t.Fatalf("expected 2 clouds and 4 models, got clouds=%d models=%d", len(st.Clouds), len(st.Models))
	}
	if st.Models[0].Label != "Qwen4 35B-A3B Uncensored" || st.Models[1].Label != "Mistral 5 Nano Ultra 95B" || st.Models[2].Label != "Muse Glimmer 1.5 30B Uncensored" || st.Models[3].Label != "DeepSeek-V4.1-Flash-1214 Uncensored" {
		t.Fatalf("expected full human-readable model titles in status, got %q, %q, %q, %q", st.Models[0].Label, st.Models[1].Label, st.Models[2].Label, st.Models[3].Label)
	}
	if st.Models[3].MinInetMbps != 1000 || st.Models[3].MinDiskBWMBs != 1500 || st.Models[0].MinInetMbps != 300 || st.Models[0].MinDiskBWMBs != 0 {
		t.Fatalf("unexpected model network/disk floors in status: ds=%+v qwen4=%+v", st.Models[3], st.Models[0])
	}

	// Commands endpoint exposes unified registry for both clouds.
	resp, err = http.Get(ts.URL + "/api/v1/commands?cloud=all")
	if err != nil {
		t.Fatal(err)
	}
	rawCmds, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawCmds), `"status.get"`) {
		t.Fatalf("GET /api/v1/commands failed: status=%d", resp.StatusCode)
	}

	// GET /api/v1/router returns live router snapshot.
	resp, err = http.Get(ts.URL + "/api/v1/router")
	if err != nil {
		t.Fatal(err)
	}
	rawRouter, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawRouter), `"base_url"`) {
		t.Fatalf("GET /api/v1/router failed: status=%d body=%s", resp.StatusCode, rawRouter)
	}

	// GET /static/app.css serves light theme palette without dark backgrounds.
	resp, err = http.Get(ts.URL + "/static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	rawCSS, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawCSS), "color-scheme: light") || strings.Contains(string(rawCSS), "#0c0f14") {
		t.Fatalf("expected light theme CSS, got status=%d", resp.StatusCode)
	}

	// SSE /api/v1/events immediately emits an initial status event.
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	sseReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q", ct)
	}
	reader := bufio.NewReader(sseResp.Body)
	line1, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != "event: status" {
		t.Fatalf("expected initial 'event: status', got %q (err=%v)", line1, err)
	}
	line2, err := reader.ReadString('\n')
	if err != nil || !strings.HasPrefix(line2, "data: {") {
		t.Fatalf("expected JSON data payload, got %q (err=%v)", line2, err)
	}
}

func TestUnifiedCLIViaLiveDaemon(t *testing.T) {
	stopped := make(chan struct{}, 1)
	dir, hub, _ := setupTestHub(t)
	rt, err := router.New(router.Config{Addr: "127.0.0.1:0", APIKey: "test-router-key", Source: hub})
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Start(); err != nil {
		t.Fatal(err)
	}
	defer rt.Close(context.Background())
	hub.AttachRouter(rt, "test-router-key")

	srv, err := web.NewServer(hub, "127.0.0.1:0", func() {
		select {
		case stopped <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Close(ctx)
	}()

	runCLI := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		full := append([]string{"--dir", dir}, args...)
		code := cli.RunUnified("5.0.0-test", full, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	code, out, errOut := runCLI("health", "--json")
	if code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("health failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runCLI("status", "--json")
	if code != 0 || !strings.Contains(out, `"vast"`) || !strings.Contains(out, `"quickpod"`) {
		t.Fatalf("status failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runCLI("--cloud", "vast", "config", "--json")
	if code != 0 || strings.Contains(out, "super-secret-vast-key-xyz") || !strings.Contains(out, `"api_key_set": true`) {
		t.Fatalf("config failed or leaked key: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runCLI("router", "--json")
	if code != 0 || !strings.Contains(out, `"running": true`) || !strings.Contains(out, rt.BaseURL()) {
		t.Fatalf("router CLI failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runCLI("--cloud", "vast", "unblock", "--all", "--json")
	if code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("unblock via daemon failed: code=%d out=%s err=%s", code, out, errOut)
	}

	code, out, errOut = runCLI("stop", "--json")
	if code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("stop failed: code=%d out=%s err=%s", code, out, errOut)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown callback was not triggered by llms-cli stop")
	}
}

func TestWebServerFailedUpModelDismissAndAsyncDown(t *testing.T) {
	_, hub, srv := setupTestHub(t)

	var (
		mu            sync.Mutex
		instances     []map[string]any
		releaseDelete = make(chan struct{})
		deleteStarted = make(chan struct{}, 1)
	)
	fakeVast := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/rate":
			io.WriteString(w, `<ValCurs Date="30.12.2026"><Valute><CharCode>USD</CharCode><Nominal>1</Nominal><Value>83,00</Value></Valute></ValCurs>`)
		case r.URL.Path == "/v0/users/current/":
			io.WriteString(w, `{"credit":10}`)
		case r.URL.Path == "/v0/bundles/":
			io.WriteString(w, `{"offers":[]}`)
		case r.URL.Path == "/v1/instances/":
			mu.Lock()
			list := append([]map[string]any(nil), instances...)
			mu.Unlock()
			if list == nil {
				list = []map[string]any{}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"instances": list})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v0/instances/"):
			select {
			case deleteStarted <- struct{}{}:
			default:
			}
			<-releaseDelete
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v0/instances/"), "/")
			mu.Lock()
			var keep []map[string]any
			for _, it := range instances {
				if it["id"] != id {
					keep = append(keep, it)
				}
			}
			instances = keep
			mu.Unlock()
			io.WriteString(w, `{"success":true}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeVast.Close()

	vastPanel, err := hub.Panel(app.CloudVast)
	if err != nil {
		t.Fatal(err)
	}
	vastPanel.SetTestEndpoints(fakeVast.URL, fakeVast.URL+"/rate", time.Millisecond)

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	postJSON := func(path, payload string) (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-LLMS-Token", srv.Token())
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, raw
	}

	// 1. Failed rent for Muse Glimmer must keep Muse Glimmer (not default Qwen4) in /api/v1/status.
	resp, raw := postJSON("/api/v1/up", `{"cloud":"vast","offer_id":"57742156","model":"`+profiles.MuseGlimmer+`","wait":true}`)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("expected 409 for missing offer, got %d: %s", resp.StatusCode, raw)
	}
	var upRes struct {
		OK     bool          `json:"ok"`
		Error  string        `json:"error"`
		Status app.HubStatus `json:"status"`
	}
	if err := json.Unmarshal(raw, &upRes); err != nil {
		t.Fatal(err)
	}
	vastSrv := upRes.Status.Clouds["vast"].Servers
	if len(vastSrv) != 1 || vastSrv[0].Model != profiles.MuseGlimmer || vastSrv[0].ModelLabel != "Muse Glimmer 1.5 30B Uncensored" || vastSrv[0].Phase != "error" {
		t.Fatalf("failed /api/v1/up reported wrong model/state: %+v", vastSrv)
	}
	if upRes.Status.Router != nil && len(upRes.Status.Router.Upstreams) != 0 {
		t.Fatalf("failed unrented launch must not appear in router upstreams: %+v", upRes.Status.Router.Upstreams)
	}

	// 2. Dismissing the unrented error slot via POST /api/v1/down clears it to off.
	resp, raw = postJSON("/api/v1/down", `{"cloud":"vast","instance":"slot-1","all":false}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dismiss /api/v1/down failed: %d %s", resp.StatusCode, raw)
	}
	var dismissRes struct {
		OK     bool          `json:"ok"`
		Status app.HubStatus `json:"status"`
	}
	if err := json.Unmarshal(raw, &dismissRes); err != nil {
		t.Fatal(err)
	}
	vastSrv = dismissRes.Status.Clouds["vast"].Servers
	if len(vastSrv) != 1 || vastSrv[0].Phase != "off" || vastSrv[0].Message != "" {
		t.Fatalf("dismiss did not clear slot-1: %+v", vastSrv)
	}

	// 3. Async /api/v1/down returns immediately with accepted=true and phase=stopping while cloud DELETE blocks.
	mu.Lock()
	instances = []map[string]any{{
		"id":            "999001",
		"label":         app.VastLabel + "-test",
		"actual_status": "running",
		"gpu_name":      "RTX 3090",
		"gpu_ram":       24576,
		"cpu_ram":       64000,
		"dph_total":     0.15,
	}}
	mu.Unlock()
	if err := vastPanel.RefreshServers(context.Background()); err != nil {
		t.Fatal(err)
	}

	started := time.Now()
	resp, raw = postJSON("/api/v1/down", `{"cloud":"vast","instance":"999001","all":false,"async":true}`)
	elapsed := time.Since(started)
	if resp.StatusCode != http.StatusOK || elapsed > 2*time.Second {
		t.Fatalf("async /api/v1/down blocked or failed: status=%d elapsed=%v body=%s", resp.StatusCode, elapsed, raw)
	}
	var asyncRes struct {
		OK       bool          `json:"ok"`
		Accepted bool          `json:"accepted"`
		Status   app.HubStatus `json:"status"`
	}
	if err := json.Unmarshal(raw, &asyncRes); err != nil {
		t.Fatal(err)
	}
	if !asyncRes.Accepted {
		t.Fatalf("expected accepted=true in async down response: %s", raw)
	}
	if srvs := asyncRes.Status.Clouds["vast"].Servers; len(srvs) != 1 || srvs[0].Phase != "stopping" {
		t.Fatalf("expected immediate phase=stopping on async down, got %+v", srvs)
	}

	// Wait for background DELETE to start, then release it and verify server transitions cleanly to off.
	select {
	case <-deleteStarted:
	case <-time.After(3 * time.Second):
		close(releaseDelete)
		t.Fatal("background DELETE did not start")
	}
	close(releaseDelete)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r, err := http.Get(ts.URL + "/api/v1/status")
		if err == nil {
			var st app.HubStatus
			_ = json.NewDecoder(r.Body).Decode(&st)
			r.Body.Close()
			if srvs := st.Clouds["vast"].Servers; len(srvs) == 1 && srvs[0].ID == "" && srvs[0].Phase == "off" {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatal("background async deletion did not finish cleanly within 5s")
}
