package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

// Both real provider adapters talk only to these loopback HTTP and SSH servers.
func TestTwoServersKeepFirstStream(t *testing.T) {
	for _, cloud := range AllClouds() {
		t.Run(string(cloud), func(t *testing.T) {
			rig := newRig(t, "", "ready")
			c := NewPanel(rig.dir, cloud)
			cfg := c.Config()
			cfg.Key = "local-test"
			cfg.Template = "tpl-1"
			// Keep the listen ports outside Windows' ephemeral client port range.
			base := 14000 + (os.Getpid()%3000)*8
			for !portsFree(base, base+1) || !portsFree(base+2, base+3) {
				base += 4
			}
			cfg.LocalPort, cfg.GrafanaPort = base, base+1
			cfg.UsdRub = 83
			c.setConfig(cfg)
			c.poll = time.Millisecond
			c.rates = rig.srv.URL + "/rate"
			signer, _, err := loadKey(c.path("ssh_key.pem"))
			if err != nil {
				t.Fatal(err)
			}
			release := make(chan struct{})
			var once sync.Once
			done := func() { once.Do(func() { close(release) }) }
			engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/stream" {
					io.WriteString(w, "a")
					w.(http.Flusher).Flush()
					<-release
					io.WriteString(w, "b")
					return
				}
				fmt.Fprintf(w, `{"data":[{"id":%q}]}`, Model)
			}))
			defer engine.Close()
			defer done()
			addr := sshd(t, signer.PublicKey(), strings.TrimPrefix(engine.URL, "http://"), func(cmd string) string {
				if strings.HasPrefix(cmd, "cat /opt/llm/state") {
					return "ready\n"
				}
				return "OK\n"
			})
			_, port, _ := net.SplitHostPort(addr)
			if cloud == CloudQuickPod {
				q := c.p.(*QuickPod)
				q.Base, q.Pause = rig.srv.URL, time.Millisecond
				rig.fake.sshPort = port
			} else {
				labels := map[string]string{}
				next := 0
				var mu sync.Mutex
				c.p = testVast(t, func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					switch r.URL.Path {
					case "/v0/users/current/":
						io.WriteString(w, `{"credit":10}`)
					case "/v0/ssh":
						io.WriteString(w, "[]")
					case "/v0/asks/101/":
						var body map[string]any
						json.NewDecoder(r.Body).Decode(&body)
						next++
						labels[fmt.Sprint(next)] = str(body["label"])
						fmt.Fprintf(w, `{"new_contract":%d}`, next)
					case "/v1/instances/":
						var items []map[string]any
						for id, label := range labels {
							items = append(items, map[string]any{"id": id, "label": label, "actual_status": "running", "public_ipaddr": "127.0.0.1", "machine_id": 1, "ports": map[string]any{"22/tcp": []map[string]string{{"HostPort": port}}}})
						}
						if items == nil {
							items = []map[string]any{}
						}
						json.NewEncoder(w).Encode(map[string]any{"instances": items})
					default:
						if r.Method == "DELETE" {
							delete(labels, strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/"), "/v0/instances/"))
							io.WriteString(w, `{"success":true}`)
						} else {
							t.Errorf("unexpected %s", r.URL.Path)
							w.WriteHeader(404)
						}
					}
				})
			}
			c.Choose = func(context.Context, func(context.Context) (SelectionData, error)) (Offer, bool, error) {
				return Offer{ID: "101", Model: Model, Dph: 0.1, Machine: 1, GPU: "RTX 3090"}, true, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err = c.UpWith(ctx, UpOptions{Additional: true}); err != nil {
				t.Fatal(err)
			}
			first := c.Selected()
			defer first.closeTunnel()
			res, err := http.Get(first.APIURL()[:len(first.APIURL())-3] + "/stream")
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			var ch [1]byte
			if _, err = io.ReadFull(res.Body, ch[:]); err != nil || ch[0] != 'a' {
				t.Fatal("stream", err)
			}
			if err = c.UpWith(ctx, UpOptions{Additional: true}); err != nil {
				t.Fatal(err)
			}
			second := c.Selected()
			defer second.closeTunnel()
			rows := c.Servers()
			if len(rows) != 2 || rows[0].ID == rows[1].ID || rows[0].API == rows[1].API || rows[0].Grafana == rows[1].Grafana {
				t.Fatal(rows)
			}
			if first.GrafanaURL() == second.GrafanaURL() || !strings.Contains(second.GrafanaURL(), fmt.Sprintf(":%d/", rows[1].Grafana)) {
				t.Fatal("Grafana target", rows)
			}
			if err = c.RemoveServer(ctx, "", false); err == nil {
				t.Fatal("ambiguous deletion accepted")
			}
			second.closeTunnel()
			if err = c.ReconnectServer(ctx, rows[1].ID); err != nil {
				t.Fatal(err)
			}
			if err = c.RemoveServer(ctx, rows[1].ID, false); err != nil {
				t.Fatal(err)
			}
			done()
			tail, err := io.ReadAll(res.Body)
			if err != nil || string(tail) != "b" {
				t.Fatalf("stream interrupted: %q %v", tail, err)
			}
			if first.serverInfo().ID != rows[0].ID || !first.tunnel().alive() {
				t.Fatal("first lost")
			}
			restored := NewPanel(rig.dir, cloud)
			restored.p = c.p
			if err = restored.RefreshServers(ctx); err != nil {
				t.Fatal(err)
			}
			rr := restored.Servers()
			if len(rr) != 2 || rr[0].ID != rows[0].ID || rr[0].API != rows[0].API || rr[1].ID != "" || rr[1].API != rows[1].API {
				t.Fatal(rr)
			}
			first.tasks.Wait()
			second.tasks.Wait()
		})
	}
}

