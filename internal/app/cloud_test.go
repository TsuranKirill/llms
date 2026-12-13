package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCloudProfilesKeepSeparateFiles(t *testing.T) {
	dir := t.TempDir()
	for _, cloud := range []Cloud{CloudVast, CloudQuickPod} {
		c := NewCloud(dir, cloud)
		if hint := c.loadConfig(); !strings.Contains(hint, string(cloud)+".config.json") {
			t.Fatal(hint)
		}
		cfg := c.Config()
		cfg.Key = "test-" + string(cloud)
		cfg.Template = "template"
		c.setConfig(cfg)
		c.st.ID = "id-" + string(cloud)
		c.saveState()
		c.Log("profile check")
		raw, err := os.ReadFile(c.path("config.json"))
		if err != nil {
			t.Fatal(err)
		}
		otherKey := "quickpod_api_key"
		if cloud == CloudQuickPod {
			otherKey = "vast_api_key"
		}
		if !strings.Contains(string(raw), cloud.KeyName()) || strings.Contains(string(raw), otherKey) || cloud == CloudVast && strings.Contains(string(raw), "quickpod_template_uuid") {
			t.Fatal("mixed config profiles")
		}
		again := NewCloud(dir, cloud)
		again.loadConfig()
		again.loadState()
		if again.Config().Key != cfg.Key || again.st.ID != c.st.ID || again.st.Provider != string(cloud) {
			t.Fatal("profile round trip")
		}
		port, grafana := 8080, 3001
		if cloud == CloudQuickPod {
			port, grafana = 8081, 3002
		}
		if cfg.LocalPort != port || cfg.GrafanaPort != grafana {
			t.Fatal("default ports")
		}
		files, _ := filepath.Glob(filepath.Join(dir, "logs", string(cloud)+"-*.log"))
		if len(files) != 1 {
			t.Fatal("log profile")
		}
	}
}

func TestAPIErrorRedactsSecretKeys(t *testing.T) {
	const vastSecret = "vast-super-secret-token-123"
	v := testVast(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid token "+vastSecret, http.StatusUnauthorized)
	})
	v.Key = func() string { return vastSecret }
	if _, err := v.Credit(context.Background()); err == nil || strings.Contains(err.Error(), vastSecret) || !strings.Contains(err.Error(), "[скрыто]") {
		t.Fatalf("Vast error leaked secret key: %v", err)
	}

	const qpSecret = "qpk-super-secret-token-456"
	q, srv := testQuickPod(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key "+qpSecret, http.StatusForbidden)
	})
	defer srv.Close()
	q.Key = func() string { return qpSecret }
	if _, err := q.Credit(context.Background()); err == nil || strings.Contains(err.Error(), qpSecret) || !strings.Contains(err.Error(), "[скрыто]") {
		t.Fatalf("QuickPod error leaked secret key: %v", err)
	}
}

