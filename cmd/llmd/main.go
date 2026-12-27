// llmd is the only process the image starts on a rented machine: its own sshd for the app's tunnel, the monitoring
// stack, the model download, and the Strata engine with its OpenAI-compatible API on 127.0.0.1:8080.
// The app follows /opt/llm/state: downloading … | preparing | loading | ready | failed <why>.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

const (
	strataDir           = "/opt/strata"
	strataTerminalDir   = strataDir + "/terminal"
	dataDir             = "/opt/llm/data"
	logDir              = "/var/log/llm"
	stateFile           = "/opt/llm/state"
	engineURL           = "http://127.0.0.1:8080"
	defaultSamplingTemp = 0.6
	defaultSamplingTopP = 0.95
	defaultSamplingTopK = 20
	mistralSamplingTemp = 1.0
	mistralSamplingTopP = 1.0
	mistralSamplingMinP = 0.005
	museSamplingTemp    = 1.0
	museSamplingTopP    = 0.95
	museSamplingTopK    = 64
	dsv41SamplingTemp   = 1.0
	dsv41SamplingTopP   = 1.0
	// the DFlash 2 / MTP draft vocabulary (Strata's terminal/data/draft_vocab_<name>.bin): English, code and Cyrillic
	draftVocab = "cyrillic"
	// RAM kept for the Qwen4 engine and page cache before any goes to the conversation cache
	qwen4ConversationRAMFloorGiB = 36
)

// Model is a profile manifest in /opt/llm/*.json: pinned Hugging Face files and the API model name.
type Model struct {
	Name           string `json:"name"`
	Repo           string `json:"repo"`
	Revision       string `json:"revision"`
	Context        int    `json:"context"`
	Parallel       int    `json:"parallel"`                  // requests decoded at once, each with the whole context; more wait in the queue
	Weights        File   `json:"weights"`                   // main model weights (GGUF shard 1 or .strata pack)
	WeightShards   []File `json:"weight_shards,omitempty"`   // additional split GGUF shards (e.g. DeepSeek-V4.1-Flash-1214)
	PLE            File   `json:"ple,omitempty"`             // optional Qwen4 n-gram / PLE or external Engram GGUF shard
	DraftModel     File   `json:"draft_model,omitempty"`     // DFlash 2 drafter pack (Qwen4)
	ControlVector  File   `json:"control_vector,omitempty"`  // optional uncensored control vector GGUF
	MMProj         File   `json:"mmproj,omitempty"`          // optional CPU vision projector (GGUF or .strata Vision shard)
	ExpertProfile  File   `json:"expert_profile,omitempty"`  // optional prebuilt expert-profile binary
	TokenizerFiles []File `json:"tokenizer_files,omitempty"` // optional tokenizer directory files (e.g. Tekken v15 for NemoChonk)
}

type File struct {
	Repo     string `json:"repo,omitempty"`
	Revision string `json:"revision,omitempty"`
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	SHA256   string `json:"sha256"`
}

func (m Model) path(f File) string { return filepath.Join(dataDir, "model", filepath.Base(f.Name)) }

func (m Model) modelDataDir() string { return filepath.Join(dataDir, m.Name) }

func (m Model) tokenizerDir() string { return filepath.Join(m.modelDataDir(), "tokenizer") }

// strataTokenizerDir holds Strata's converted vocab.json/merges.txt/tokenizer.json.
// Never shares the HF tokenizer/ folder because nemochonk_tokenizer refuses to overwrite HF tokenizer.json.
func (m Model) strataTokenizerDir() string {
	return filepath.Join(m.modelDataDir(), "strata-tokenizer")
}

func (m Model) destPath(f File) string {
	if strings.HasPrefix(f.Name, "tokenizer/") {
		return filepath.Join(m.tokenizerDir(), filepath.Base(f.Name))
	}
	return m.path(f)
}

func (m Model) fileURL(f File) string {
	return "https://huggingface.co/" + cmp.Or(f.Repo, m.Repo) + "/resolve/" + cmp.Or(f.Revision, m.Revision) + "/" + f.Name
}

