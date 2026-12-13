package cli

import (
	"bytes"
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

func TestCLIControlBridgeAndCommands(t *testing.T) {
	dir := t.TempDir()
	apiPort := freeTCPPort(t)
	grafanaPort := freeTCPPort(t)
	const secretKey = "vast-super-secret-cli-key-999"

	engine := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"object":"list","data":[{"id":"sc117-abliterated-iq3_xxs"}]}`)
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
				{"id":502,"machine_id":12,"dph_total":0.15,"gpu_name":"RTX 3090","gpu_ram":24576,"cpu_ram":32000,"cpu_cores_effective":16,"cpu_name":"AMD Ryzen 7 5700X","cuda_max_good":13.0,"compute_cap":860,"pci_gen":4,"gpu_lanes":16,"inet_down":800,"disk_space":200,"reliability":0.98,"direct_port_count":2,"num_gpus":1,"geolocation":"DE","inet_down_cost":0.004}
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
	if err := os.WriteFile(filepath.Join(dir, "vast.config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start a live Core with StartControl to simulate a running GUI instance.
	core := app.NewPanel(dir, app.CloudVast)
	core.SetTestEndpoints(cloudSrv.URL, cloudSrv.URL+"/rate", 10*time.Millisecond)
	showCalled := false
	hideCalled := false
	closeCalled := false
	var copiedText string
	var openedTarget string
	core.OnShow = func() { showCalled = true }
	core.OnHide = func() { hideCalled = true }
	core.OnClose = func() { closeCalled = true }
	core.OnCopy = func(text string) error { copiedText = text; return nil }
	core.OnOpen = func(target string) error { openedTarget = target; return nil }

	_, err := core.EnsureLoaded()
	if err != nil {
		t.Fatal(err)
	}
	stopControl, err := core.StartControl()
	if err != nil {
		t.Fatal(err)
	}
	defer stopControl()

	runCLI := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		full := append([]string{"--dir", dir}, args...)
		code := Run(app.CloudVast, "4.2.0", full, &out, &errBuf)
		return code, out.String(), errBuf.String()
	}

	// 1. Help & Version
	if code, out, _ := runCLI("--help"); code != 0 || !strings.Contains(out, "vast-cli") {
		t.Fatalf("help failed: code=%d out=%s", code, out)
	}

	// 1b. Open / Hide / Copy / Open-Dir / Open-Logs / Grafana GUI parity commands
	if code, out, errStr := runCLI("open"); code != 0 || !showCalled || !strings.Contains(out, "передний план") {
		t.Fatalf("open command failed: code=%d showCalled=%v err=%s out=%s", code, showCalled, errStr, out)
	}
	if code, out, errStr := runCLI("hide"); code != 0 || !hideCalled || !strings.Contains(out, "свёрнуто в трей") {
		t.Fatalf("hide command failed: code=%d hideCalled=%v err=%s out=%s", code, hideCalled, errStr, out)
	}
	if code, _, errStr := runCLI("copy-url"); code != 0 || copiedText != fmt.Sprintf("http://127.0.0.1:%d/v1", apiPort) {
		t.Fatalf("copy-url failed: code=%d copied=%q err=%s", code, copiedText, errStr)
	}
	if code, _, errStr := runCLI("copy-model"); code != 0 || copiedText != app.Model {
		t.Fatalf("copy-model failed: code=%d copied=%q err=%s", code, copiedText, errStr)
	}
	if code, _, errStr := runCLI("open-dir"); code != 0 || openedTarget != dir {
		t.Fatalf("open-dir failed: code=%d opened=%q err=%s", code, openedTarget, errStr)
	}
	if code, _, errStr := runCLI("open-logs"); code != 0 || openedTarget != filepath.Join(dir, "logs") {
		t.Fatalf("open-logs failed: code=%d opened=%q err=%s", code, openedTarget, errStr)
	}
	if code, out, errStr := runCLI("grafana", "--url-only"); code != 0 || strings.TrimSpace(out) != fmt.Sprintf("http://127.0.0.1:%d/d/llm-metrics", grafanaPort) {
		t.Fatalf("grafana failed: code=%d opened=%q err=%s", code, openedTarget, errStr)
	}

	// 1c. PhotoCraft-style `commands` registry inspection
	code, out, errStr := runCLI("commands", "--json")
	if code != 0 {
		t.Fatalf("commands --json failed: code=%d err=%s", code, errStr)
	}
	var cmdList []app.CommandInfo
	if err := json.Unmarshal([]byte(out), &cmdList); err != nil || len(cmdList) < 15 {
		t.Fatalf("unexpected commands registry: len=%d err=%v", len(cmdList), err)
	}

	// 1d. PhotoCraft-style `run --cmd <id> [--params <json>]`
	code, out, errStr = runCLI("run", "--cmd", "rate.refresh", "--cmd", "clipboard.copyModel", "--json")
	if code != 0 || !strings.Contains(out, `"command": "rate.refresh"`) || !strings.Contains(out, app.Model) {
		t.Fatalf("run multi-cmd failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 2. Config get & set (must redact secret key)
	code, out, errStr = runCLI("config", "get", "--json")
	if code != 0 || strings.Contains(out, secretKey) {
		t.Fatalf("config get leaked key or failed: code=%d err=%s out=%s", code, errStr, out)
	}
	var cfgRep app.ConfigReport
	if err := json.Unmarshal([]byte(out), &cfgRep); err != nil || !cfgRep.KeySet || cfgRep.LocalPort != apiPort {
		t.Fatalf("unexpected config report: %+v (%v)", cfgRep, err)
	}

	// 3. Up without arguments when no machine exists must refuse to rent
	if code, _, errStr := runCLI("up"); code != 2 || !strings.Contains(errStr, "--cheapest") {
		t.Fatalf("bare up must require explicit offer or --cheapest: code=%d err=%s", code, errStr)
	}

	// 4. Offers report directly via Core wired to mock server
	offersRep, err := core.OffersReport(t.Context(), "", "", 10, true)
	if err != nil || offersRep.AcceptedCount != 1 || offersRep.RejectedCount != 1 || len(offersRep.Rejected) != 1 {
		t.Fatalf("OffersReport mismatch: %+v err=%v", offersRep, err)
	}

	selected, err := core.OffersReport(t.Context(), "", profiles.GSQDFlash2, 10, true)
	if err != nil || len(selected.Offers) != 1 || selected.Offers[0].DownloadUSD >= offersRep.Offers[0].DownloadUSD || !strings.Contains(selected.Offers[0].Benchmark, "363") {
		t.Fatalf("model-specific offer price and speed: %+v, %v", selected, err)
	}
	if code, _, errStr := runCLI("up", "--model="); code != 2 || !strings.Contains(errStr, "пустой ID модели") {
		t.Fatalf("empty --model= must fail with exit 2: code=%d err=%s", code, errStr)
	}

	// 5. Up --cheapest --wait via live control bridge
	code, out, errStr = runCLI("up", "--cheapest", "--wait")
	if code != 0 {
		t.Fatalf("up --cheapest --wait failed: code=%d err=%s out=%s", code, errStr, out)
	}
	if !strings.Contains(out, "[ready]") {
		t.Fatalf("expected [ready] in progress output, got:\n%s", out)
	}

	// Adding another server is available while the first is running.
	code, out, _ = runCLI("commands", "--filter", "servers.add", "--json")
	if code != 0 || !strings.Contains(out, "servers.add") {
		t.Fatalf("missing add command: %s", out)
	}
	if code, out, errStr = runCLI("grafana", "--instance", "777"); code != 0 || openedTarget != fmt.Sprintf("http://127.0.0.1:%d/d/llm-metrics", grafanaPort) {
		t.Fatalf("Grafana: %s %s", out, errStr)
	}

	// 6. Status via live control bridge
	code, out, errStr = runCLI("status", "--json")
	if code != 0 || strings.Contains(out, secretKey) {
		t.Fatalf("status failed: code=%d err=%s", code, errStr)
	}
	var statusRep app.StatusReport
	if err := json.Unmarshal([]byte(out), &statusRep); err != nil {
		t.Fatal(err)
	}
	if !statusRep.GUI || statusRep.Phase != "ready" || !statusRep.Tunnel || !statusRep.APIReady || len(statusRep.Machines) != 1 {
		t.Fatalf("unexpected live status: %+v", statusRep)
	}

	// 7. SSH & RemoteLogs via live control bridge
	code, out, errStr = runCLI("ssh", "nvidia-smi")
	if code != 0 || !strings.Contains(out, "exec-ok: nvidia-smi") {
		t.Fatalf("ssh failed: code=%d err=%s out=%s", code, errStr, out)
	}
	code, out, errStr = runCLI("remote-logs", "--tail", "5")
	if code != 0 || !strings.Contains(out, "=== /opt/llm/state ===") {
		t.Fatalf("remote-logs failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 8. Logs command
	code, out, errStr = runCLI("logs", "--tail", "10")
	if code != 0 || !strings.Contains(out, "vast-") {
		t.Fatalf("logs failed: code=%d err=%s out=%s", code, errStr, out)
	}

	// 9. Down via live control bridge
	code, out, errStr = runCLI("down")
	if code != 0 || !strings.Contains(out, "[off]") {
		t.Fatalf("down failed: code=%d err=%s out=%s", code, errStr, out)
	}
	if v := core.Selected().View(); v.Phase != "off" || len(v.Machines) != 0 || v.Tunnel {
		t.Fatalf("core after down: %+v", v)
	}

	// 10. Stdio JSON-lines RPC server (`serveStdio`)
	rpcIn := strings.NewReader(`{"id":1,"method":"clipboard.copyModel","params":{}}` + "\n")
	var rpcOut bytes.Buffer
	if code := serveStdio(t.Context(), dir, app.CloudVast, rpcIn, &rpcOut); code != 0 || !strings.Contains(rpcOut.String(), `"ok":true`) {
		t.Fatalf("serveStdio failed: code=%d out=%s", code, rpcOut.String())
	}

	// 11. Quit command
	code, _, errStr = runCLI("quit")
	if code != 0 {
		t.Fatalf("quit failed: code=%d err=%s", code, errStr)
	}
	time.Sleep(80 * time.Millisecond)
	if !closeCalled {
		t.Fatal("expected quit command to trigger OnClose")
	}
}