func TestZCodeMigratesToSingleProvider(t *testing.T) {
	raw := []byte(`{
		"schemaVersion": 2,
		"config": {
			"providerOrder": ["llms-vast", "llms-quickpod", "llms-vast-2", "private"],
			"providerConfigRules": {
				"providerRules": [
					{"providerId": "llms-vast", "providerName": "LLMS · Vast", "enabled": true, "config": {"api": {"baseUrl": "http://127.0.0.1:8080/v1"}}},
					{"providerId": "llms-quickpod", "providerName": "LLMS · QuickPod", "enabled": true, "config": {"api": {"baseUrl": "http://127.0.0.1:8081/v1"}}},
					{"providerId": "llms-vast-2", "providerName": "Vast · Сервер 2", "enabled": true, "config": {"api": {"baseUrl": "http://127.0.0.1:8082/v1"}}},
					{"providerId": "private", "config": {"custom": true}}
				]
			},
			"modelConfigRules": {
				"providerModelRules": [
					{"providerId": "llms-vast", "modelId": "sc117-abliterated-iq3_xxs", "config": {"enabled": true}},
					{"providerId": "llms-quickpod-2", "modelId": "sc117-abliterated-iq3_xxs", "config": {"enabled": true}},
					{"providerId": "llms", "modelId": "sc117-abliterated-iq3_xxs", "config": {"enabled": true}},
					{"providerId": "llms", "modelId": "qwen4-gsq-rco-iq3xxs-uncensored", "config": {"enabled": true, "optionSpecs": {"reasoningLevel": {"values": ["low", "high"], "map": "{ \"reasoning_effort\": reasoningLevel }"}}}},
					{"modelId": "qwen4-gsq-rco-iq3xxs-uncensored", "config": {"enabled": true}}
				]
			},
			"defaultModelSelection": {"providerId": "private", "options": {"reasoningLevel": "high"}}
		}
	}`)
	const baseURL = "http://127.0.0.1:18011/v1"
	const apiKey = "llms-test-key-123"

	check := func(input []byte) {
		t.Helper()
		b, err := updateZCodeRouter(input, baseURL, apiKey)
		if err != nil {
			t.Fatal(err)
		}
		again, err := updateZCodeRouter(b, baseURL, apiKey)
		if err != nil || string(again) != string(b) {
			t.Fatal("sync not idempotent", err)
		}
		for _, legacy := range []string{"llms-vast", "llms-vast-2", "llms-quickpod", "llms-quickpod-2", "sc117-abliterated-iq3_xxs"} {
			if strings.Contains(string(b), `"`+legacy+`"`) {
				t.Fatalf("legacy provider or removed model %s still present after migration", legacy)
			}
		}
		var oldDoc, newDoc map[string]any
		_ = json.Unmarshal(input, &oldDoc)
		_ = json.Unmarshal(b, &newDoc)
		oldCfg, newCfg := oldDoc["config"].(map[string]any), newDoc["config"].(map[string]any)
		providerRows := newCfg["providerConfigRules"].(map[string]any)["providerRules"].([]any)
		modelRows := newCfg["modelConfigRules"].(map[string]any)["providerModelRules"].([]any)

		llmsCount := 0
		for _, row := range providerRows {
			r := row.(map[string]any)
			if r["providerId"] != RouterProviderID {
				continue
			}
			llmsCount++
			cfg := r["config"].(map[string]any)
			api := cfg["api"].(map[string]any)
			if api["type"] != "openai-chat-completions" || api["baseUrl"] != baseURL || cfg["access"].(map[string]any)["apiKey"] != apiKey {
				t.Fatalf("unexpected router provider config: %+v", cfg)
			}
		}
		if llmsCount != 1 {
			t.Fatalf("expected 1 llms provider, got %d", llmsCount)
		}

		for _, model := range []string{
			"qwen4-gsq-rco-iq3xxs-uncensored",
			"mistral5-nano-95b-ultra",
			"muse-glimmer-1.5-30b-uncensored",
		} {
			count := 0
			for _, row := range modelRows {
				r := row.(map[string]any)
				if r["providerId"] != RouterProviderID || r["modelId"] != model {
					continue
				}
				count++
				cfg := r["config"].(map[string]any)
				props := cfg["properties"].(map[string]any)
				if props["contextWindow"] != float64(262144) || props["supportsToolCall"] != true || props["inputFormat"].(map[string]any)["supportsImage"] != true {
					t.Fatal("capabilities", model)
				}
				opts := cfg["optionSpecs"].(map[string]any)
				if _, hasSlider := opts["reasoningLevel"]; hasSlider {
					t.Fatalf("%s must not expose reasoningLevel slider in ZCode: %#v", model, opts)
				}
			}
			if count != 1 {
				t.Fatal("model count", model, count)
			}
		}

		// Preserve third-party providers and global defaultModelSelection.
		if oldPR, ok := oldCfg["providerConfigRules"].(map[string]any); ok {
			if rows, ok := oldPR["providerRules"].([]any); ok {
				for _, row := range rows {
					id, _ := row.(map[string]any)["providerId"].(string)
					if id != RouterProviderID && !isLegacyZCodeProvider(id) && !slices.ContainsFunc(providerRows, func(x any) bool { return reflect.DeepEqual(x, row) }) {
						t.Fatal("unmanaged provider changed:", id)
					}
				}
			}
		}
		if oldSel, ok := oldCfg["defaultModelSelection"].(map[string]any); ok {
			oldPID, _ := oldSel["providerId"].(string)
			newSel, _ := newCfg["defaultModelSelection"].(map[string]any)
			if isLegacyZCodeProvider(oldPID) {
				if newSel["providerId"] != RouterProviderID {
					t.Fatalf("legacy defaultModelSelection provider %q did not migrate to %q", oldPID, RouterProviderID)
				}
			} else {
				op, _ := json.Marshal(oldSel)
				np, _ := json.Marshal(newSel)
				if string(op) != string(np) {
					t.Fatal("changed unmanaged selected model")
				}
			}
		}
	}

	check(raw)
	if path, e := zPath(); e == nil {
		if b, e := os.ReadFile(path); e == nil {
			check(b)
		}
	}
}