func TestReadOnlyOperationsNeverCallRentOrDestroy(t *testing.T) {
	bank := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, bankXML("81,97"))
	}))
	defer bank.Close()

	for _, cloud := range []Cloud{CloudVast, CloudQuickPod} {
		t.Run(string(cloud), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut || r.Method == http.MethodDelete ||
					strings.Contains(r.URL.Path, "asks") ||
					strings.Contains(r.URL.Path, "createpod") ||
					strings.Contains(r.URL.Path, "destroypod") {
					t.Fatalf("forbidden mutating call %s %s", r.Method, r.URL.Path)
				}
				switch r.URL.Path {
				case "/v0/users/current/", "/update/api/me":
					io.WriteString(w, `{"credit":7.5}`)
				case "/v1/instances/":
					io.WriteString(w, `{"success":true,"instances":[]}`)
				case "/update/api/gpu_pods":
					io.WriteString(w, `[]`)
				case "/v0/bundles/":
					io.WriteString(w, `{"offers":[{"id":101,"machine_id":1,"dph_total":0.22,"gpu_name":"RTX 3090","gpu_ram":24576,"cpu_ram":64000,"cpu_cores_effective":16,"cpu_name":"AMD EPYC","cuda_max_good":13.0,"compute_cap":860,"inet_down":500,"disk_space":150,"reliability":0.95,"direct_port_count":1,"num_gpus":1,"inet_down_cost":0.004}]}`)
				case "/rentable":
					io.WriteString(w, `[{"id":6302335,"machines_id":40,"gpu_type":"NVIDIA GeForce RTX 3090","hourly_cost":0.18,"gpu_vram":24576,"memory":31,"cpus":12,"num_gpus":1,"occupied":false,"_machines":{"cpu_name":"AMD Ryzen 9 5900X","inet_down":500,"avail_disk_space":500,"reliability":98,"max_cuda":"13.2","direct_port_count":4}}]`)
				default:
					t.Fatalf("unexpected path %s %s", r.Method, r.URL.Path)
				}
			}))
			defer srv.Close()

			c := NewCloud(t.TempDir(), cloud)
			cfg := c.Config()
			cfg.Key = "key-" + string(cloud)
			cfg.Template = "tpl-1"
			c.setConfig(cfg)
			c.rates = bank.URL
			if cloud == CloudVast {
				vp := newVast(func() string { return cfg.Key }, func(string, ...any) {})
				vp.Base = srv.URL
				c.p = vp
			} else {
				qp := newQuickPod(func() string { return cfg.Key }, func(string, ...any) {})
				qp.Base = srv.URL
				c.p = qp
			}

			c.Startup()
			c.tasks.Wait()
			c.Tick()
			c.tasks.Wait()

			d, err := c.selection(context.Background())
			if err != nil {
				t.Fatalf("selection failed: %v", err)
			}
			if d.Credit == nil || *d.Credit != 7.5 || d.Rate != 81.97 {
				t.Fatalf("unexpected selection data: %+v", d)
			}
			if cloud == CloudQuickPod {
				if len(d.List.Offers) != 0 || d.List.Rejected != 1 || !strings.Contains(d.RejectionsText(), "Оперативная память: меньше 62 ГиБ") {
					t.Fatalf("QuickPod rejection summary mismatch: %s", d.RejectionsText())
				}
			} else {
				if len(d.List.Offers) != 1 || len(d.Rows(AllGPUs)) != 1 {
					t.Fatalf("Vast offers mismatch: %+v", d.List)
				}
			}
		})
	}
}

func findLocalCloudConfig(cloud Cloud) string {
	name := string(cloud) + ".config.json"
	for _, p := range []string{
		filepath.Join("..", "..", string(cloud), name),
		filepath.Join("..", "..", "..", name),
		filepath.Join("..", "..", "..", "..", string(cloud), name),
	} {
		if _, err := os.Stat(p); err == nil {
			return filepath.Clean(p)
		}
	}
	return ""
}

