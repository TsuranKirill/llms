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

func TestZCodeEndpointsRoundTrip(t *testing.T) {
	raw := []byte(`{"schemaVersion":2,"config":{"providerOrder":["private"],"providerConfigRules":{"providerRules":[{"providerId":"private","config":{"custom":true}}]},"defaultModelSelection":{"providerId":"private","options":{"reasoningLevel":"high"}}}}`)
	ep := []zEndpoint{{CloudVast, 1, 8080, 3001}, {CloudVast, 2, 8082, 3003}, {CloudQuickPod, 1, 8081, 3002}, {CloudQuickPod, 2, 8083, 3004}}
	check := func(raw []byte) {
		t.Helper()
		b, err := updateZCode(raw, ep)
		if err != nil {
			t.Fatal(err)
		}
		again, err := updateZCode(b, ep)
		if err != nil || string(again) != string(b) {
			t.Fatal("sync not idempotent", err)
		}
		for _, p := range ep {
			if !strings.Contains(string(b), slotID(p.cloud, p.n)) || !strings.Contains(string(b), fmt.Sprintf(":%d/v1", p.port)) {
				t.Fatal(p)
			}
		}
		var old, new map[string]any
		json.Unmarshal(raw, &old)
		json.Unmarshal(b, &new)
		oldCfg, newCfg := old["config"].(map[string]any), new["config"].(map[string]any)
		providerRows := newCfg["providerConfigRules"].(map[string]any)["providerRules"].([]any)
		modelRows := newCfg["modelConfigRules"].(map[string]any)["providerModelRules"].([]any)
		managed := map[string]bool{}
		for _, ep := range ep {
			id := slotID(ep.cloud, ep.n)
			managed[id] = true
			count := 0
			for _, row := range providerRows {
				r := row.(map[string]any)
				if r["providerId"] != id {
					continue
				}
				count++
				cfg := r["config"].(map[string]any)
				api := cfg["api"].(map[string]any)
				if api["type"] != "openai-chat-completions" || api["baseUrl"] != fmt.Sprintf("http://127.0.0.1:%d/v1", ep.port) || cfg["access"].(map[string]any)["apiKey"] != "local" {
					t.Fatal("provider", id)
				}
			}
			if count != 1 {
				t.Fatal("duplicate provider", id)
			}
			for model, levels := range map[string][]string{"qwen4-gsq-rco-iq3xxs-uncensored": {"none", "low", "high", "xhigh"}, "sc117-abliterated-iq3_xxs": {"none", "low", "medium", "high"}} {
				count = 0
				for _, row := range modelRows {
					r := row.(map[string]any)
					if r["providerId"] != id || r["modelId"] != model {
						continue
					}
					count++
					cfg := r["config"].(map[string]any)
					props := cfg["properties"].(map[string]any)
					if props["contextWindow"] != float64(262144) || props["supportsToolCall"] != true || props["inputFormat"].(map[string]any)["supportsImage"] != (model == "qwen4-gsq-rco-iq3xxs-uncensored") {
						t.Fatal("capabilities", id, model)
					}
					opts := cfg["optionSpecs"].(map[string]any)["reasoningLevel"].(map[string]any)["values"].([]any)
					for _, level := range levels {
						if !slices.Contains(opts, any(level)) {
							t.Fatal(id, model, level)
						}
					}
					if len(opts) != len(levels) {
						t.Fatal(id, model)
					}
				}
				if count != 1 {
					t.Fatal("model count", id, model, count)
				}
			}
		}
		for _, row := range oldCfg["providerConfigRules"].(map[string]any)["providerRules"].([]any) {
			id, _ := row.(map[string]any)["providerId"].(string)
			if !managed[id] && !slices.ContainsFunc(providerRows, func(x any) bool { return reflect.DeepEqual(x, row) }) {
				t.Fatal("unmanaged provider changed")
			}
		}
		op, _ := json.Marshal(old["config"].(map[string]any)["defaultModelSelection"])
		np, _ := json.Marshal(new["config"].(map[string]any)["defaultModelSelection"])
		if string(op) != string(np) {
			t.Fatal("changed selected model")
		}
	}
	check(raw)
	if path, e := zPath(); e == nil {
		if b, e := os.ReadFile(path); e == nil {
			copy := filepath.Join(t.TempDir(), "provider_config.json")
			if e = os.WriteFile(copy, b, 0600); e != nil {
				t.Fatal(e)
			}
			b, e = os.ReadFile(copy)
			if e != nil {
				t.Fatal(e)
			}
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
	bad := Offer{ID: "test", Machine: 1, Provider: "quickpod", GPU: "RTX 3090", GPUs: 1, VRAMMiB: 24576, RAM: 31, Threads: 24, CPU: "EPYC", CUDA: 13, Inet: 82.5, FreeDisk: 500, DirectPorts: 5, Reliability: 95, Dph: .3}
	result := FilterOffers([]Offer{bad}, nil)
	if len(result.Offers) != 0 || len(result.Nearest) != 1 || len(result.Nearest[0].Reasons) != 2 || !slices.Contains(result.Nearest[0].Reasons, "сеть < 300 Мбит/с") {
		t.Fatal(result)
	}
}

func TestZCodeDefersAndBacksUp(t *testing.T) {
	dir := t.TempDir()
	c := NewPanel(dir, CloudVast)
	path := filepath.Join(dir, "provider_config.json")
	raw := []byte("{\"schemaVersion\":2,\"config\":{}}")
	if real, e := zPath(); e == nil {
		if b, e := os.ReadFile(real); e == nil {
			raw = b
		}
	}
	if err := writeJSON(c.path("config.json"), map[string]int{"local_port": 18591, "grafana_port": 18592}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	open := true
	running := func() bool { return open }
	if err := c.syncZCodeFile(path, running); err != nil {
		t.Fatal(err)
	}
	saved, _ := os.ReadFile(path)
	if string(saved) != string(raw) || !c.ZCodePending() {
		t.Fatal("modified open configuration")
	}
	open = false
	for range 2 {
		if err := c.syncZCodeFile(path, running); err != nil {
			t.Fatal(err)
		}
	}
	backups, _ := filepath.Glob(filepath.Join(dir, "provider_config.before-*.json"))
	if len(backups) != 1 || c.ZCodePending() {
		t.Fatal("wrong backup count or pending flag")
	}
	previous, err := os.ReadFile(backups[0])
	if err != nil || string(previous) != string(raw) {
		t.Fatal("invalid backup", err)
	}
	final, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(final), "llms-quickpod-2") {
		t.Fatal("new rules absent", err)
	}
}