func TestFleetMigratesLegacyPending(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := NewPanel(rig.dir, CloudQuickPod)
	adapter := c.p.(*QuickPod)
	adapter.Base = rig.srv.URL
	original := State{Provider: "quickpod", ID: "one", Model: Model, HostKey: "pinned", Pending: []Rented{{ID: "two", Model: Model}, {ID: "three", Model: Model}}}
	if err := writeJSON(c.path("state.json"), original); err != nil {
		t.Fatal(err)
	}
	var pods []Pod
	for _, id := range []string{"one", "two", "three"} {
		pods = append(pods, Pod{UUID: id, Name: Label + "-legacy"})
	}
	var networkErr error
	c.p = hookedProvider{Provider: adapter, pods: func(context.Context) ([]Pod, error) { return pods, networkErr }}
	if err := c.RefreshServers(context.Background()); err != nil {
		t.Fatal(err)
	}
	rows := c.Servers()
	if len(rows) != 3 || rows[0].ID != "one" || rows[1].ID != "two" || rows[2].ID != "three" || c.Selected().st.HostKey != "pinned" {
		t.Fatal(rows)
	}
	networkErr = errors.New("offline")
	if err := c.RefreshServers(context.Background()); err == nil {
		t.Fatal("failed inventory hidden")
	}
	for _, s := range c.Servers() {
		if s.ID == "" || s.Phase != "unverified" {
			t.Fatal(s)
		}
	}
	networkErr = nil
	if err := c.RefreshServers(context.Background()); err != nil || len(c.Servers()) != 3 {
		t.Fatal(err)
	}
}
func TestUnknownRentalBlocksNextPurchase(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := NewPanel(rig.dir, CloudQuickPod)
	c.p.(*QuickPod).Base = rig.srv.URL
	if err := writeJSON(c.path("state.json"), State{Provider: "quickpod", Operation: Label + "-ambiguous", Model: Model}); err != nil {
		t.Fatal(err)
	}
	if err := c.UpWith(context.Background(), UpOptions{Additional: true, Cheapest: true}); err == nil {
		t.Fatal("duplicate allowed")
	}
	if len(rig.fake.rented) > 0 {
		t.Fatal("paid request repeated")
	}
}
func TestNearOffersListEveryMismatch(t *testing.T) {
	bad := Offer{ID: "test", Machine: 1, Provider: "quickpod", GPU: "RTX 3090", GPUs: 1, VRAMMiB: 24576, RAM: 24, Threads: 24, CPU: "EPYC", CUDA: 13, Inet: 82.5, FreeDisk: 500, DirectPorts: 5, Reliability: 95, Dph: .3}
	result := FilterOffers([]Offer{bad}, nil)
	if len(result.Offers) != 0 || len(result.Nearest) != 1 || len(result.Nearest[0].Reasons) != 2 || !slices.Contains(result.Nearest[0].Reasons, "сеть < 300 Мбит/с") {
		t.Fatal(result)
	}
}

func TestZCodeDefersAndBacksUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "provider_config.json")
	raw := []byte(`{"schemaVersion":2,"config":{"providerOrder":["llms-vast"],"providerConfigRules":{"providerRules":[{"providerId":"llms-vast","config":{}}]}}}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	const routerURL = "http://127.0.0.1:18011/v1"
	const key = "llms-key-test"

	open := true
	running := func() bool { return open }
	pending, changed, err := SyncZCodeRouterFile(path, routerURL, key, running)
	if err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(path)
	if string(saved) != string(raw) || !pending || changed {
		t.Fatal("modified open configuration or wrong pending flag")
	}
	open = false
	for i := range 2 {
		pending, changed, err = SyncZCodeRouterFile(path, routerURL, key, running)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && (!changed || pending) {
			t.Fatalf("first sync expected changed=true pending=false, got changed=%v pending=%v", changed, pending)
		}
		if i == 1 && (changed || pending) {
			t.Fatalf("second sync should be no-op, got changed=%v pending=%v", changed, pending)
		}
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "provider_config.before-router-*.json"))
	if len(backups) != 1 {
		t.Fatalf("wrong backup count: %v", backups)
	}
	previous, err := os.ReadFile(backups[0])
	if err != nil || string(previous) != string(raw) {
		t.Fatal("invalid backup", err)
	}
	final, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(final), routerURL) || strings.Contains(string(final), `"llms-vast"`) {
		t.Fatalf("unexpected final ZCode config: %s", string(final))
	}
}

func TestParallelRentSameCloud(t *testing.T) {
	rig := newRig(t, "", "downloading 1 из 28 ГБ")
	c := NewPanel(rig.dir, CloudQuickPod)
	cfg := c.Config()
	cfg.Key = "local-test"
	cfg.Template = "tpl-1"
	base := 15000 + (os.Getpid()%2000)*8
	for !portsFree(base, base+1) || !portsFree(base+2, base+3) {
		base += 4
	}
	cfg.LocalPort, cfg.GrafanaPort = base, base+1
	cfg.UsdRub = 83
	cfg.RateDate = time.Now().Format("02.01.2006")
	c.setConfig(cfg)
	c.poll = time.Millisecond
	c.rates = rig.srv.URL + "/rate"
	c.Choose = func(context.Context, func(context.Context) (SelectionData, error)) (Offer, bool, error) {
		return Offer{ID: "101", Model: Model, Dph: 0.1, Machine: 1, GPU: "RTX 3090"}, true, nil
	}

	signer, _, err := loadKey(c.path("ssh_key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	releaseReady := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(releaseReady) }) }
	defer unblock()

	firstBooting := make(chan struct{}, 4)
	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"data":[{"id":%q}]}`, Model)
	}))
	defer engine.Close()

	addr := sshd(t, signer.PublicKey(), strings.TrimPrefix(engine.URL, "http://"), func(cmd string) string {
		if strings.HasPrefix(cmd, "cat /opt/llm/state") {
			select {
			case firstBooting <- struct{}{}:
			default:
			}
			select {
			case <-releaseReady:
				return "ready\n"
			case <-time.After(10 * time.Millisecond):
				return "downloading 1 из 28 ГБ\n"
			}
		}
		return "OK\n"
	})
	_, port, _ := net.SplitHostPort(addr)
	q := c.p.(*QuickPod)
	q.Base, q.Pause = rig.srv.URL, time.Millisecond
	rig.fake.sshPort = port

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Launch first rental; it stays blocked in waitReady until releaseReady is closed.
	err1 := make(chan error, 1)
	go func() {
		err1 <- c.UpWith(ctx, UpOptions{Additional: true})
	}()
	select {
	case <-firstBooting:
	case e := <-err1:
		t.Fatalf("first rent exited early: %v", e)
	case <-time.After(5 * time.Second):
		t.Fatal("first rent did not reach waitReady")
	}

	// Launch second rental in the SAME cloud WITHOUT waiting for the first to finish waitReady.
	err2 := make(chan error, 1)
	go func() {
		err2 <- c.UpWith(ctx, UpOptions{Additional: true})
	}()

	// Wait until both rentals are registered on distinct slots.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(c.Servers()) >= 2 && c.Servers()[0].ID != "" && c.Servers()[1].ID != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	srvs := c.Servers()
	if len(srvs) < 2 || srvs[0].ID == "" || srvs[1].ID == "" || srvs[0].ID == srvs[1].ID {
		t.Fatalf("second parallel rent did not start while first was booting: %+v", srvs)
	}

	unblock()
	if e := <-err1; e != nil {
		t.Fatalf("first rent failed: %v", e)
	}
	if e := <-err2; e != nil {
		t.Fatalf("second rent failed: %v", e)
	}
	_ = c.RemoveServer(ctx, "", true)
}

