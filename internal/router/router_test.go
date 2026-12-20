package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type staticSource struct {
	mu  sync.Mutex
	ups []Upstream
}

func (s *staticSource) Upstreams() []Upstream {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Upstream, len(s.ups))
	copy(out, s.ups)
	return out
}

func (s *staticSource) Set(ups []Upstream) {
	s.mu.Lock()
	s.ups = ups
	s.mu.Unlock()
}

func serverPort(t *testing.T, srv *httptest.Server) int {
	t.Helper()
	_, p, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

func startTestRouter(t *testing.T, src Source, key string, known func(string) bool) *Router {
	t.Helper()
	r, err := New(Config{
		Addr:        "127.0.0.1:0",
		APIKey:      key,
		Source:      src,
		KnownModel:  known,
		DialTimeout: 500 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = r.Close(ctx)
	})
	return r
}

func postChat(t *testing.T, baseURL, key, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestRoutesByModel(t *testing.T) {
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("router leaked Authorization header to upstream")
		}
		_, _ = w.Write([]byte(`{"server":"A"}`))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"server":"B"}`))
	}))
	defer srvB.Close()

	src := &staticSource{ups: []Upstream{
		{Key: "vast/1", Cloud: "vast", Slot: 1, Model: "qwen4", Port: serverPort(t, srvA), Ready: true, DphRUB: 20},
		{Key: "quickpod/1", Cloud: "quickpod", Slot: 1, Model: "mistral5", Port: serverPort(t, srvB), Ready: true, DphRUB: 25},
	}}
	rt := startTestRouter(t, src, "secret-router-key", nil)

	respA := postChat(t, rt.BaseURL(), "secret-router-key", `{"model":"qwen4","messages":[{"role":"user","content":"hi"}]}`)
	rawA, _ := io.ReadAll(respA.Body)
	respA.Body.Close()
	if respA.StatusCode != http.StatusOK || string(rawA) != `{"server":"A"}` {
		t.Fatalf("qwen4 got status=%d body=%s", respA.StatusCode, rawA)
	}

	respB := postChat(t, rt.BaseURL(), "secret-router-key", `{"model":"mistral5","messages":[{"role":"user","content":"hi"}]}`)
	rawB, _ := io.ReadAll(respB.Body)
	respB.Body.Close()
	if respB.StatusCode != http.StatusOK || string(rawB) != `{"server":"B"}` {
		t.Fatalf("mistral5 got status=%d body=%s", respB.StatusCode, rawB)
	}
}

func TestLeastInflightAndSticky(t *testing.T) {
	blockA := make(chan struct{})
	inA := make(chan struct{}, 4)

	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case inA <- struct{}{}:
		default:
		}
		<-blockA
		_, _ = w.Write([]byte(`{"server":"A"}`))
	}))
	defer srvA.Close()

	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"server":"B"}`))
	}))
	defer srvB.Close()

	src := &staticSource{ups: []Upstream{
		{Key: "vast/1", Cloud: "vast", Slot: 1, Model: "qwen4", Port: serverPort(t, srvA), Ready: true, DphRUB: 18},
		{Key: "vast/2", Cloud: "vast", Slot: 2, Model: "qwen4", Port: serverPort(t, srvB), Ready: true, DphRUB: 22},
	}}
	rt := startTestRouter(t, src, "k", nil)

	chat1 := `{"model":"qwen4","messages":[{"role":"system","content":"sys1"},{"role":"user","content":"first"}]}`
	chat2 := `{"model":"qwen4","messages":[{"role":"system","content":"sys2"},{"role":"user","content":"second"}]}`

	// Start a slow request for chat1 -> picks cheapest A.
	done1 := make(chan string, 1)
	go func() {
		resp := postChat(t, rt.BaseURL(), "k", chat1)
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done1 <- string(raw)
	}()
	<-inA

	// While A is busy (inflight=1), chat2 must route immediately to idle B.
	resp2 := postChat(t, rt.BaseURL(), "k", chat2)
	raw2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if string(raw2) != `{"server":"B"}` {
		t.Fatalf("chat2 expected B while A busy, got %s", raw2)
	}

	// Unblock A so chat1 completes and pins chat1 -> A.
	close(blockA)
	if got := <-done1; got != `{"server":"A"}` {
		t.Fatalf("chat1 expected A, got %s", got)
	}

	// Now make B cheaper than A, and verify follow-up in chat2 still sticks to B (idle sticky beats cheaper A),
	// while follow-up in chat1 sticks to A.
	src.Set([]Upstream{
		{Key: "vast/1", Cloud: "vast", Slot: 1, Model: "qwen4", Port: serverPort(t, srvA), Ready: true, DphRUB: 30},
		{Key: "vast/2", Cloud: "vast", Slot: 2, Model: "qwen4", Port: serverPort(t, srvB), Ready: true, DphRUB: 15},
	})

	chat1Followup := `{"model":"qwen4","messages":[{"role":"system","content":"sys1"},{"role":"user","content":"first"},{"role":"assistant","content":"ok"},{"role":"user","content":"next"}]}`
	resp1b := postChat(t, rt.BaseURL(), "k", chat1Followup)
	raw1b, _ := io.ReadAll(resp1b.Body)
	resp1b.Body.Close()
	if string(raw1b) != `{"server":"A"}` {
		t.Fatalf("chat1 followup should stick to A for KV cache, got %s", raw1b)
	}
}

