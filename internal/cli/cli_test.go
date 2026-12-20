package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/TsuranKirill/llms/internal/app"
	"github.com/TsuranKirill/llms/internal/profiles"
	"github.com/TsuranKirill/llms/internal/web"
)

func freeTCPPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func startFakeSSHD(t *testing.T, target string, onExec func(cmd string) string) string {
	t.Helper()
	_, hostKey, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hostKey)
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil
		},
	}
	cfg.AddHostKey(hostSigner)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go func() {
					for r := range reqs {
						r.Reply(true, nil)
					}
				}()
				for nc := range chans {
					ch, rq, _ := nc.Accept()
					if nc.ChannelType() == "direct-tcpip" {
						go ssh.DiscardRequests(rq)
						go func() {
							defer ch.Close()
							remote, err := net.Dial("tcp", target)
							if err != nil {
								return
							}
							defer remote.Close()
							go io.Copy(remote, ch)
							io.Copy(ch, remote)
						}()
						continue
					}
					go func() {
						for r := range rq {
							var p struct{ Cmd string }
							ssh.Unmarshal(r.Payload, &p)
							r.Reply(true, nil)
							io.WriteString(ch, onExec(p.Cmd))
							ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							ch.Close()
						}
					}()
				}
			}()
		}
	}()
	return l.Addr().String()
}