// files returns every pinned file declared in the manifest (used by manifest and upstream metadata tests).
func (m Model) files() []File {
	var list []File
	for _, f := range []File{m.Weights, m.PLE, m.DraftModel, m.ControlVector, m.MMProj, m.ExpertProfile} {
		if f.Name != "" {
			list = append(list, f)
		}
	}
	for _, f := range m.WeightShards {
		if f.Name != "" {
			list = append(list, f)
		}
	}
	for _, f := range m.TokenizerFiles {
		if f.Name != "" {
			list = append(list, f)
		}
	}
	return list
}

var engineRestarts atomic.Int64

func main() {
	log.SetFlags(log.LstdFlags | log.LUTC)
	os.MkdirAll(logDir, 0o755)
	if logFile, err := os.OpenFile(logDir+"/llmd.log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, logFile)) // the file is what Loki and Grafana show
	}
	startSSHD()
	var model Model
	selected := os.Getenv("LLMS_MODEL")
	if selected == "" {
		selected = profiles.Default
	}
	p, ok := profiles.Lookup(selected)
	if !ok {
		fail(fmt.Errorf("неизвестная модель %q", selected))
	}
	raw, err := os.ReadFile(filepath.Join("/opt/llm", p.Manifest))
	if err == nil {
		err = json.Unmarshal(raw, &model)
	}
	if err != nil {
		fail(fmt.Errorf("манифест %s: %w", p.Manifest, err))
	}
	if selected != model.Name {
		fail(fmt.Errorf("неизвестная модель %q", selected))
	}
	go serveMetrics("127.0.0.1:9101")
	startMonitoring()
	if err := bringUp(model); err != nil {
		fail(err)
	}
	select {}
}

// fail leaves the reason for the app and keeps the container (and its sshd, logs and Grafana) alive.
func fail(err error) {
	log.Print("failed: ", err)
	setState("failed " + err.Error())
	select {}
}

func setState(s string) {
	tmp := stateFile + ".tmp"
	err := os.WriteFile(tmp, []byte(s+"\n"), 0o644)
	if err == nil {
		err = os.Rename(tmp, stateFile) // atomic: the app never reads a half-written line
	}
	if err != nil {
		log.Print("state: ", err)
	}
}

// startSSHD: the container's own sshd, key-only, with the app's public key (PUBKEY_B64).
func startSSHD() {
	if err := ensureAuthorizedKey("/root/.ssh/authorized_keys", os.Getenv("PUBKEY_B64")); err != nil {
		log.Print("authorized_keys: ", err)
	}
	os.MkdirAll("/run/sshd", 0o755)
	for _, argv := range [][]string{
		{"ssh-keygen", "-A"},
		{"/usr/sbin/sshd", "-o", "PermitRootLogin=prohibit-password", "-o", "PasswordAuthentication=no", "-o", "ClientAliveInterval=30"},
	} {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Stderr = os.Stderr // sshd goes on running in the background: no pipe to wait on
		if err := cmd.Run(); err != nil {
			log.Printf("%s: %v", argv[0], err)
		}
	}
}

// ensureAuthorizedKey appends the base64-encoded public key to authorized_keys without wiping keys
// already placed there by the cloud platform or onstart script.
func ensureAuthorizedKey(path, pubKeyB64 string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	existing, _ := os.ReadFile(path)
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(pubKeyB64))
	cleanKey := strings.TrimSpace(string(key))
	if err != nil || cleanKey == "" {
		if len(bytes.TrimSpace(existing)) > 0 {
			return os.Chmod(path, 0o600)
		}
		return fmt.Errorf("PUBKEY_B64 is missing or broken: nobody will be able to log in")
	}
	for _, line := range strings.Split(string(existing), "\n") {
		if strings.TrimSpace(line) == cleanKey {
			return os.Chmod(path, 0o600)
		}
	}
	out := existing
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, []byte(cleanKey+"\n")...)
	return os.WriteFile(path, out, 0o600)
}