func TestFleetFailedUpPreservesModelAndDismissesCleanly(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := NewPanel(rig.dir, CloudVast)
	cfg := c.Config()
	cfg.Key = "local-test"
	cfg.UsdRub = 83
	cfg.RateDate = time.Now().Format("02.01.2006")
	c.setConfig(cfg)
	c.poll = time.Millisecond
	c.rates = rig.srv.URL + "/rate"

	var podsErr bool
	var mu sync.Mutex
	c.p = testVast(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		failPods := podsErr
		mu.Unlock()
		switch r.URL.Path {
		case "/v0/users/current/":
			io.WriteString(w, `{"credit":10}`)
		case "/v0/bundles/":
			io.WriteString(w, `{"offers":[]}`)
		case "/v1/instances/":
			if failPods {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"error":"cloud offline"}`)
				return
			}
			io.WriteString(w, `{"instances":[]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := context.Background()
	err := c.UpWith(ctx, UpOptions{Model: profiles.MuseGlimmer, OfferID: "57742156", Wait: true})
	if err == nil || !strings.Contains(err.Error(), "57742156") {
		t.Fatalf("expected missing offer error for 57742156, got: %v", err)
	}

	rows := c.Servers()
	if len(rows) != 1 {
		t.Fatalf("expected 1 slot, got %d", len(rows))
	}
	if rows[0].Model != profiles.MuseGlimmer || rows[0].ModelLabel != "Muse Glimmer 1.5 30B Uncensored" {
		t.Fatalf("failed launch must preserve requested model, got model=%q label=%q", rows[0].Model, rows[0].ModelLabel)
	}
	if rows[0].ID != "" || rows[0].Phase != "error" || !strings.Contains(rows[0].Message, "57742156") {
		t.Fatalf("unexpected failed slot state: %+v", rows[0])
	}

	// Daemon restart must clear unrented persisted error instead of resurrecting a ghost error card.
	restarted := NewPanel(rig.dir, CloudVast)
	restarted.p = c.p
	if err := restarted.RefreshServers(ctx); err != nil {
		t.Fatal(err)
	}
	rr := restarted.Servers()
	if len(rr) != 1 || rr[0].Phase != "off" || rr[0].Message != "" {
		t.Fatalf("unrented launch error resurrected after restart: %+v", rr)
	}

	// Re-trigger error and verify dismissing slot-1 works immediately even when the cloud API is offline.
	if err := c.UpWith(ctx, UpOptions{Model: profiles.MuseGlimmer, OfferID: "57742156", Wait: true}); err == nil {
		t.Fatal("expected second missing offer error")
	}
	mu.Lock()
	podsErr = true
	mu.Unlock()
	if err := c.RemoveServer(ctx, "slot-1", false); err != nil {
		t.Fatalf("dismissing unrented error slot failed: %v", err)
	}
	rows = c.Servers()
	if len(rows) != 1 || rows[0].Phase != "off" || rows[0].Message != "" {
		t.Fatalf("slot was not cleared after dismiss: %+v", rows)
	}
}

func TestFleetInventoryErrorDoesNotSpawnGhostIdleSlot(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := NewPanel(rig.dir, CloudQuickPod)
	adapter := c.p.(*QuickPod)
	adapter.Base = rig.srv.URL
	c.p = hookedProvider{
		Provider: adapter,
		pods: func(context.Context) ([]Pod, error) {
			return nil, errors.New("HTTP 403: доступ временно ограничен защитой провайдера")
		},
	}

	ctx := context.Background()
	if err := c.RefreshServers(ctx); err == nil {
		t.Fatal("expected inventory refresh error")
	}
	rows := c.Servers()
	if len(rows) != 1 {
		t.Fatalf("expected 1 idle slot, got %+v", rows)
	}
	if rows[0].ID != "" || rows[0].Phase != "off" {
		t.Fatalf("idle slot must stay off during inventory error instead of spawning ghost card: %+v", rows[0])
	}
	rep := c.StatusReport(ctx, true, os.Getpid())
	if !strings.Contains(rep.InventoryError, "HTTP 403") {
		t.Fatalf("expected cloud-level InventoryError in StatusReport, got %q", rep.InventoryError)
	}
}

func TestFleetBlockedHostHiddenFromOwnerOffersReport(t *testing.T) {
	rig := newRig(t, "", "ready")
	c := NewPanel(rig.dir, CloudVast)
	cfg := c.Config()
	cfg.Key = "local-test"
	cfg.UsdRub = 83
	cfg.RateDate = time.Now().Format("02.01.2006")
	c.setConfig(cfg)
	c.rates = rig.srv.URL + "/rate"

	c.p = testVast(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0/users/current/":
			io.WriteString(w, `{"credit":10}`)
		case "/v1/instances/":
			io.WriteString(w, `{"instances":[]}`)
		case "/v0/bundles/":
			io.WriteString(w, `{"offers":[
				{"id":"57742156","machine_id":41789,"gpu_name":"RTX 3090","num_gpus":1,"gpu_ram":24576,"cpu_ram":64000,"cpu_cores_effective":16,"cpu_name":"AMD EPYC","cuda_max_good":13.0,"compute_cap":860,"inet_down":800,"reliability":0.99,"disk_space":200,"direct_port_count":5,"dph_total":0.20,"geolocation":"Utah, US"},
				{"id":"67886299","machine_id":99999,"gpu_name":"RTX 3090","num_gpus":1,"gpu_ram":24576,"cpu_ram":64000,"cpu_cores_effective":16,"cpu_name":"AMD EPYC","cuda_max_good":13.0,"compute_cap":860,"inet_down":800,"reliability":0.99,"disk_space":200,"direct_port_count":5,"dph_total":0.22,"geolocation":"Germany, DE"}
			]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	ctx := context.Background()
	if err := c.RefreshServers(ctx); err != nil {
		t.Fatal(err)
	}
	// Block broken machine 41789 on slot-1 (just as failMachine does at runtime), leaving owner.st.Blocked untouched.
	slot1 := c.Selected()
	slot1.mu.Lock()
	slot1.blockLocked(41789, false, "битый хост облака: CDI")
	slot1.mu.Unlock()

	rep, err := c.OffersReport(ctx, "", profiles.MuseGlimmer, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Offers) != 1 || rep.Offers[0].Machine != 99999 {
		t.Fatalf("blocked host 41789 leaked into owner OffersReport: %+v", rep.Offers)
	}
	if len(rep.Rejected) != 1 || rep.Rejected[0].Machine != 41789 || !strings.Contains(rep.Rejected[0].Reason, "заблокирована") {
		t.Fatalf("expected machine 41789 in rejected offers as blocked, got: %+v", rep.Rejected)
	}
	st := c.StatusReport(ctx, true, os.Getpid())
	if st.BlockedCount != 1 {
		t.Fatalf("expected BlockedCount=1 across fleet, got %d", st.BlockedCount)
	}
}