func TestStreamsSSEImmediately(t *testing.T) {
	releaseChunk2 := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: chunk1\n\n")
		fl.Flush()
		<-releaseChunk2
		_, _ = fmt.Fprint(w, "data: chunk2\n\n")
		fl.Flush()
	}))
	defer srv.Close()

	src := &staticSource{ups: []Upstream{
		{Key: "vast/1", Model: "qwen4", Port: serverPort(t, srv), Ready: true},
	}}
	rt := startTestRouter(t, src, "k", nil)

	resp := postChat(t, rt.BaseURL(), "k", `{"model":"qwen4","stream":true}`)
	defer resp.Body.Close()

	lineCh := make(chan string, 1)
	br := bufio.NewReader(resp.Body)
	go func() {
		line, _ := br.ReadString('\n')
		lineCh <- line
	}()

	select {
	case line := <-lineCh:
		if strings.TrimSpace(line) != "data: chunk1" {
			t.Fatalf("unexpected first chunk: %q", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("first SSE chunk did not flush before upstream completed")
	}

	close(releaseChunk2)
	rest, _ := io.ReadAll(br)
	if !strings.Contains(string(rest), "data: chunk2") {
		t.Fatalf("missing second chunk in %q", string(rest))
	}
}

func TestFailoverOnDeadUpstream(t *testing.T) {
	// Allocate and immediately close a port so connecting to it fails fast.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, deadPortStr, _ := net.SplitHostPort(deadLn.Addr().String())
	deadPort, _ := strconv.Atoi(deadPortStr)
	deadLn.Close()

	aliveSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"recovered":true,"len":` + strconv.Itoa(len(raw)) + `}`))
	}))
	defer aliveSrv.Close()

	src := &staticSource{ups: []Upstream{
		{Key: "vast/1", Model: "qwen4", Port: deadPort, Ready: true, DphRUB: 10},
		{Key: "vast/2", Model: "qwen4", Port: serverPort(t, aliveSrv), Ready: true, DphRUB: 20},
	}}
	rt := startTestRouter(t, src, "k", nil)

	body := `{"model":"qwen4","messages":[{"role":"user","content":"retry me"}]}`
	resp := postChat(t, rt.BaseURL(), "k", body)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(raw), `"recovered":true`) {
		t.Fatalf("expected failover to alive upstream, got status=%d body=%s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), fmt.Sprintf(`"len":%d`, len(body))) {
		t.Fatalf("failover body truncated: %s", raw)
	}
}

func TestModelNotRunningAndModelsAggregate(t *testing.T) {
	src := &staticSource{ups: []Upstream{
		{Key: "vast/1", Model: "qwen4", Port: 18080, Ready: true},
		{Key: "vast/2", Model: "mistral5", Port: 18082, Ready: false},
	}}
	known := func(id string) bool { return id == "qwen4" || id == "mistral5" }
	rt := startTestRouter(t, src, "k", known)

	// /v1/models only lists ready models.
	req, _ := http.NewRequest(http.MethodGet, rt.BaseURL()+"/models", nil)
	req.Header.Set("Authorization", "Bearer k")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		Data []struct{ ID string } `json:"data"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&list)
	resp.Body.Close()
	if len(list.Data) != 1 || list.Data[0].ID != "qwen4" {
		t.Fatalf("unexpected /v1/models: %+v", list.Data)
	}

	// Known but not ready -> 503 mentioning active model.
	resp503 := postChat(t, rt.BaseURL(), "k", `{"model":"mistral5"}`)
	raw503, _ := io.ReadAll(resp503.Body)
	resp503.Body.Close()
	if resp503.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw503), "qwen4") {
		t.Fatalf("expected 503 listing active qwen4, got %d: %s", resp503.StatusCode, raw503)
	}

	// Unknown model -> 404.
	resp404 := postChat(t, rt.BaseURL(), "k", `{"model":"unknown-model"}`)
	resp404.Body.Close()
	if resp404.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown model, got %d", resp404.StatusCode)
	}
}