// keep runs a service forever: its output goes to /var/log/llm/<name>.log, an exit is logged and it starts again.
func keep(name, dir string, env []string, onExit func(), argv ...string) {
	go func() {
		for {
			out, err := os.OpenFile(filepath.Join(logDir, name+".log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				log.Printf("%s: %v", name, err)
				time.Sleep(5 * time.Second)
				continue
			}
			cmd := exec.Command(argv[0], argv[1:]...)
			cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = dir, append(os.Environ(), env...), out, out
			err = cmd.Run()
			fmt.Fprintf(out, "%s %s exited (%v), restart in 5s\n", time.Now().UTC().Format("2006-01-02 15:04:05"), name, err)
			out.Close()
			if onExit != nil {
				onExit()
			}
			time.Sleep(5 * time.Second)
		}
	}()
}

// startMonitoring: everything listens on 127.0.0.1; Grafana is reached through the app's SSH tunnel.
// Data is kept at most 3 days and disappears with the machine.
func startMonitoring() {
	const m = "/opt/monitoring"
	for _, d := range []string{"/var/lib/prometheus", "/var/lib/loki", "/var/lib/alloy", "/var/lib/grafana", m + "/dashboards",
		m + "/provisioning/alerting", m + "/provisioning/plugins"} { // Grafana logs an error for every missing provisioning directory
		os.MkdirAll(d, 0o755)
	}
	writeBoards := func(title string) bool {
		for name, board := range serverDashboards(title) {
			dest := filepath.Join(m, "dashboards", name)
			tmp := dest + ".tmp"
			if err := os.WriteFile(tmp, board, 0644); err != nil {
				log.Print("dashboard: ", err)
				return false
			}
			if err := os.Rename(tmp, dest); err != nil {
				log.Print("dashboard: ", err)
				return false
			}
		}
		return true
	}
	writeBoards("")
	go func() {
		last := ""
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			raw, err := os.ReadFile(m + "/instance-title")
			if err != nil {
				continue
			}
			title := strings.TrimSpace(string(raw))
			if title != "" && len(title) < 256 && title != last && writeBoards(title) {
				last = title
			}
		}
	}()
	// overlay is not excluded (the default excludes it), so the container's root disk is visible
	keep("node_exporter", "", nil, nil, "/opt/node_exporter/node_exporter", "--web.listen-address=127.0.0.1:9100",
		"--collector.filesystem.fs-types-exclude=^(autofs|binfmt_misc|bpf|cgroup2?|configfs|debugfs|devpts|devtmpfs|fusectl|hugetlbfs|iso9660|mqueue|nsfs|proc|procfs|pstore|rpc_pipefs|securityfs|selinuxfs|squashfs|sysfs|tracefs)$")
	keep("prometheus", "", nil, nil, "/opt/prometheus/prometheus", "--config.file="+m+"/prometheus.yml",
		"--storage.tsdb.path=/var/lib/prometheus", "--storage.tsdb.retention.time=3d", "--web.listen-address=127.0.0.1:9090")
	keep("loki", "", nil, nil, "/opt/loki/loki", "--config.file="+m+"/loki.yml")
	keep("alloy", "", nil, nil, "/opt/alloy/alloy", "run", "--server.http.listen-addr=127.0.0.1:12345", "--storage.path=/var/lib/alloy", m+"/config.alloy")
	keep("grafana", "", []string{
		"GF_SERVER_HTTP_ADDR=127.0.0.1", "GF_SERVER_HTTP_PORT=3000", "GF_PATHS_PROVISIONING=" + m + "/provisioning", "GF_PATHS_DATA=/var/lib/grafana",
		"GF_AUTH_ANONYMOUS_ENABLED=true", "GF_AUTH_ANONYMOUS_ORG_ROLE=Admin", "GF_AUTH_DISABLE_LOGIN_FORM=true", "GF_ANALYTICS_REPORTING_ENABLED=false",
		"GF_ANALYTICS_CHECK_FOR_UPDATES=false", "GF_NEWS_NEWS_FEED_ENABLED=false", "GF_USERS_DEFAULT_LANGUAGE=ru-RU", "GF_LOG_LEVEL=warn",
		"GF_DASHBOARDS_DEFAULT_HOME_DASHBOARD_PATH=" + m + "/dashboards/llm-metrics.json",
	}, nil, "/opt/grafana/bin/grafana", "server", "--homepath", "/opt/grafana")
}