func TestCLIDaemonBridgeAndCommands(t *testing.T) {
	root := t.TempDir()
	vastDir := filepath.Join(root, "vast")
	if err := os.MkdirAll(vastDir, 0o755); err != nil {
		t.Fatal(err)
	}
	apiPort := freeTCPPort(t)
	grafanaPort := freeTCPPort(t)
	const secretKey = "vast-super-secret-cli-key-999"

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"object":"list","data":[{"id":"qwen4-gsq-rco-iq3xxs-uncensored"}]}`)
	}))
	defer engine.Close()

	sshAddr := startFakeSSHD(t, strings.TrimPrefix(engine.URL, "http://"), func(cmd string) string {
		if strings.HasPrefix(cmd, "cat /opt/llm/state") {
			return "ready\n"
		}
		return "exec-ok: " + cmd + "\n"
	})
	_, sshPort, _ := net.SplitHostPort(sshAddr)

	var mu sync.Mutex
	rented := false
	var label string
	cloudSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/rate":
			io.WriteString(w, `<ValCurs Date="22.10.2026"><Valute><CharCode>USD</CharCode><Nominal>1</Nominal><Value>81,97</Value></Valute></ValCurs>`)
		case "/v0/ssh":
			io.WriteString(w, `[]`)
		case "/v0/users/current/":
			io.WriteString(w, `{"credit":12.5}`)
		case "/v0/bundles/":
			io.WriteString(w, `{"offers":[
				{"id":501,"machine_id":11,"dph_total":0.25,"gpu_name":"RTX 3090","gpu_ram":24576,"gpu_mem_bw":936,"cpu_ram":64000,"cpu_cores_effective":16,"cpu_name":"AMD Ryzen 7 5700X","cuda_max_good":13.0,"compute_cap":860,"pci_gen":4,"gpu_lanes":16,"inet_down":800,"disk_space":200,"reliability":0.98,"direct_port_count":2,"num_gpus":1,"geolocation":"SE","inet_down_cost":0.004},
				{"id":502,"machine_id":12,"dph_total":0.15,"gpu_name":"RTX 3090","gpu_ram":24576,"cpu_ram":16000,"cpu_cores_effective":16,"cpu_name":"AMD Ryzen 7 5700X","cuda_max_good":13.0,"compute_cap":860,"pci_gen":4,"gpu_lanes":16,"inet_down":800,"disk_space":200,"reliability":0.98,"direct_port_count":2,"num_gpus":1,"geolocation":"DE","inet_down_cost":0.004}
			]}`)
		case "/v0/asks/501/":
			var body struct{ Label string }
			json.NewDecoder(r.Body).Decode(&body)
			label = body.Label
			rented = true
			io.WriteString(w, `{"success":true,"new_contract":777}`)
		case "/v1/instances/":
			if rented {
				fmt.Fprintf(w, `{"success":true,"instances":[{"id":777,"label":%q,"actual_status":"running","public_ipaddr":"127.0.0.1","machine_id":11,"gpu_name":"RTX 3090","geolocation":"SE","dph_total":0.25,"ports":{"22/tcp":[{"HostPort":%q}]}}]}`, label, sshPort)
			} else {
				io.WriteString(w, `{"success":true,"instances":[]}`)
			}
		case "/v0/instances/777/":
			rented = false
			io.WriteString(w, `{"success":true}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer cloudSrv.Close()

	cfgJSON := fmt.Sprintf(`{"vast_api_key":%q,"local_port":%d,"grafana_port":%d,"usd_rub":81.97,"usd_rub_date":"22.10.2026","autostart":false,"log_retention_days":30,"debug_log":true}`, secretKey, apiPort, grafanaPort)
	if err := os.WriteFile(filepath.Join(vastDir, "vast.config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	hub := app.NewHub(root, "5.2.0")
	vastPanel, err := hub.Panel(app.CloudVast)
	if err != nil {
		t.Fatal(err)
	}
	vastPanel.SetTestEndpoints(cloudSrv.URL, cloudSrv.URL+"/rate", 10*time.Millisecond)
	var copiedText string
	var openedTarget string
	vastPanel.OnCopy = func(text string) error { copiedText = text; return nil }
	vastPanel.OnOpen = func(target string) error { openedTarget = target; return nil }

	closed := make(chan struct{}, 1)
	srv, err := web.NewServer(hub, "127.0.0.1:0", func() {
		select {
		case closed <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close(context.Background()) })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		hub.Stop()
	})
	if err := hub.Start(ctx); err != nil {
		t.Fatal(err)
	}

	runCLI := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		full := append([]string{"--dir", root}, args...)
		code := RunUnified("5.2.0", full, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	// 1. Help & Health
	if code, out, _ := runCLI("--help"); code != 0 || !strings.Contains(out, "llms-cli") {
		t.Fatalf("help failed: code=%d out=%s", code, out)
	}
	if code, out, errStr := runCLI("health", "--json"); code != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("health failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 2. Commands registry (no legacy window/tray commands)
	code, out, errStr := runCLI("commands", "--cloud", "vast", "--json")
	if code != 0 {
		t.Fatalf("commands --json failed: code=%d err=%s", code, errStr)
	}
	if strings.Contains(out, "window.show") || strings.Contains(out, "cloud.up.dialog") {
		t.Fatalf("legacy Win32 GUI commands still present: %s", out)
	}

	// 3. Exec commands through daemon bridge (clipboard / open / rate)
	if code, _, errStr := runCLI("run", "--cloud", "vast", "--cmd", "clipboard.copyUrl", "--json"); code != 0 || copiedText != fmt.Sprintf("http://127.0.0.1:%d/v1", apiPort) {
		t.Fatalf("copyUrl failed: code=%d copied=%q err=%s", code, copiedText, errStr)
	}
	if code, _, errStr := runCLI("run", "--cloud", "vast", "--cmd", "clipboard.copyModel", "--json"); code != 0 || copiedText != app.Model {
		t.Fatalf("copyModel failed: code=%d copied=%q err=%s", code, copiedText, errStr)
	}
	if code, _, errStr := runCLI("run", "--cloud", "vast", "--cmd", "open.dir", "--json"); code != 0 || openedTarget != vastDir {
		t.Fatalf("open.dir failed: code=%d opened=%q err=%s", code, openedTarget, errStr)
	}

	// 4. Config get must redact API key
	code, out, errStr = runCLI("config", "--cloud", "vast", "get", "--json")
	if code != 0 || strings.Contains(out, secretKey) {
		t.Fatalf("config get leaked key or failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 5. Offers via daemon & model-specific pricing
	code, out, errStr = runCLI("offers", "--cloud", "vast", "--model", profiles.GSQDFlash2, "--json")
	if code != 0 || !strings.Contains(out, `"501"`) {
		t.Fatalf("offers failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 6. Up --cheapest --wait through daemon
	code, out, errStr = runCLI("up", "--cloud", "vast", "--cheapest", "--wait", "--json")
	if code != 0 {
		t.Fatalf("up --cheapest --wait failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 7. Status via daemon must show ready machine & redact secret
	code, out, errStr = runCLI("status", "--cloud", "vast", "--json")
	if code != 0 || strings.Contains(out, secretKey) || !strings.Contains(out, `"ready"`) {
		t.Fatalf("status failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 8. SSH & RemoteLogs through daemon
	code, out, errStr = runCLI("ssh", "--cloud", "vast", "nvidia-smi")
	if code != 0 || !strings.Contains(out, "exec-ok: nvidia-smi") {
		t.Fatalf("ssh failed: code=%d err=%s out=%s", code, errStr, out)
	}
	code, out, errStr = runCLI("remote-logs", "--cloud", "vast", "--tail", "5")
	if code != 0 || !strings.Contains(out, "=== /opt/llm/state ===") {
		t.Fatalf("remote-logs failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 9. Down through daemon
	code, out, errStr = runCLI("down", "--cloud", "vast", "--all")
	if code != 0 {
		t.Fatalf("down failed: code=%d err=%s out=%s", code, errStr, out)
	}
	if v := vastPanel.Selected().View(); v.Phase != "off" || len(v.Machines) != 0 {
		t.Fatalf("panel after down: %+v", v)
	}

	// 10. Stop command triggers server shutdown callback
	code, _, errStr = runCLI("stop")
	if code != 0 {
		t.Fatalf("stop failed: code=%d err=%s", code, errStr)
	}
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("expected stop command to trigger daemon shutdown")
	}
}

func TestOfflineRunRefusesBareUp(t *testing.T) {
	dir := t.TempDir()
	var out, errBuf bytes.Buffer
	code := Run(app.CloudVast, "5.2.0", []string{"--dir", dir, "up"}, &out, &errBuf)
	if code != 2 || !strings.Contains(errBuf.String(), "--cheapest") {
		t.Fatalf("bare offline up must exit 2: code=%d err=%s", code, errBuf.String())
	}
}