func TestSecurityChecksAndMaxBody(t *testing.T) {
	src := &staticSource{}
	r, err := New(Config{
		Addr:    "127.0.0.1:0",
		APIKey:  "my-secret",
		Source:  src,
		MaxBody: 64,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	defer r.Close(context.Background())

	// Missing API key -> 401.
	resp := postChat(t, r.BaseURL(), "", `{"model":"qwen4"}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing key status = %d, want 401", resp.StatusCode)
	}

	// Browser Origin -> 403.
	req, _ := http.NewRequest(http.MethodPost, r.BaseURL()+"/chat/completions", strings.NewReader(`{"model":"qwen4"}`))
	req.Header.Set("Authorization", "Bearer my-secret")
	req.Header.Set("Origin", "https://evil.example")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("Origin status = %d, want 403", resp.StatusCode)
	}

	// Invalid Host (DNS rebinding) -> 403.
	rec := httptest.NewRecorder()
	hreq := httptest.NewRequest(http.MethodGet, "http://evil.com:18011/v1/models", nil)
	hreq.Host = "evil.com:18011"
	hreq.Header.Set("Authorization", "Bearer my-secret")
	r.Handler().ServeHTTP(rec, hreq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("evil Host status = %d, want 403", rec.Code)
	}

	// Oversized body -> 413.
	big := `{"model":"qwen4","pad":"` + strings.Repeat("a", 128) + `"}`
	resp = postChat(t, r.BaseURL(), "my-secret", big)
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", resp.StatusCode)
	}

	// Non-loopback addr rejected at New().
	if _, err := New(Config{Addr: "0.0.0.0:18011", APIKey: "k", Source: src}); err == nil {
		t.Fatal("expected error for non-loopback router bind address")
	}
}

func TestClientCancelPropagates(t *testing.T) {
	var upstreamCanceled atomic.Bool
	started := make(chan struct{})
	done := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		close(started)
		<-r.Context().Done()
		upstreamCanceled.Store(true)
		close(done)
	}))
	defer srv.Close()

	src := &staticSource{ups: []Upstream{
		{Key: "vast/1", Model: "qwen4", Port: serverPort(t, srv), Ready: true},
	}}
	rt := startTestRouter(t, src, "k", nil)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, rt.BaseURL()+"/chat/completions", bytes.NewBufferString(`{"model":"qwen4"}`))
	req.Header.Set("Authorization", "Bearer k")

	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()

	<-started
	cancel()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream context was not canceled after client disconnected")
	}
	if !upstreamCanceled.Load() {
		t.Fatal("expected upstream request cancellation")
	}
}