// bringUp: check the machine, download and verify the model, prepare it for the engine, start the engine.
func bringUp(m Model) error {
	reqRAM := profiles.Requirements(m.Name).ContainerMinRAMGiB
	if err := checkMachine("/proc/cpuinfo", cgroupDir, "/proc/meminfo", reqRAM); err != nil {
		return err
	}
	files := m.files()
	var total int64
	for _, f := range files {
		total += f.Size
	}
	var got atomic.Int64
	stop := make(chan struct{})
	go func() { // progress for the app's window
		last, tick := int64(0), time.NewTicker(2*time.Second)
		defer tick.Stop()
		for {
			now := got.Load()
			setState(fmt.Sprintf("downloading %.1f из %.1f ГБ, %d МБ/с", float64(now)/1e9, float64(total)/1e9, (now-last)/2e6))
			last = now
			select {
			case <-stop:
				return
			case <-tick.C:
			}
		}
	}()
	jobs := make([]downloadJob, 0, len(files))
	for _, f := range files {
		jobs = append(jobs, downloadJob{URL: m.fileURL(f), Path: m.destPath(f), File: f})
	}
	if err := downloadAll(context.Background(), newDownloadClient(), jobs, &got); err != nil {
		close(stop)
		return err
	}
	close(stop)

	setState("preparing")
	if err := prepareModel(m); err != nil {
		return err
	}

	cpus := cpuLimit(cgroupDir)
	if cores := physicalCores("/proc/cpuinfo"); cores > 0 {
		cpus = min(cpus, cores)
	}
	cfg, err := json.MarshalIndent(engineConfig(m, cpus, float64(memoryLimit(cgroupDir, "/proc/meminfo"))/(1<<30)), "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile("/opt/llm/strata.json", cfg, 0o644); err != nil {
		return err
	}
	setState("loading")
	// the engine is restarted if it ever exits (CUDA error, out of memory, crash); the reason stays in strata.log
	var crashes crashLoop
	engineEnv := []string{"STRATA_NO_LARGEPAGES=1"}
	if profiles.IsQwen4(m.Name) && rtx30ExactGPU() {
		engineEnv = append(engineEnv, "STRATA_RTX30_Q4_EXACT=1")
		log.Print("RTX 30 (sm_86, >=20 GiB): включён STRATA_RTX30_Q4_EXACT=1")
	}
	keep("strata", strataTerminalDir, engineEnv, func() {
		engineRestarts.Add(1)
		// an engine that cannot start (a flag it does not know, out of memory, a CUDA error) would be restarted forever
		// while the machine is billed: after 5 exits in 10 minutes the app is told the machine failed
		if crashes.exit(time.Now()) {
			setState("failed движок падает: " + crashReason(tail(filepath.Join(logDir, "strata.log"), 8192)))
			return
		}
		setState("loading")
	},
		strataDir+"/.venv/bin/python", "-m", "serve.server", "--engine", "strata", "--config", "/opt/llm/strata.json", "--port", "8080")
	go func() { // ready once a real request is answered, not merely when the port is open
		probing := &http.Client{Timeout: 2 * time.Minute}
		probe := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"Say OK"}],"max_tokens":4,"reasoning_effort":"none"}`, m.Name)
		for ready := false; ; time.Sleep(5 * time.Second) {
			wasReady := ready
			if !ready {
				resp, err := probing.Post(engineURL+"/v1/chat/completions", "application/json", strings.NewReader(probe))
				ready = err == nil && resp.StatusCode == http.StatusOK
				if err == nil {
					resp.Body.Close()
				}
			} else if resp, err := probing.Get(engineURL + "/health"); err != nil {
				ready = false
			} else {
				resp.Body.Close()
			}
			if ready && !wasReady {
				setState("ready")
			}
		}
	}()
	return nil
}

func prepareModel(m Model) error {
	// Separate cache markers for each model and weight revision. Only a completed
	// preparation may be reused after a container restart.
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}
	markerRev := cmp.Or(m.Weights.Revision, m.Revision)
	marker := filepath.Join(dataDir, m.Name+"-"+markerRev+".ready")
	if _, err := os.Stat(marker); err == nil {
		return nil
	}
	var steps [][]string
	switch {
	case profiles.IsQwen4(m.Name):
		steps = qwen4Prep(m)
	case profiles.IsNemochonk(m.Name):
		steps = nemochonkPrep(m)
	case profiles.IsGlimmer(m.Name):
		steps = glimmerPrep(m)
	case profiles.IsDSV41(m.Name):
		steps = dsv41Prep(m)
	default:
		return fmt.Errorf("неподдерживаемая модель %q", m.Name)
	}
	prepEnv := append(os.Environ(), "LD_LIBRARY_PATH="+strataDir+"/lib:/usr/local/cuda-13.0/lib64")
	for _, argv := range steps {
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Dir = strataTerminalDir
		cmd.Env = prepEnv
		out, err := cmd.CombinedOutput()
		os.WriteFile(filepath.Join(logDir, "prepare.log"), out, 0644)
		if err != nil {
			return fmt.Errorf("подготовка весов (%s): %w: %s", filepath.Base(argv[1]), err, lastLine(out))
		}
	}
	return os.WriteFile(marker, []byte(markerRev), 0600)
}

func qwen4Prep(m Model) [][]string {
	dir := m.modelDataDir()
	trunk := dir + "/qwen4-trunk.gguf"
	const python = strataDir + "/.venv/bin/python"
	return [][]string{
		{"mkdir", "-p", dir},
		{python, "tools/qwen4_split_gguf.py", "--gguf", m.path(m.Weights), "--out", trunk},
		{python, "tools/iq_pack.py", "--gguf", trunk, "--out", dir + "/qwen4-pack", "--compat-bf16"},
	}
}

func nemochonkPrep(m Model) [][]string {
	const python = strataDir + "/.venv/bin/python"
	return [][]string{
		{python, "tools/nemochonk_tokenizer.py", "--dir", m.tokenizerDir(), "--out", m.strataTokenizerDir()},
	}
}

func glimmerPrep(m Model) [][]string {
	return [][]string{
		{strataDir + "/bin/strata-glimmer", "--export-tokenizer", m.path(m.Weights), m.strataTokenizerDir()},
	}
}

func dsv41Prep(m Model) [][]string {
	const python = strataDir + "/.venv/bin/python"
	return [][]string{
		{python, "tools/strata_tokenizer.py", "--gguf", m.path(m.Weights), "--out", m.modelDataDir()},
	}
}

func conversationCacheArgs(memGiB, floorGiB float64) []string {
	if mib := min(16384, int(memGiB-floorGiB)*1024); mib >= 4096 { // less holds barely one long conversation
		return []string{"--conversation-cache-mib", strconv.Itoa(mib), "--conversation-cache-slots", "4"}
	}
	return nil
}

// engineConfig builds the Strata serve.server JSON config tuned per model family and hardware.
func engineConfig(m Model, cpus int, memGiB float64) map[string]any {
	workers := strconv.Itoa(max(1, cpus-1))
	cfg := map[string]any{
		"cwd": strataTerminalDir, "model_name": m.Name, "lib_dirs": []string{strataDir + "/lib", "/usr/local/cuda-13.0/lib64"},
		"host": "127.0.0.1", "port": 8080, "open_browser": false, "log": logDir + "/engine.log",
		// a client that asks for more answer than the context has left (ZCode: up to 131072 tokens beside a 131K-token
		// prompt) gets the answer shortened to the room left instead of a 400 that stops its turn
		"fit_max_tokens": true,
	}
	switch {
	case profiles.IsNemochonk(m.Name):
		cfg["exe"] = strataDir + "/bin/strata-nemochonk"
		cfg["arch"] = "nemochonk"
		cfg["tokenizer"] = m.strataTokenizerDir()
		cfg["reasoning_effort"] = "max"
		// Official Mistral 5 Nano sampling contract (verified best in A/B: 3/3 AtCoder Hard, no penalties allowed by ncx).
		cfg["sampling"] = map[string]any{
			"temperature": mistralSamplingTemp,
			"top_p":       mistralSamplingTopP,
			"min_p":       mistralSamplingMinP,
		}
		// Only flags with values: ncx's parser takes the next token as the value of every flag it knows, and Strata's
		// serve appends --dmtp5/--vision/--vision-mode/--ram-gib after these. Prefix cache (12 checkpoints) and
		// auto-sized host-RAM conversation cache are on by default in Strata 0.1.96; DMTP-5 drafts lossless at T=1.0.
		cfg["args"] = []string{
			"--model", m.path(m.Weights),
			"--ctx", strconv.Itoa(m.Context),
		}
		if m.DraftModel.Name != "" {
			cfg["nemochonk_dmtp5"] = m.path(m.DraftModel)
		}
		if m.MMProj.Name != "" {
			cfg["nemochonk_vision"] = m.path(m.MMProj)
			cfg["nemochonk_vision_device"] = "cpu"
			// the CPU picture reader's weights sit in RAM: Strata keeps them out of the pinned expert budget (--ram-gib)
			cfg["nemochonk_vision_ram_gib"] = math.Round(float64(m.MMProj.Size)/(1<<30)*100) / 100
		}
	case profiles.IsGlimmer(m.Name):
		cfg["exe"] = strataDir + "/bin/strata-glimmer"
		cfg["arch"] = "muse-glimmer"
		cfg["tokenizer"] = m.strataTokenizerDir()
		cfg["reasoning_effort"] = "xhigh"
		// Official Meta Muse-Glimmer 1.5 model-card sampling (strata_control/glimmer_family.py SAMPLING_DEFAULTS).
		cfg["sampling"] = map[string]any{
			"temperature": museSamplingTemp,
			"top_p":       museSamplingTopP,
			"top_k":       museSamplingTopK,
		}
		// Explicit --kv q8_0 keeps 256K global KV at 1.73 GiB instead of auto-dropping to 4-bit q4_1 at ctx>=131K,
		// while --vision-mode cpu keeps ViT (1.91 GiB) in host RAM so 24 GiB cards stay 100% GPU-resident with chunk=1024.
		args := []string{
			"--model", m.path(m.Weights),
			"--ctx", strconv.Itoa(m.Context),
			"--parallel", strconv.Itoa(max(1, m.Parallel)),
			"--kv", "q8_0",
			"--kv-swa", "auto",
		}
		if m.DraftModel.Name != "" {
			args = append(args, "--draft", m.path(m.DraftModel))
		}
		if m.MMProj.Name != "" {
			args = append(args, "--mmproj", m.path(m.MMProj), "--vision-mode", "cpu")
		}
		cfg["args"] = args
	case profiles.IsDSV41(m.Name):
		cfg["exe"] = strataDir + "/bin/strata-dsv41"
		cfg["arch"] = "deepseek41"
		cfg["tokenizer"] = m.tokenizerDir()
		cfg["reasoning_effort"] = "max"
		// Official DeepSeek-V4.1-Flash-1214 sampling contract (strata_control/dsv41_family.py SAMPLING_DEFAULTS).
		cfg["sampling"] = map[string]any{
			"temperature": dsv41SamplingTemp,
			"top_p":       dsv41SamplingTopP,
		}
		args := []string{
			"--model", m.path(m.Weights),
			"--max-context", strconv.Itoa(m.Context),
			"--eos", "1",
		}
		if m.Parallel > 1 {
			args = append(args, "--parallel", strconv.Itoa(m.Parallel))
		}
		if m.PLE.Name != "" {
			args = append(args, "--engram", m.path(m.PLE))
		}
		if m.DraftModel.Name != "" {
			args = append(args, "--dspark-gguf", m.path(m.DraftModel))
		}
		if m.MMProj.Name != "" {
			args = append(args, "--mmproj", m.path(m.MMProj), "--vision-mode", "cpu")
		}
		cfg["args"] = args
	default:
		dir := m.modelDataDir()
		trunk := dir + "/qwen4-trunk.gguf"
		ple := m.PLE
		if ple.Name == "" {
			ple = m.Weights
		}
		profilePath := dir + "/qwen4-profile.bin"
		if m.ExpertProfile.Name != "" {
			profilePath = m.path(m.ExpertProfile)
		}
		cfg["exe"] = strataDir + "/bin/qwen4/strata"
		cfg["arch"] = "qwen4exp_q4_lite"
		cfg["tokenizer"] = dir + "/qwen4-pack/tokenizer"
		cfg["reasoning_effort"] = "xhigh"
		cfg["sampling"] = map[string]any{
			"temperature": defaultSamplingTemp,
			"top_p":       defaultSamplingTopP,
			"top_k":       defaultSamplingTopK,
		}
		args := []string{
			"--pack", dir + "/qwen4-pack", "--native", trunk,
			"--ple-gguf", m.path(ple), "--expert-profile", profilePath,
			"--max-context", strconv.Itoa(m.Context), "--kv", "int8", "--pool-workers", workers,
			"--ple-io", "ram", "--expert-cache", "10240", "--prefill", "512", "--vram-reserve-mib", "128",
			"--draft", "dflash2", "--draft-model", m.path(m.DraftModel), "--draft-tap", "block-input", "--draft-conf", "0.35",
			"--mtp-draft-vocab", strataTerminalDir + "/data/draft_vocab_" + draftVocab + ".bin",
			"--spec", "8", "--draft-cap", "64", "--lookup-max-t", "64", "--lookup-sizes", "16,32,48,64",
		}
		if m.ControlVector.Name != "" {
			args = append(args, "--control-vector-scaled", m.path(m.ControlVector)+":1.0",
				"--cvec-mode", "project", "--control-vector-layer-range", "1", "39")
		}
		if m.MMProj.Name != "" {
			args = append(args, "--vision")
			cfg["vision"] = map[string]any{
				"exe":    strataDir + "/bin/strata-vision",
				"mmproj": m.path(m.MMProj),
				"model":  trunk,
				"gpu":    false,
			}
		}
		args = append(args, conversationCacheArgs(memGiB, qwen4ConversationRAMFloorGiB)...)
		cfg["args"] = args
	}
	if m.Parallel > 1 {
		cfg["parallel"] = m.Parallel
	}
	return cfg
}

// rtx30ExactGPU reports whether the container sees exactly one NVIDIA sm_86 GPU with at least 20 GiB VRAM
// (RTX 3090, 3090 Ti, RTX A5000/A6000), matching Strata's default STRATA_RTX30_Q4_EXACT=1 guard.
func rtx30ExactGPU() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nvidia-smi", "--query-gpu=compute_cap,memory.total", "--format=csv,noheader,nounits").Output()
	if err != nil {
		return false
	}
	return parseRTX30ExactGPU(string(out))
}

func parseRTX30ExactGPU(csv string) bool {
	var rows []string
	for _, line := range strings.Split(strings.TrimSpace(csv), "\n") {
		if s := strings.TrimSpace(line); s != "" {
			rows = append(rows, s)
		}
	}
	if len(rows) != 1 {
		return false
	}
	parts := strings.Split(rows[0], ",")
	if len(parts) < 2 {
		return false
	}
	cc := strings.TrimSpace(parts[0])
	mib, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
	return err == nil && cc == "8.6" && mib >= 20480
}

// checkMachine refuses hosts the engine cannot run on, so the app takes another one instead of waiting for a crash.
func checkMachine(cpuinfo, cgroup, meminfo string, minRAMGiB float64) error {
	raw, err := os.ReadFile(cpuinfo)
	if err != nil {
		return err
	}
	if !bytes.Contains(raw, []byte(" avx2")) {
		return fmt.Errorf("процессор без AVX2")
	}
	limit := memoryLimit(cgroup, meminfo)
	if gib := float64(limit) / (1 << 30); gib < minRAMGiB {
		return fmt.Errorf("мало памяти: контейнеру доступно %.1f ГиБ, нужно %.0f", gib, minRAMGiB)
	}
	return nil
}

// memoryLimit is the container's RAM limit in bytes, or the host's RAM when the container has none.
func memoryLimit(cgroup, meminfo string) int64 {
	if raw, err := os.ReadFile(filepath.Join(cgroup, "memory.max")); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil {
			return n
		}
	}
	// cgroup v1: "no limit" is written there as a huge number
	if raw, err := os.ReadFile(filepath.Join(cgroup, "memory", "memory.limit_in_bytes")); err == nil {
		if n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && n < 1<<60 {
			return n
		}
	}
	raw, _ := os.ReadFile(meminfo)
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "MemTotal:" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			return kb * 1024
		}
	}
	return 0
}

// cpuLimit is the number of CPUs the container may use: its cgroup quota (v2, else v1), else every CPU it sees.
func cpuLimit(cgroup string) int {
	if raw, err := os.ReadFile(filepath.Join(cgroup, "cpu.max")); err == nil {
		if f := strings.Fields(string(raw)); len(f) == 2 && f[0] != "max" {
			quota, _ := strconv.ParseFloat(f[0], 64)
			period, _ := strconv.ParseFloat(f[1], 64)
			if quota > 0 && period > 0 {
				return int(quota / period)
			}
		}
	}
	for _, dir := range []string{"cpu", "cpu,cpuacct"} {
		quota, err1 := os.ReadFile(filepath.Join(cgroup, dir, "cpu.cfs_quota_us"))
		period, err2 := os.ReadFile(filepath.Join(cgroup, dir, "cpu.cfs_period_us"))
		q, _ := strconv.ParseFloat(strings.TrimSpace(string(quota)), 64)
		p, _ := strconv.ParseFloat(strings.TrimSpace(string(period)), 64)
		if err1 == nil && err2 == nil && q > 0 && p > 0 {
			return int(q / p)
		}
	}
	out, _ := exec.Command("nproc").Output()
	n, _ := strconv.Atoi(strings.TrimSpace(string(out)))
	return n
}

// physicalCores counts the distinct (physical id, core id) pairs of /proc/cpuinfo; 0 when it does not say.
func physicalCores(cpuinfo string) int {
	raw, err := os.ReadFile(cpuinfo)
	if err != nil {
		return 0
	}
	cores := map[[2]string]bool{}
	var socket string
	for _, line := range strings.Split(string(raw), "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "physical id":
			socket = strings.TrimSpace(value)
		case "core id":
			cores[[2]string{socket, strings.TrimSpace(value)}] = true
		}
	}
	return len(cores)
}

// crashLoop counts the engine's exits; exit says whether there were 5 within 10 minutes.
type crashLoop struct{ at []time.Time }

func (c *crashLoop) exit(t time.Time) bool {
	recent := c.at[:0]
	for _, a := range c.at {
		if t.Sub(a) < 10*time.Minute {
			recent = append(recent, a)
		}
	}
	c.at = append(recent, t)
	return len(c.at) >= 5
}

// crashReason is the engine's last line before keep's own "exited" lines: what it died of.
func crashReason(text []byte) string {
	lines := strings.Split(strings.TrimSpace(string(text)), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" && !strings.Contains(line, " exited (") {
			return line
		}
	}
	return "причина не записана"
}

// tail is the last n bytes of a file.
func tail(path string, n int64) []byte {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err == nil && info.Size() > n {
		f.Seek(info.Size()-n, io.SeekStart)
	}
	out, _ := io.ReadAll(f)
	return out
}

func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return lines[len(lines)-1]
}