func TestLiveCloudAPIsReadOnly(t *testing.T) {
	if testing.Short() || (os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("LLMS_LIVE_TEST") == "") {
		t.Skip("skipping live cloud API checks in -short or CI mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var liveRate float64
	t.Run("CBR_Rate", func(t *testing.T) {
		c := NewCloud(t.TempDir(), CloudVast)
		if err := c.refreshRate(ctx); err != nil {
			t.Fatalf("CBR XML API failed: %v", err)
		}
		cfg := c.Config()
		if cfg.UsdRub < 10 || cfg.UsdRub > 500 || cfg.RateDate == "" {
			t.Fatalf("unexpected CBR rate: %.2f on %q", cfg.UsdRub, cfg.RateDate)
		}
		liveRate = cfg.UsdRub
		t.Logf("CBR rate OK: 1 USD = %.2f RUB (date %s)", cfg.UsdRub, cfg.RateDate)
	})

	t.Run("QuickPod_PublicAndAccountReadOnly", func(t *testing.T) {
		var file configFile
		if cfgPath := findLocalCloudConfig(CloudQuickPod); cfgPath != "" {
			raw, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(raw, &file); err != nil {
				t.Fatalf("quickpod.config.json parse error: %v", err)
			}
		}
		var logs []string
		q := newQuickPod(func() string { return strings.TrimSpace(file.QuickPodKey) }, func(f string, a ...any) {
			logs = append(logs, f)
		})
		offers, err := q.Offers(ctx)
		if err != nil {
			t.Fatalf("QuickPod /rentable failed: %v", err)
		}
		filtered := FilterOffers(offers, nil)
		for _, o := range filtered.Offers {
			if r := rejection(o, nil); r != "" {
				t.Fatalf("accepted offer %s has rejection %q", o.ID, r)
			}
		}
		t.Logf("QuickPod /rentable OK: raw=%d, accepted=%d, rejected=%d", len(offers), len(filtered.Offers), filtered.Rejected)

		if strings.TrimSpace(file.QuickPodKey) == "" {
			t.Skip("quickpod_api_key not found locally, skipping authenticated QuickPod checks")
		}
		if strings.TrimSpace(file.Template) == "" {
			t.Fatal("quickpod.config.json is missing quickpod_template_uuid")
		}
		credit, err := q.Credit(ctx)
		if err != nil {
			t.Fatalf("QuickPod /update/api/me failed: %v", err)
		}
		pods, err := q.Pods(ctx)
		if err != nil {
			t.Fatalf("QuickPod /update/api/gpu_pods failed: %v", err)
		}
		for _, line := range logs {
			if strings.Contains(line, file.QuickPodKey) {
				t.Fatal("QuickPod debug log leaked API key")
			}
		}
		if liveRate > 0 {
			t.Logf("QuickPod account OK: balance=%.0f RUB, active_pods=%d", credit*liveRate, len(pods))
		}
	})

	t.Run("Vast_AccountAndOffersReadOnly", func(t *testing.T) {
		cfgPath := findLocalCloudConfig(CloudVast)
		if cfgPath == "" {
			t.Skip("vast.config.json not found locally, skipping authenticated Vast checks")
		}
		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		var file configFile
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatalf("vast.config.json parse error: %v", err)
		}
		key := strings.TrimSpace(file.VastKey)
		if key == "" {
			t.Skip("vast_api_key is empty, skipping authenticated Vast checks")
		}
		var logs []string
		v := newVast(func() string { return key }, func(f string, a ...any) {
			logs = append(logs, f)
		})
		credit, err := v.Credit(ctx)
		if err != nil {
			t.Fatalf("Vast /v0/users/current/ failed: %v", err)
		}
		pods, err := v.Pods(ctx)
		if err != nil {
			t.Fatalf("Vast /v1/instances/ failed: %v", err)
		}
		offers, err := v.Offers(ctx)
		if err != nil {
			t.Fatalf("Vast /v0/bundles/ failed: %v", err)
		}
		filtered := FilterOffers(offers, nil)
		if len(filtered.Offers) == 0 {
			t.Fatal("Vast returned 0 offers passing FilterOffers")
		}
		for _, o := range filtered.Offers {
			if r := rejection(o, nil); r != "" {
				t.Fatalf("accepted Vast offer %s has rejection %q", o.ID, r)
			}
			if liveRate > 0 {
				cells := OfferCells(o, liveRate)
				if len(cells) != 12 || !strings.Contains(cells[9], "₽/ч") {
					t.Fatalf("unexpected OfferCells for %s: %v", o.ID, cells)
				}
			}
		}
		for _, line := range logs {
			if strings.Contains(line, key) {
				t.Fatal("Vast debug log leaked API key")
			}
		}
		if liveRate > 0 {
			t.Logf("Vast account OK: balance=%.0f RUB, active_instances=%d, raw_offers=%d, accepted_offers=%d, cheapest=%.1f RUB/h (%s)",
				credit*liveRate, len(pods), len(offers), len(filtered.Offers), filtered.Offers[0].Dph*liveRate, filtered.Offers[0].GPU)
		}
	})
}
