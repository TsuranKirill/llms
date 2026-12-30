package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

// rangeServer serves data by Range requests; the first `breaks` requests are cut off after a quarter.
func rangeServer(data []byte, breaks int32) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= breaks {
			w.WriteHeader(http.StatusPartialContent)
			w.Write(data[:len(data)/4]) // fewer bytes than asked, then the answer ends
			return
		}
		http.ServeContent(w, r, "f", time.Time{}, bytes.NewReader(data))
	})), &calls
}

func TestDownload(t *testing.T) {
	data := bytes.Repeat([]byte("strata-"), 5000)
	sum := sha256.Sum256(data)
	file := File{Name: "dir/model.gguf", Size: int64(len(data)), SHA256: hex.EncodeToString(sum[:])}
	path := filepath.Join(t.TempDir(), "model", "model.gguf")

	srv, calls := rangeServer(data, 1)
	defer srv.Close()
	var got atomic.Int64
	if err := download(context.Background(), srv.Client(), srv.URL, path, file, &got); err != nil {
		t.Fatal(err)
	}
	if have, _ := os.ReadFile(path); !bytes.Equal(have, data) {
		t.Error("the file must be complete after a broken first request")
	}
	if _, err := os.Stat(path + ".part"); err == nil {
		t.Error(".part must be renamed into place")
	}
	if got.Load() != file.Size {
		t.Errorf("progress counts every byte once: %d of %d", got.Load(), file.Size)
	}

	before := calls.Load()
	if err := download(context.Background(), srv.Client(), srv.URL, path, file, &got); err != nil || calls.Load() != before {
		t.Errorf("a verified file is kept without a request: err %v, requests %d", err, calls.Load()-before)
	}

	wrong := file
	wrong.SHA256 = strings.Repeat("0", 64)
	other := filepath.Join(t.TempDir(), "x.gguf")
	if err := download(context.Background(), srv.Client(), srv.URL, other, wrong, &got); err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Errorf("a wrong hash must fail, got %v", err)
	}
	if _, err := os.Stat(other); err == nil {
		t.Error("a file with a wrong hash must not be left in place")
	}
}

func TestDownloadAllAndRedirect(t *testing.T) {
	f1Data := bytes.Repeat([]byte("shard-one-"), 8000)
	f2Data := bytes.Repeat([]byte("shard-two-"), 4000)
	f3Data := bytes.Repeat([]byte("small-"), 1000)
	sum1 := sha256.Sum256(f1Data)
	sum2 := sha256.Sum256(f2Data)
	sum3 := sha256.Sum256(f3Data)

	var redirects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hub/f1":
			redirects.Add(1)
			http.Redirect(w, r, "/cdn/f1", http.StatusFound)
		case "/cdn/f1":
			http.ServeContent(w, r, "f1", time.Time{}, bytes.NewReader(f1Data))
		case "/cdn/f2":
			http.ServeContent(w, r, "f2", time.Time{}, bytes.NewReader(f2Data))
		case "/cdn/f3":
			http.ServeContent(w, r, "f3", time.Time{}, bytes.NewReader(f3Data))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	jobs := []downloadJob{
		{URL: srv.URL + "/cdn/f3", Path: filepath.Join(dir, "f3.gguf"), File: File{Name: "f3.gguf", Size: int64(len(f3Data)), SHA256: hex.EncodeToString(sum3[:])}},
		{URL: srv.URL + "/hub/f1", Path: filepath.Join(dir, "f1.gguf"), File: File{Name: "f1.gguf", Size: int64(len(f1Data)), SHA256: hex.EncodeToString(sum1[:])}},
		{URL: srv.URL + "/cdn/f2", Path: filepath.Join(dir, "f2.gguf"), File: File{Name: "f2.gguf", Size: int64(len(f2Data)), SHA256: hex.EncodeToString(sum2[:])}},
	}
	var got atomic.Int64
	if err := downloadAll(context.Background(), srv.Client(), jobs, &got); err != nil {
		t.Fatal(err)
	}
	wantTotal := int64(len(f1Data) + len(f2Data) + len(f3Data))
	if got.Load() != wantTotal {
		t.Fatalf("got %d bytes, want %d", got.Load(), wantTotal)
	}
	for i, want := range [][]byte{f3Data, f1Data, f2Data} {
		have, err := os.ReadFile(jobs[i].Path)
		if err != nil || !bytes.Equal(have, want) {
			t.Fatalf("file %s mismatch: err=%v len=%d", jobs[i].File.Name, err, len(have))
		}
	}
	if redirects.Load() == 0 {
		t.Fatal("expected redirect handler to be invoked")
	}
}

func cgroup(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, text := range files {
		os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644)
	}
	return dir
}

func TestMachineChecks(t *testing.T) {
	// the tested host: Ryzen 7 5700X with a 15.36-core quota and a 60.2 GiB limit
	good := cgroup(t, map[string]string{"cpu.max": "1536000 100000\n", "memory.max": "64647856128\n", "cpuinfo": "flags : fpu sse avx avx2 bmi1\n"})
	if n := cpuLimit(good); n != 15 {
		t.Errorf("cpu quota 15.36 -> 15 CPUs, got %d", n)
	}
	if err := checkMachine(filepath.Join(good, "cpuinfo"), good, "", profiles.Requirements(profiles.Mistral5Nano).ContainerMinRAMGiB); err != nil {
		t.Errorf("the tested host must pass for Mistral 5 Nano: %v", err)
	}
	small := cgroup(t, map[string]string{"memory.max": "34359738368\n", "cpuinfo": "flags : avx avx2\n"})
	if err := checkMachine(filepath.Join(small, "cpuinfo"), small, "", profiles.Requirements(profiles.Mistral5Nano).ContainerMinRAMGiB); err == nil || !strings.Contains(err.Error(), "мало памяти") {
		t.Errorf("32 GiB must be refused for Mistral 5 Nano, got %v", err)
	}
	if err := checkMachine(filepath.Join(small, "cpuinfo"), small, "", profiles.Requirements(profiles.GSQDFlash2).ContainerMinRAMGiB); err != nil {
		t.Errorf("32 GiB must pass for Qwen4, got %v", err)
	}
	tiny := cgroup(t, map[string]string{"memory.max": "25769803776\n", "cpuinfo": "flags : avx avx2\n"})
	if err := checkMachine(filepath.Join(tiny, "cpuinfo"), tiny, "", profiles.Requirements(profiles.GSQDFlash2).ContainerMinRAMGiB); err == nil || !strings.Contains(err.Error(), "мало памяти") {
		t.Errorf("24 GiB must be refused for Qwen4, got %v", err)
	}
	if err := checkMachine(filepath.Join(tiny, "cpuinfo"), tiny, "", profiles.Requirements(profiles.MuseGlimmer).ContainerMinRAMGiB); err != nil {
		t.Errorf("24 GiB must pass for Muse Glimmer, got %v", err)
	}
	host := cgroup(t, map[string]string{"memory.max": "max\n", "cpuinfo": "flags : fpu sse avx\n", "meminfo": "MemTotal:       131072000 kB\n"})
	if err := checkMachine(filepath.Join(host, "cpuinfo"), host, filepath.Join(host, "meminfo"), profiles.Requirements(profiles.Default).ContainerMinRAMGiB); err == nil || !strings.Contains(err.Error(), "AVX2") {
		t.Errorf("a CPU without AVX2 must be refused, got %v", err)
	}
	if got := memoryLimit(host, filepath.Join(host, "meminfo")); got != 131072000*1024 {
		t.Errorf("no container limit: the host's RAM, got %d", got)
	}
}

// an engine that cannot start is not restarted forever while the machine is billed
func TestCrashLoop(t *testing.T) {
	var c crashLoop
	start := time.Now()
	for i := range 4 {
		if c.exit(start.Add(time.Duration(i) * time.Minute)) {
			t.Fatalf("exit %d of 4 within 10 minutes is no loop yet", i+1)
		}
	}
	if !c.exit(start.Add(4 * time.Minute)) {
		t.Error("the 5th exit within 10 minutes is a loop")
	}
	var spread crashLoop
	for i := range 6 {
		if spread.exit(start.Add(time.Duration(i) * 5 * time.Minute)) {
			t.Errorf("exits 5 minutes apart are no loop (exit %d)", i+1)
		}
	}
	log := []byte("strata generate: loading\nRuntimeError: CUDA out of memory\n2026-10-11 01:00:00 strata exited (exit status 1), restart in 5s\n")
	if got := crashReason(log); got != "RuntimeError: CUDA out of memory" {
		t.Errorf("the engine's own last line, not keep's: %q", got)
	}
}

// hosts with cgroup v1 write the limits elsewhere; without them the whole host would be taken for the container's
func TestCgroupV1Limits(t *testing.T) {
	dir := cgroup(t, map[string]string{})
	os.MkdirAll(filepath.Join(dir, "memory"), 0o755)
	os.MkdirAll(filepath.Join(dir, "cpu,cpuacct"), 0o755)
	os.WriteFile(filepath.Join(dir, "memory", "memory.limit_in_bytes"), []byte("66571993088\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cpu,cpuacct", "cpu.cfs_quota_us"), []byte("2400000\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "cpu,cpuacct", "cpu.cfs_period_us"), []byte("100000\n"), 0o644)
	if got := memoryLimit(dir, ""); got != 66571993088 {
		t.Errorf("v1 memory limit (62 GiB), got %d", got)
	}
	if got := cpuLimit(dir); got != 24 {
		t.Errorf("v1 quota 24 CPUs, got %d", got)
	}
	os.WriteFile(filepath.Join(dir, "memory", "memory.limit_in_bytes"), []byte("9223372036854771712\n"), 0o644)
	meminfo := filepath.Join(dir, "meminfo")
	os.WriteFile(meminfo, []byte("MemTotal:       131072000 kB\n"), 0o644)
	if got := memoryLimit(dir, meminfo); got != 131072000*1024 {
		t.Errorf(`v1 "no limit" is a huge number: the host's RAM then, got %d`, got)
	}
}

// the CPU count is capped at the physical cores: hyper-threads added nothing to the expert pool in the RTX 3090 test (results-cores-20261009)
func TestPhysicalCores(t *testing.T) {
	var b strings.Builder
	for cpu := range 24 { // Ryzen 9 5900X: 12 cores, 2 threads each
		fmt.Fprintf(&b, "processor\t: %d\nphysical id\t: 0\ncore id\t\t: %d\nflags\t\t: avx2\n\n", cpu, cpu%12)
	}
	dir := cgroup(t, map[string]string{"cpuinfo": b.String(), "none": "processor : 0\n"})
	if n := physicalCores(filepath.Join(dir, "cpuinfo")); n != 12 {
		t.Errorf("24 threads on 12 cores -> 12, got %d", n)
	}
	if n := physicalCores(filepath.Join(dir, "none")); n != 0 {
		t.Errorf("cpuinfo without core ids -> 0 (the quota decides), got %d", n)
	}
	if n := physicalCores(filepath.Join(dir, "missing")); n != 0 {
		t.Errorf("no cpuinfo -> 0, got %d", n)
	}
}

func TestEngineConfig(t *testing.T) {
	q4 := Model{
		Name:          profiles.GSQDFlash2,
		Context:       262144,
		Weights:       File{Name: "Qwen4-35B-A3B-GSQ-RCO-IQ3_XXS-00001-of-00002.gguf"},
		PLE:           File{Name: "ngram/Qwen4-35B-A3B-ngram-IQ4_NL.gguf"},
		DraftModel:    File{Name: "dflash2-q4_0-sel4.pack"},
		ControlVector: File{Name: "qwen4-35b-a3b-cvec-nht.gguf"},
		MMProj:        File{Name: "mmproj-F16.gguf"},
		ExpertProfile: File{Name: "expert-profile-40x256.bin"},
	}
	cfg := engineConfig(q4, 15, 60.2)
	args := strings.Join(cfg["args"].([]string), " ")
	for _, want := range []string{"--pool-workers 14", "--max-context 262144", "--ple-gguf /opt/llm/data/model/Qwen4-35B-A3B-ngram-IQ4_NL.gguf", "--vram-reserve-mib 128", "--draft dflash2", "--vision"} {
		if !strings.Contains(filepath.ToSlash(args), want) {
			t.Errorf("args lack %q: %s", want, args)
		}
	}
	if cfg["exe"] != "/opt/strata/bin/qwen4/strata" || cfg["cwd"] != "/opt/strata/terminal" || cfg["reasoning_effort"] != "xhigh" {
		t.Errorf("unexpected exe/cwd/reasoning: exe=%v cwd=%v reasoning=%v", cfg["exe"], cfg["cwd"], cfg["reasoning_effort"])
	}
	if cfg["fit_max_tokens"] != true || cfg["parallel"] != nil || cfg["host"] != "127.0.0.1" {
		t.Errorf("unexpected base engine config: %v", cfg)
	}
	q4.Parallel = 3
	if got := engineConfig(q4, 15, 60.2)["parallel"]; got != 3 {
		t.Errorf("three slots must reach the engine's config, got %v", got)
	}
	for mem, want := range map[float64]string{125: "--conversation-cache-mib 16384 --conversation-cache-slots 4", 42: "--conversation-cache-mib 6144", 38: ""} {
		got := strings.Join(engineConfig(q4, 15, mem)["args"].([]string), " ")
		if want == "" && strings.Contains(got, "--conversation-cache") || want != "" && !strings.Contains(got, want) {
			t.Errorf("%.0f GiB of RAM: conversation cache mismatch (want %q): %s", mem, want, got)
		}
	}

	m5 := Model{
		Name:       profiles.Mistral5Nano,
		Context:    262144,
		Weights:    File{Name: "NemoChonk-Nano-95B-A7B-Ultra.strata"},
		DraftModel: File{Name: "NemoChonk-Nano-95B-A7B-DMTP5.strata", Size: 1075544064},
		MMProj:     File{Name: "NemoChonk-Nano-95B-A7B-Vision.strata", Size: 1742110720},
		TokenizerFiles: []File{
			{Name: "tokenizer/tekken.json"},
		},
	}
	cfg24 := engineConfig(m5, 16, 64)
	if cfg24["exe"] != "/opt/strata/bin/strata-nemochonk" || cfg24["arch"] != "nemochonk" || cfg24["reasoning_effort"] != "max" {
		t.Fatalf("unexpected Mistral 5 config: %#v", cfg24)
	}
	if filepath.ToSlash(fmt.Sprint(cfg24["tokenizer"])) != "/opt/llm/data/mistral5-nano-95b-ultra/strata-tokenizer" {
		t.Fatalf("unexpected Mistral 5 tokenizer dir: %v", cfg24["tokenizer"])
	}
	if cfg24["nemochonk_vision_device"] != "cpu" || filepath.ToSlash(fmt.Sprint(cfg24["nemochonk_vision"])) != "/opt/llm/data/model/NemoChonk-Nano-95B-A7B-Vision.strata" || cfg24["nemochonk_vision_ram_gib"] != 1.62 {
		t.Fatalf("unexpected Mistral 5 CPU vision config: %#v", cfg24)
	}
	if filepath.ToSlash(fmt.Sprint(cfg24["nemochonk_dmtp5"])) != "/opt/llm/data/model/NemoChonk-Nano-95B-A7B-DMTP5.strata" || cfg24["vram_reserve_mib"] != nil {
		t.Fatalf("expected DMTP-5 wired for sampled T=1.0 drafting without manual vram_reserve_mib: %#v", cfg24)
	}
	m5Samp, _ := cfg24["sampling"].(map[string]any)
	if m5Samp["temperature"] != 1.0 || m5Samp["top_p"] != 1.0 || m5Samp["min_p"] != 0.005 || m5Samp["top_k"] != nil {
		t.Fatalf("unexpected Mistral 5 official sampling: %#v", m5Samp)
	}
	m5Args := cfg24["args"].([]string)
	if got := filepath.ToSlash(strings.Join(m5Args, " ")); got != "--model /opt/llm/data/model/NemoChonk-Nano-95B-A7B-Ultra.strata --ctx 262144" {
		t.Fatalf("unexpected Mistral 5 args: %s", got)
	}
	assertNcxFlagValues(t, m5Args)

	mg := Model{
		Name:       profiles.MuseGlimmer,
		Context:    262144,
		Parallel:   1,
		Weights:    File{Name: "Muse-Glimmer-1.5-30B-Uncensored-Q4_K_M.gguf"},
		DraftModel: File{Name: "dflash-Muse-Glimmer-1.5-30B-Q4_K.gguf"},
		MMProj:     File{Name: "mmproj-Muse-Glimmer-1.5-30B-Q8_0.gguf"},
	}
	cfgMG := engineConfig(mg, 12, 32)
	if cfgMG["exe"] != "/opt/strata/bin/strata-glimmer" || cfgMG["arch"] != "muse-glimmer" || cfgMG["reasoning_effort"] != "xhigh" {
		t.Fatalf("unexpected Muse Glimmer config: %#v", cfgMG)
	}
	if filepath.ToSlash(fmt.Sprint(cfgMG["tokenizer"])) != "/opt/llm/data/muse-glimmer-1.5-30b-uncensored/strata-tokenizer" {
		t.Fatalf("unexpected Muse Glimmer tokenizer dir: %v", cfgMG["tokenizer"])
	}
	mgSamp, _ := cfgMG["sampling"].(map[string]any)
	if mgSamp["temperature"] != 1.0 || mgSamp["top_p"] != 0.95 || mgSamp["top_k"] != 64 {
		t.Fatalf("unexpected Muse Glimmer official sampling: %#v", mgSamp)
	}
	mgArgs := filepath.ToSlash(strings.Join(cfgMG["args"].([]string), " "))
	wantMG := "--model /opt/llm/data/model/Muse-Glimmer-1.5-30B-Uncensored-Q4_K_M.gguf --ctx 262144 --parallel 1 --kv q8_0 --kv-swa auto --draft /opt/llm/data/model/dflash-Muse-Glimmer-1.5-30B-Q4_K.gguf --mmproj /opt/llm/data/model/mmproj-Muse-Glimmer-1.5-30B-Q8_0.gguf --vision-mode cpu"
	if mgArgs != wantMG {
		t.Fatalf("unexpected Muse Glimmer args:\ngot:  %s\nwant: %s", mgArgs, wantMG)
	}

	ds := Model{
		Name:       profiles.DeepSeekV41Flash,
		Context:    262144,
		Parallel:   1,
		Weights:    File{Name: "DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00001-of-00007.gguf"},
		DraftModel: File{Name: "dspark-DeepSeek-V4.1-Flash-1214-MXFP4.gguf"},
		MMProj:     File{Name: "mmproj-DeepSeek-V4.1-Flash-1214-Q8_0.gguf"},
	}
	cfgDS := engineConfig(ds, 16, 128)
	if cfgDS["exe"] != "/opt/strata/bin/strata-dsv41" || cfgDS["arch"] != "deepseek41" || cfgDS["reasoning_effort"] != "max" {
		t.Fatalf("unexpected DeepSeek-V4.1 config: %#v", cfgDS)
	}
	if filepath.ToSlash(fmt.Sprint(cfgDS["tokenizer"])) != "/opt/llm/data/deepseek-v4.1-flash-1214-uncensored/tokenizer" {
		t.Fatalf("unexpected DeepSeek-V4.1 tokenizer dir: %v", cfgDS["tokenizer"])
	}
	dsSamp, _ := cfgDS["sampling"].(map[string]any)
	if dsSamp["temperature"] != 1.0 || dsSamp["top_p"] != 1.0 {
		t.Fatalf("unexpected DeepSeek-V4.1 sampling: %#v", dsSamp)
	}
	dsArgs := filepath.ToSlash(strings.Join(cfgDS["args"].([]string), " "))
	wantDS := "--model /opt/llm/data/model/DeepSeek-V4.1-Flash-1214-GSQ-RCO-IQ1_M-00001-of-00007.gguf --max-context 262144 --eos 1 --dspark-gguf /opt/llm/data/model/dspark-DeepSeek-V4.1-Flash-1214-MXFP4.gguf --mmproj /opt/llm/data/model/mmproj-DeepSeek-V4.1-Flash-1214-Q8_0.gguf --vision-mode cpu"
	if dsArgs != wantDS {
		t.Fatalf("unexpected DeepSeek-V4.1 args:\ngot:  %s\nwant: %s", dsArgs, wantDS)
	}
}

// ncx (engine/src/nemochonk/ncx/ncx_main.cu) reads the next token as the value of each of these flags, and Strata's
// serve appends --vision/--vision-mode/--ram-gib after our args: a bare flag would swallow the next one silently.
func assertNcxFlagValues(t *testing.T, args []string) {
	t.Helper()
	takesValue := map[string]bool{"--model": true, "--ctx": true, "--prefix-cache": true, "--max-ckpts": true, "--dmtp5": true,
		"--vision": true, "--vision-mode": true, "--tmax": true, "--vram-gib": true, "--ram-gib": true, "--vram-reserve-mib": true,
		"--spec": true, "--cpu-experts": true}
	for i, a := range args {
		if strings.HasPrefix(a, "--") && takesValue[a] && (i+1 >= len(args) || strings.HasPrefix(args[i+1], "--")) {
			t.Fatalf("ncx flag %s has no value: %v", a, args)
		}
	}
}

func TestParseRTX30ExactGPU(t *testing.T) {
	for _, tc := range []struct {
		name string
		csv  string
		want bool
	}{
		{"RTX 3090 24 GiB", "8.6, 24576\n", true},
		{"RTX A5000 24 GiB", "8.6, 24564\n", true},
		{"RTX A6000 48 GiB", "8.6, 49140\n", true},
		{"RTX 3060 12 GiB", "8.6, 12288\n", false},
		{"RTX 4090 24 GiB", "8.9, 24564\n", false},
		{"RTX 5090 32 GiB", "12.0, 32607\n", false},
		{"two RTX 3090", "8.6, 24576\n8.6, 24576\n", false},
		{"empty", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseRTX30ExactGPU(tc.csv); got != tc.want {
				t.Fatalf("parseRTX30ExactGPU(%q) = %v, want %v", tc.csv, got, tc.want)
			}
		})
	}
}

func TestMetrics(t *testing.T) {
	raw, err := os.ReadFile("testdata/strata-metrics-0.1.83.json")
	if err != nil {
		t.Fatal(err)
	}
	var stats engineStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		t.Fatal(err)
	}
	var finished requestLog
	var b strings.Builder
	engineMetrics(&b, stats, &finished)
	b.Reset()
	engineMetrics(&b, stats, &finished) // the same requests seen again must not be counted twice
	gpuMetrics(&b, "37, 22467, 24576, 239.71, 350.00, 61, [N/A], 2100\n")
	containerMetrics(&b, cgroup(t, map[string]string{
		"memory.current": "59700000000\n", "memory.max": "64647856128\n", "memory.stat": "anon 100\nfile 500\nshmem 40\nkernel 7\n",
		"memory.events": "low 0\noom_kill 2\n", "cpu.stat": "usage_usec 2500000\n", "cpu.max": "1536000 100000\n",
		"io.stat": "8:0 rbytes=100 wbytes=10 rios=1\n8:16 rbytes=5 wbytes=1\n"}))
	out := b.String()
	for _, want := range []string{
		"llm_gpu_util_percent 37\n", "llm_gpu_power_limit_watts 350\n", "llm_gpu_sm_clock_max_mhz 2100\n",
		"llm_container_memory_limit_bytes 6.4647856128e+10\n", "llm_container_memory_programs_bytes 147\n", "llm_container_memory_file_cache_bytes 460\n",
		"llm_container_oom_kills_total 2\n", "llm_container_cpu_seconds_total 2.5\n", "llm_container_cpu_limit_cores 15.36\n",
		"llm_container_disk_read_bytes_total 105\n", "llm_container_disk_written_bytes_total 11\n",
		"llm_context_tokens 262144\n", "llm_expert_cache_mib 11548\n", "llm_requests_processing 0\n", "llm_requests_total 1\n",
		"llm_output_tokens_total 412\n", "llm_request_seconds_total 2.2\n", "llm_request_output_tokens_total 412\n", "llm_slots_total 1\n", "llm_drafts_accepted_total 250\n",
		"llm_finished_total{finish=\"stop\"} 1\n", "llm_finished_total{finish=\"length\"} 0\n",
		"llm_live_tok_s 0\n", "llm_live_tok_s_per_request 0\n",
		`llm_engine_info{model="qwen4-gsq-rco-iq3xxs-uncensored",version="0.1.83",drafting="dflash2",cvec="project:1-39"} 1` + "\n",
		"llm_vision_enabled 1\n", "llm_cvec_enabled 1\n",
		"llm_conversation_cache_bytes 1.073741824e+09\n", "llm_conversation_cache_parked 2\n",
		"llm_last_request_decode_tok_s 221.5\n", "llm_last_request_first_token_seconds 0.275\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(out, "llm_gpu_sm_clock_mhz ") {
		t.Error("a value the card does not report must be left out")
	}
}

func TestMetricsStrata0179(t *testing.T) {
	raw, err := os.ReadFile("testdata/strata-metrics-0.1.79.json")
	if err != nil {
		t.Fatal(err)
	}
	var stats engineStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		t.Fatal(err)
	}
	var finished requestLog
	var b strings.Builder
	engineMetrics(&b, stats, &finished)
	out := b.String()
	for _, want := range []string{
		`llm_engine_info{model="qwen4-gsq-rco-iq3xxs-uncensored",version="0.1.79",drafting="dflash2",cvec="project:1-39"} 1` + "\n",
		"llm_vision_enabled 1\n",
		"llm_cvec_enabled 1\n",
		"llm_conversation_cache_bytes 1.073741824e+09\n",
		"llm_conversation_cache_parked 2\n",
		"llm_last_request_decode_tok_s 210.2\n",
		"llm_last_request_first_token_seconds 0.285\n",
		"llm_last_request_draft_percent 50\n",
		"llm_drafts_offered_total 490\n",
		"llm_drafts_accepted_total 245\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestMetricsNemochonk0185(t *testing.T) {
	raw, err := os.ReadFile("testdata/strata-metrics-nemochonk-0.1.85.json")
	if err != nil {
		t.Fatal(err)
	}
	var stats engineStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		t.Fatalf("nemochonk metrics with integer images=1 must unmarshal cleanly: %v", err)
	}
	var finished requestLog
	var b strings.Builder
	engineMetrics(&b, stats, &finished)
	out := b.String()
	for _, want := range []string{
		`llm_engine_info{model="mistral5-nano-95b-ultra",version="ncx-serve-0",drafting="off",cvec="off"} 1` + "\n",
		"llm_vision_enabled 1\n",
		"llm_cvec_enabled 0\n",
		"llm_context_tokens 262144\n",
		"llm_last_request_decode_tok_s 79.7\n",
		"llm_last_request_first_token_seconds 0.519\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Verify DMTP-5 active flag upgrades drafting label from "off" to "dmtp5".
	stats.Engine.Nemochonk.Drafting.On = true
	b.Reset()
	engineMetrics(&b, stats, &requestLog{})
	if !strings.Contains(b.String(), `drafting="dmtp5"`) {
		t.Errorf("expected drafting=\"dmtp5\" when nemochonk.drafting.on=true, got:\n%s", b.String())
	}
}

func TestMetricsNemochonk0196(t *testing.T) {
	raw, err := os.ReadFile("testdata/strata-metrics-nemochonk-0.1.96.json")
	if err != nil {
		t.Fatal(err)
	}
	var stats engineStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		t.Fatalf("nemochonk 0.1.96 metrics must unmarshal cleanly: %v", err)
	}
	var finished requestLog
	var b strings.Builder
	engineMetrics(&b, stats, &finished)
	out := b.String()
	for _, want := range []string{
		`llm_engine_info{model="mistral5-nano-95b-ultra",version="0.1.96",drafting="dmtp5",cvec="off"} 1` + "\n",
		"llm_vision_enabled 1\n",
		"llm_context_tokens 262144\n",
		"llm_conversation_cache_budget_bytes 4.294967296e+09\n",
		"llm_conversation_cache_parked 1\n",
		"llm_last_request_decode_tok_s 125.9\n",
		"llm_last_request_draft_percent 48\n",
		"llm_drafts_offered_total 2500\n",
		"llm_drafts_accepted_total 1200\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestMetricsGlimmer0190(t *testing.T) {
	raw, err := os.ReadFile("testdata/strata-metrics-glimmer-0.1.90.json")
	if err != nil {
		t.Fatal(err)
	}
	var stats engineStats
	if err := json.Unmarshal(raw, &stats); err != nil {
		t.Fatalf("glimmer metrics must unmarshal cleanly: %v", err)
	}
	var finished requestLog
	var b strings.Builder
	engineMetrics(&b, stats, &finished)
	out := b.String()
	for _, want := range []string{
		`llm_engine_info{model="muse-glimmer-1.5-30b-uncensored",version="0.1.90",drafting="dflash2",cvec="off"} 1` + "\n",
		"llm_vision_enabled 1\n",
		"llm_cvec_enabled 0\n",
		"llm_context_tokens 262144\n",
		"llm_last_request_decode_tok_s 97.4\n",
		"llm_last_request_first_token_seconds 0.145\n",
		"llm_last_request_draft_percent 60\n",
		"llm_last_request_reasoning_tokens 210\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestDashboards(t *testing.T) {
	boards := dashboards()
	for name, wantPanels := range map[string]int{"llm-metrics.json": 57, "llm-logs.json": 9} {
		var d struct {
			UID    string
			Panels []struct {
				Type    string
				Targets []struct{ Expr string }
				GridPos struct{ X, Y, W, H int }
			}
		}
		if err := json.Unmarshal(boards[name], &d); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if d.UID+".json" != name || len(d.Panels) != wantPanels {
			t.Errorf("%s: uid %q, %d panels (want %d)", name, d.UID, len(d.Panels), wantPanels)
		}
		taken := map[[2]int]bool{}
		for _, p := range d.Panels {
			if p.Type != "row" && (len(p.Targets) == 0 || p.Targets[0].Expr == "") {
				t.Errorf("%s: a %s panel without a query", name, p.Type)
			}
			if p.GridPos.X+p.GridPos.W > 24 {
				t.Errorf("%s: a panel wider than the grid: %+v", name, p.GridPos)
			}
			for x := p.GridPos.X; x < p.GridPos.X+p.GridPos.W; x++ {
				for y := p.GridPos.Y; y < p.GridPos.Y+p.GridPos.H; y++ {
					if taken[[2]int{x, y}] {
						t.Fatalf("%s: panels overlap at %d,%d", name, x, y)
					}
					taken[[2]int{x, y}] = true
				}
			}
		}
	}
}

// TestDashboardMetricsContract guarantees every llm_* metric queried in Grafana dashboards is emitted by exporter.go
// (against official Strata 0.1.83 and 0.1.79 fixtures) and that monitoring configs stay aligned.
func TestDashboardMetricsContract(t *testing.T) {
	boards := dashboards()
	metricRe := regexp.MustCompile(`\bllm_[a-z0-9_]+\b`)
	queried := map[string]bool{}
	for _, m := range metricRe.FindAllString(string(boards["llm-metrics.json"]), -1) {
		queried[m] = true
	}
	if len(queried) == 0 {
		t.Fatal("expected llm_* metrics in llm-metrics.json")
	}

	renderAll := func(fixture string) string {
		raw, err := os.ReadFile(fixture)
		if err != nil {
			t.Fatal(err)
		}
		var stats engineStats
		if err := json.Unmarshal(raw, &stats); err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		gpuMetrics(&b, "37, 22467, 24576, 239.71, 350.00, 61, 1500, 2100\n")
		containerMetrics(&b, cgroup(t, map[string]string{
			"memory.current": "59700000000\n", "memory.max": "64647856128\n",
			"memory.stat":   "anon 100\nfile 500\nshmem 40\nkernel 7\n",
			"memory.events": "oom_kill 0\n", "cpu.stat": "usage_usec 2500000\n",
			"cpu.max": "1536000 100000\n", "io.stat": "8:0 rbytes=100 wbytes=10\n",
		}))
		gauge(&b, "llm_engine_up", 1)
		engineMetrics(&b, stats, &requestLog{})
		counterLine(&b, "llm_engine_restarts_total", 0)
		return b.String()
	}

	currentOut := renderAll("testdata/strata-metrics-0.1.83.json")
	prevOut := renderAll("testdata/strata-metrics-0.1.79.json")
	nemoOut := renderAll("testdata/strata-metrics-nemochonk-0.1.85.json")
	nemo0196Out := renderAll("testdata/strata-metrics-nemochonk-0.1.96.json")
	glimmerOut := renderAll("testdata/strata-metrics-glimmer-0.1.90.json")
	dsv41Out := renderAll("testdata/strata-metrics-dsv41-0.1.91.json")
	if !strings.Contains(nemo0196Out, `drafting="dmtp5"`) {
		t.Errorf("exporter must label Strata 0.1.96 NemoChonk DMTP-5 drafting as dmtp5, got:\n%s", nemo0196Out)
	}
	if !strings.Contains(dsv41Out, `drafting="dspark3"`) {
		t.Errorf("exporter must label DeepSeek-V4.1 drafting as dspark3, got:\n%s", dsv41Out)
	}
	for metric := range queried {
		if !strings.Contains(currentOut, "# TYPE "+metric+" ") {
			t.Errorf("dashboard queries %q, but exporter did not emit it for official Strata 0.1.83", metric)
		}
		if !strings.Contains(prevOut, "# TYPE "+metric+" ") {
			t.Errorf("dashboard queries %q, but exporter did not emit it for official Strata 0.1.79", metric)
		}
		if !strings.Contains(nemoOut, "# TYPE "+metric+" ") {
			t.Errorf("dashboard queries %q, but exporter did not emit it for Strata 0.1.85 NemoChonk", metric)
		}
		if !strings.Contains(nemo0196Out, "# TYPE "+metric+" ") {
			t.Errorf("dashboard queries %q, but exporter did not emit it for Strata 0.1.96 NemoChonk", metric)
		}
		if !strings.Contains(glimmerOut, "# TYPE "+metric+" ") {
			t.Errorf("dashboard queries %q, but exporter did not emit it for Strata 0.1.90 Glimmer", metric)
		}
		if !strings.Contains(dsv41Out, "# TYPE "+metric+" ") {
			t.Errorf("dashboard queries %q, but exporter did not emit it for Strata 0.1.91 DeepSeek-V4.1", metric)
		}
	}

	// Verify monitoring stack files match llmd's ports and log paths.
	for path, wants := range map[string][]string{
		"../../image/monitoring/prometheus.yml":                           {"127.0.0.1:9101", "127.0.0.1:9100", "127.0.0.1:3100", "127.0.0.1:12345", "127.0.0.1:9090", "127.0.0.1:3000"},
		"../../image/monitoring/loki.yml":                                 {"127.0.0.1", "http_listen_port: 3100"},
		"../../image/monitoring/config.alloy":                             {"/var/log/llm/*.log", "http://127.0.0.1:3100/loki/api/v1/push"},
		"../../image/monitoring/provisioning/datasources/datasources.yml": {"127.0.0.1:9090", "127.0.0.1:3100"},
		"../../image/monitoring/provisioning/dashboards/provider.yml":     {"/opt/monitoring/dashboards"},
	} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("monitoring config %s: %v", path, err)
		}
		text := string(raw)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s missing %q", path, want)
			}
		}
	}

	// Verify Loki request panel filter matches Strata engine.log format.
	const sampleLog = "strata serve: prompt 873 tokens = 0 reused + 873 read in 383 ms (2277.6 tok/s), 674 generated in 1077 ms (625.7 tok/s), drafts accepted 634 of 803, 1 checkpoints"
	if !strings.Contains(string(boards["llm-logs.json"]), `strata serve: prompt`) || !strings.Contains(sampleLog, "strata serve: prompt") {
		t.Fatal("llm-logs.json request filter does not match Strata engine.log format")
	}
}

// Opt-in (LLMD_HF_TEST=1): downloads a tiny pinned file from Hugging Face and verifies SHA256.
func TestDownloadFromHuggingFace(t *testing.T) {
	if os.Getenv("LLMD_HF_TEST") == "" {
		t.Skip("set LLMD_HF_TEST=1 to download from Hugging Face")
	}
	raw, err := os.ReadFile("../../image/mistral5-nano-ultra.json")
	if err != nil {
		t.Fatal(err)
	}
	var m Model
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	f := m.TokenizerFiles[3] // tokenizer/generation_config.json (168 bytes)
	var got atomic.Int64
	start := time.Now()
	if err := download(context.Background(), http.DefaultClient, m.fileURL(f), filepath.Join(t.TempDir(), filepath.Base(f.Name)), f, &got); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d bytes, SHA256 ok, %.2f s", got.Load(), time.Since(start).Seconds())
}

// GET /metrics of the engine with "parallel": 3 while two requests run in slots (taken from the production machine):
// live describes only the newest request, the dashboards must show both.
func TestMetricsOfParallelSlots(t *testing.T) {
	var stats engineStats
	raw := `{"live": {"state": "generating", "queued": 0, "prompt_tokens": 45727, "generated": 375, "tok_s": 54.6, "parallel": 3, "running": 2, "waiting": 1,
		"slots": [{"slot": 0, "state": "decoding", "prompt_tokens": 22454, "generated": 24588, "tok_s": 56.4}, {"slot": 1, "state": "idle", "held_tokens": 449},
		{"slot": 2, "state": "decoding", "prompt_tokens": 45727, "generated": 375, "tok_s": 27.8}]}, "hardware": {"tok_s": 61.3}}`
	if err := json.Unmarshal([]byte(raw), &stats); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	engineMetrics(&b, stats, &requestLog{})
	for _, want := range []string{"llm_requests_processing 2\n", "llm_requests_queued 1\n", "llm_live_tok_s 61.3\n", "llm_live_tok_s_per_request 30.65\n", "llm_live_request_tokens 47042\n", "llm_slots_total 3\n", "llm_slots_busy 2\n", "llm_live_longest_answer_tokens 24588\n"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("missing %q in:\n%s", want, b.String())
		}
	}
}

// The speed comes from the engine's sum over all requests (hardware.tok_s), never from a slot's tok_s: a request moved
// into a slot mid-answer reports everything it wrote divided by the time since the move.
func TestSpeedOfSlots(t *testing.T) {
	for _, c := range []struct{ name, raw, speed, perRequest string }{
		{"a request just moved into a slot",
			`{"live": {"state": "generating", "tok_s": 70.1, "parallel": 3, "running": 2, "slots": [
			{"slot": 0, "state": "decoding", "prompt_tokens": 9000, "generated": 1500, "tok_s": 3000.0, "elapsed_s": 0.5},
			{"slot": 1, "state": "decoding", "prompt_tokens": 300, "generated": 4, "tok_s": 20.0, "elapsed_s": 0.2}]},
			"hardware": {"tok_s": 70.1}}`, "70.1", "35.05"},
		{"the newest request still reads its prompt while another writes",
			`{"live": {"state": "reading", "tok_s": null, "parallel": 3, "running": 2, "slots": [
			{"slot": 0, "state": "decoding", "prompt_tokens": 9000, "generated": 1800, "tok_s": 150.0, "elapsed_s": 20.5},
			{"slot": 1, "state": "reading", "prompt_tokens": 120000, "generated": 0, "tok_s": null, "elapsed_s": 6.0}]},
			"hardware": {"tok_s": 66.4}}`, "66.4", "66.4"},
		{"a moved request reads its prompt again while the other one waits: nothing writes",
			`{"live": {"state": "reading", "tok_s": null, "parallel": 3, "running": 2, "slots": [
			{"slot": 0, "state": "reading", "prompt_tokens": 9000, "generated": 0, "elapsed_s": 4.0}]},
			"hardware": {"tok_s": 70.0}}`, "0", "0"},
		{"the engine is idle, the last sample is a second old", `{"live": {"state": "idle"}, "hardware": {"tok_s": 12.5}}`, "0", "0"},
		{"one request alone", `{"live": {"state": "generating", "tok_s": 82.8}, "hardware": {"tok_s": 82.8}}`, "82.8", "82.8"},
		{"an engine without hardware sampling", `{"live": {"state": "generating", "tok_s": 79.5}}`, "79.5", "79.5"},
	} {
		var stats engineStats
		if err := json.Unmarshal([]byte(c.raw), &stats); err != nil {
			t.Fatal(c.name, err)
		}
		var b strings.Builder
		engineMetrics(&b, stats, &requestLog{})
		for _, want := range []string{"llm_live_tok_s " + c.speed + "\n", "llm_live_tok_s_per_request " + c.perRequest + "\n"} {
			if !strings.Contains(b.String(), want) {
				t.Errorf("%s: missing %q in:\n%s", c.name, want, b.String())
			}
		}
	}
}

// The engine lists finished requests by when they ended and stamps them with when they started: with slots a request
// that started earlier can end later, and more than the list holds can end between two scrapes.
func TestRequestLog(t *testing.T) {
	scrape := func(l *requestLog, total float64, starts ...float64) requestTotals {
		var s engineStats
		s.Totals.Requests = total
		for _, at := range starts {
			s.Requests = append(s.Requests, finishedRequest{Time: at, Finish: "stop", Duration: 10, PromptMs: 2000, Output: 240})
		}
		return l.add(s)
	}
	var l requestLog
	scrape(&l, 2, 100, 300)
	got := scrape(&l, 3, 100, 300, 200) // started before 300, ended after it
	if got.finished["stop"] != 3 || got.finished["unknown"] != 0 {
		t.Errorf("a request that started earlier and ended later must be counted: %v", got.finished)
	}
	if got.seconds != 30 || got.promptSecs != 6 || got.output != 720 {
		t.Errorf("each request adds its time and tokens once: %+v", got)
	}
	got = scrape(&l, 3, 100, 300, 200)
	if got.finished["stop"] != 3 {
		t.Errorf("the same list again adds nothing: %v", got.finished)
	}
	got = scrape(&l, 8, 300, 200, 400) // five ended, the list shows one new
	if got.finished["stop"] != 4 || got.finished["unknown"] != 4 {
		t.Errorf("answers that left the list unseen are counted as unknown: %v", got.finished)
	}
	got = scrape(&l, 1, 500) // the engine restarted: its totals start over
	if got.finished["stop"] != 5 || got.finished["unknown"] != 4 {
		t.Errorf("after an engine restart: %v", got.finished)
	}
}

func TestManifestsAndEngine(t *testing.T) {
	for _, id := range profiles.IDs() {
		t.Run(id, func(t *testing.T) {
			profile, ok := profiles.Lookup(id)
			if !ok {
				t.Fatalf("profile %s not found", id)
			}
			raw, err := os.ReadFile(filepath.Join("../../image", profile.Manifest))
			if err != nil {
				t.Fatal(err)
			}
			var m Model
			if err = json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			if m.Name != id || m.Context != 262144 || m.Parallel != 1 || len(m.Revision) != 40 {
				t.Fatalf("bad manifest metadata: %+v", m)
			}
			for _, f := range m.files() {
				if f.Name == "" || len(f.SHA256) != 64 || f.Size <= 0 {
					t.Fatalf("missing verified file metadata for %+v", f)
				}
				if _, err := hex.DecodeString(f.SHA256); err != nil {
					t.Fatalf("invalid SHA256 hex for %s: %v", f.Name, err)
				}
			}

			switch {
			case profiles.IsQwen4(id):
				ple := m.PLE
				if ple.Name == "" {
					ple = m.Weights
				}
				cfg := engineConfig(m, 8, 64)
				if cfg["arch"] != "qwen4exp_q4_lite" || cfg["exe"] != strataDir+"/bin/qwen4/strata" || cfg["model_name"] != m.Name || cfg["reasoning_effort"] != "xhigh" {
					t.Fatal(cfg)
				}
				sampling, ok := cfg["sampling"].(map[string]any)
				if !ok || sampling["temperature"] != defaultSamplingTemp || sampling["top_p"] != defaultSamplingTopP || sampling["top_k"] != defaultSamplingTopK {
					t.Fatalf("unexpected Qwen4 default sampling: %#v", cfg["sampling"])
				}
				args := filepath.ToSlash(strings.Join(cfg["args"].([]string), " "))
				for _, required := range []string{
					"--ple-gguf " + filepath.ToSlash(m.path(ple)) + " ",
					"--pool-workers 7",
					"--conversation-cache-mib 16384 --conversation-cache-slots 4",
					"--expert-cache 10240", "--ple-io ram", "--prefill 512", "--vram-reserve-mib 128",
					"--draft dflash2", "--draft-model " + filepath.ToSlash(m.path(m.DraftModel)),
					"--draft-tap block-input", "--draft-conf 0.35",
					"--mtp-draft-vocab " + strataTerminalDir + "/data/draft_vocab_cyrillic.bin",
					"--spec 8", "--draft-cap 64", "--lookup-max-t 64", "--lookup-sizes 16,32,48,64",
					"--control-vector-scaled " + filepath.ToSlash(m.path(m.ControlVector)) + ":1.0",
					"--cvec-mode project", "--control-vector-layer-range 1 39", "--vision",
				} {
					if !strings.Contains(args, required) {
						t.Fatalf("missing %q in %s", required, args)
					}
				}
				vision, ok := cfg["vision"].(map[string]any)
				if !ok || vision["exe"] != strataDir+"/bin/strata-vision" || vision["gpu"] != false || filepath.ToSlash(fmt.Sprint(vision["mmproj"])) != filepath.ToSlash(m.path(m.MMProj)) {
					t.Fatalf("unexpected vision config: %#v", cfg["vision"])
				}
				steps := filepath.ToSlash(fmt.Sprint(qwen4Prep(m)))
				if strings.Contains(steps, "mtp_rt.py") || strings.Contains(steps, "qwen4_neutral_profile.py") {
					t.Fatalf("GSQ DFlash2 must not run redundant MTP or neutral profile prep: %s", steps)
				}

			case profiles.IsNemochonk(id):
				if len(m.TokenizerFiles) < 4 {
					t.Fatalf("Mistral 5 manifest missing tokenizer files: %d", len(m.TokenizerFiles))
				}
				for _, tf := range m.TokenizerFiles {
					if !strings.HasPrefix(filepath.ToSlash(m.destPath(tf)), filepath.ToSlash(m.tokenizerDir())+"/") {
						t.Fatalf("tokenizer file %s routed to wrong dir %s", tf.Name, m.destPath(tf))
					}
				}
				cfg := engineConfig(m, 16, 64)
				if cfg["arch"] != "nemochonk" || cfg["exe"] != strataDir+"/bin/strata-nemochonk" || cfg["model_name"] != m.Name || cfg["reasoning_effort"] != "max" {
					t.Fatalf("unexpected Mistral 5 engine config: %#v", cfg)
				}
				if cfg["tokenizer"] != m.strataTokenizerDir() || cfg["tokenizer"] == m.tokenizerDir() {
					t.Fatalf("Mistral 5 cfg[tokenizer] must be separate strataTokenizerDir (not HF tokenizerDir): got %v", cfg["tokenizer"])
				}
				nSteps := filepath.ToSlash(fmt.Sprint(nemochonkPrep(m)))
				if !strings.Contains(nSteps, "tools/nemochonk_tokenizer.py") || !strings.Contains(nSteps, filepath.ToSlash(m.strataTokenizerDir())) {
					t.Fatalf("unexpected Mistral 5 prep steps: %s", nSteps)
				}
				sampling, ok := cfg["sampling"].(map[string]any)
				if !ok || sampling["temperature"] != mistralSamplingTemp || sampling["top_p"] != mistralSamplingTopP || sampling["min_p"] != mistralSamplingMinP || sampling["top_k"] != nil {
					t.Fatalf("unexpected Mistral 5 sampling: %#v", cfg["sampling"])
				}
				if cfg["nemochonk_vision_device"] != "cpu" || filepath.ToSlash(fmt.Sprint(cfg["nemochonk_dmtp5"])) != filepath.ToSlash(m.path(m.DraftModel)) || m.DraftModel.Name != "NemoChonk-Nano-95B-A7B-DMTP5.strata" {
					t.Fatalf("unexpected Mistral 5 vision/dmtp5 config: %#v", cfg)
				}
				assertNcxFlagValues(t, cfg["args"].([]string))
			case profiles.IsGlimmer(id):
				if m.DraftModel.Name == "" || m.MMProj.Name == "" {
					t.Fatalf("Muse Glimmer manifest missing DFlash-2 or mmproj: %+v", m)
				}
				cfg := engineConfig(m, 12, 32)
				if cfg["arch"] != "muse-glimmer" || cfg["exe"] != strataDir+"/bin/strata-glimmer" || cfg["model_name"] != m.Name || cfg["reasoning_effort"] != "xhigh" {
					t.Fatalf("unexpected Muse Glimmer engine config: %#v", cfg)
				}
				if cfg["tokenizer"] != m.strataTokenizerDir() {
					t.Fatalf("unexpected Muse Glimmer tokenizer dir: %v", cfg["tokenizer"])
				}
				gSteps := filepath.ToSlash(fmt.Sprint(glimmerPrep(m)))
				if !strings.Contains(gSteps, "/opt/strata/bin/strata-glimmer --export-tokenizer") || !strings.Contains(gSteps, filepath.ToSlash(m.strataTokenizerDir())) {
					t.Fatalf("unexpected Muse Glimmer prep steps: %s", gSteps)
				}
				sampling, ok := cfg["sampling"].(map[string]any)
				if !ok || sampling["temperature"] != museSamplingTemp || sampling["top_p"] != museSamplingTopP || sampling["top_k"] != museSamplingTopK {
					t.Fatalf("unexpected Muse Glimmer sampling: %#v", cfg["sampling"])
				}
				args := filepath.ToSlash(strings.Join(cfg["args"].([]string), " "))
				for _, required := range []string{
					"--model " + filepath.ToSlash(m.path(m.Weights)),
					"--ctx 262144",
					"--parallel 1",
					"--kv q8_0",
					"--kv-swa auto",
					"--draft " + filepath.ToSlash(m.path(m.DraftModel)),
					"--mmproj " + filepath.ToSlash(m.path(m.MMProj)),
					"--vision-mode cpu",
				} {
					if !strings.Contains(args, required) {
						t.Fatalf("Muse Glimmer args missing %q: %s", required, args)
					}
				}
			case profiles.IsDSV41(id):
				if len(m.WeightShards) != 6 || m.DraftModel.Name == "" || m.MMProj.Name == "" {
					t.Fatalf("DeepSeek-V4.1 manifest must list 6 additional weight shards, DSpark-3 and mmproj: %+v", m)
				}
				cfg := engineConfig(m, 16, 128)
				if cfg["arch"] != "deepseek41" || cfg["exe"] != strataDir+"/bin/strata-dsv41" || cfg["model_name"] != m.Name || cfg["reasoning_effort"] != "max" {
					t.Fatalf("unexpected DeepSeek-V4.1 engine config: %#v", cfg)
				}
				if cfg["tokenizer"] != m.tokenizerDir() {
					t.Fatalf("unexpected DeepSeek-V4.1 tokenizer dir: %v", cfg["tokenizer"])
				}
				dSteps := filepath.ToSlash(fmt.Sprint(dsv41Prep(m)))
				if !strings.Contains(dSteps, "tools/strata_tokenizer.py --gguf") || !strings.Contains(dSteps, filepath.ToSlash(m.modelDataDir())) {
					t.Fatalf("unexpected DeepSeek-V4.1 prep steps: %s", dSteps)
				}
				sampling, ok := cfg["sampling"].(map[string]any)
				if !ok || sampling["temperature"] != dsv41SamplingTemp || sampling["top_p"] != dsv41SamplingTopP {
					t.Fatalf("unexpected DeepSeek-V4.1 sampling: %#v", cfg["sampling"])
				}
				args := filepath.ToSlash(strings.Join(cfg["args"].([]string), " "))
				for _, required := range []string{
					"--model " + filepath.ToSlash(m.path(m.Weights)),
					"--max-context 262144",
					"--eos 1",
					"--dspark-gguf " + filepath.ToSlash(m.path(m.DraftModel)),
					"--mmproj " + filepath.ToSlash(m.path(m.MMProj)),
					"--vision-mode cpu",
				} {
					if !strings.Contains(args, required) {
						t.Fatalf("DeepSeek-V4.1 args missing %q: %s", required, args)
					}
				}
			default:
				t.Fatalf("unhandled profile %s", id)
			}
		})
	}
}

func TestDockerfileAndPatchContract(t *testing.T) {
	if _, err := os.Stat("../../image/model.json"); !os.IsNotExist(err) {
		t.Fatalf("legacy image/model.json must be removed")
	}
	if _, err := os.Stat("../../image/patches/ncx-vision-expand.patch"); !os.IsNotExist(err) {
		t.Fatalf("obsolete image/patches/ncx-vision-expand.patch must be removed (fixed upstream in Strata v0.2.36+)")
	}

	rawDocker, err := os.ReadFile("../../image/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	df := string(rawDocker)
	for _, want := range []string{
		"FROM nvidia/cuda:13.0.0-devel-ubuntu24.04 AS strata-build",
		"FROM ubuntu:24.04 AS runtime",
		"NVIDIA_VISIBLE_DEVICES=all",
		"NVIDIA_DRIVER_CAPABILITIES=compute,utility",
		"ARG STRATA_REPO=https://github.com/Niko1221/Strata",
		"ARG STRATA_COMMIT=03bfd7fa6b43cb5cde8f060b01ffb526eda0d7b3",
		"ARG CUDA_ARCHITECTURES=86;89;120",
		"ARG NCX_CUDA_ARCHITECTURES=86;89;120a",
		"-r terminal/requirements-build.txt",
		"-r terminal/requirements.txt",
		"-DSTRATA_ENABLE_CUDA=ON",
		"-DSTRATA_PORTABLE=ON",
		"-DSTRATA_GEOMETRY=q4_lite -DSTRATA_WINDOW_MAX_T=64",
		"cmake -G Ninja -S engine/src/nemochonk -B build-ncx",
		"-DNCX_FLEET_RPATH=OFF",
		"cmake --build build-ncx --target ncx",
		"cmake -G Ninja -S engine/src/glimmer -B build-glimmer",
		"cmake --build build-glimmer --target strata-glimmer",
		"cmake -G Ninja -S engine/src/dsv41 -B build-dsv41",
		"cmake --build build-dsv41 --target strata-dsv41",
		"-DSTRATA_VISION_CUDA=OFF",
		"tools/packaging/collect_libs.py",
		"/opt/strata/bin/qwen4/strata",
		"/opt/strata/bin/strata-nemochonk",
		"/opt/strata/bin/strata-glimmer",
		"/opt/strata/bin/strata-dsv41",
		"/opt/strata/bin/strata-vision",
		"serve.glimmer_kind",
		"serve.muse_dialect",
		"serve.nemochonk_images",
		"serve.dsv41_kind",
		"serve.dsml",
		"serve.ds_pictures",
		"strata_control.dsv41_family",
		"clean_shared_defaults({'reasoning_effort': 'max'}, dsv41=True)",
		"/opt/strata/lib",
		"COPY image/*.json /opt/llm/",
		"CMD [\"/usr/local/bin/llmd\"]",
	} {
		if !strings.Contains(df, want) {
			t.Errorf("Dockerfile missing %q", want)
		}
	}
	for _, forbidden := range []string{
		"/opt/strata/bin/strata ",
		"COPY image/model.json",
		"ncx-vision-expand.patch",
	} {
		if strings.Contains(df, forbidden) {
			t.Errorf("Dockerfile still contains legacy %q", forbidden)
		}
	}
}

func TestLiveUpstreamsReadOnly(t *testing.T) {
	if testing.Short() || (os.Getenv("GITHUB_ACTIONS") == "true" && os.Getenv("LLMS_LIVE_TEST") == "") {
		t.Skip("skipping live upstream checks in -short or CI mode")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	client := &http.Client{Timeout: 20 * time.Second}

	for _, id := range profiles.IDs() {
		profile, _ := profiles.Lookup(id)
		manifest := strings.TrimSuffix(profile.Manifest, ".json")
		t.Run("HuggingFace_ModelFilesMetadata/"+manifest, func(t *testing.T) {
			raw, err := os.ReadFile("../../image/" + manifest + ".json")
			if err != nil {
				t.Fatal(err)
			}
			var m Model
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			for _, f := range m.files() {
				url := m.fileURL(f)
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Range", "bytes=0-0")
				resp, err := client.Do(req)
				if err != nil {
					t.Fatalf("HuggingFace %s request failed: %v", f.Name, err)
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusPartialContent {
					t.Fatalf("HuggingFace %s status = %d, want 206", f.Name, resp.StatusCode)
				}
				wantSuffix := fmt.Sprintf("/%d", f.Size)
				if cr := resp.Header.Get("Content-Range"); !strings.HasSuffix(cr, wantSuffix) {
					t.Fatalf("HuggingFace %s Content-Range = %q, want suffix %q", f.Name, cr, wantSuffix)
				}
				t.Logf("HuggingFace OK: %s (%d bytes)", f.Name, f.Size)
			}
		})

	}
	t.Run("GHCR_ImageManifest", func(t *testing.T) {
		const repo = "tsurankirill/llms"
		tokReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ghcr.io/token?service=ghcr.io&scope=repository:"+repo+":pull", nil)
		if err != nil {
			t.Fatal(err)
		}
		tokResp, err := client.Do(tokReq)
		if err != nil {
			t.Fatalf("GHCR token request failed: %v", err)
		}
		defer tokResp.Body.Close()
		var tok struct {
			Token string `json:"token"`
		}
		_ = json.NewDecoder(tokResp.Body).Decode(&tok)
		if tokResp.StatusCode != http.StatusOK || tok.Token == "" {
			t.Fatalf("GHCR token status = %d", tokResp.StatusCode)
		}
		const accept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
		fetchManifest := func(ref string) ([]byte, string) {
			manReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ghcr.io/v2/"+repo+"/manifests/"+ref, nil)
			if err != nil {
				t.Fatal(err)
			}
			manReq.Header.Set("Authorization", "Bearer "+tok.Token)
			manReq.Header.Set("Accept", accept)
			manResp, err := client.Do(manReq)
			if err != nil {
				t.Fatalf("GHCR manifest %s check failed: %v", ref, err)
			}
			defer manResp.Body.Close()
			if manResp.StatusCode != http.StatusOK {
				t.Fatalf("GHCR ghcr.io/%s:%s status = %d", repo, ref, manResp.StatusCode)
			}
			raw, err := io.ReadAll(io.LimitReader(manResp.Body, 1<<20))
			if err != nil {
				t.Fatal(err)
			}
			return raw, manResp.Header.Get("Docker-Content-Digest")
		}
		raw, digest := fetchManifest("latest")
		var doc struct {
			Config struct {
				Digest string `json:"digest"`
			} `json:"config"`
			Manifests []struct {
				Digest   string `json:"digest"`
				Platform struct {
					OS           string `json:"os"`
					Architecture string `json:"architecture"`
				} `json:"platform"`
			} `json:"manifests"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("GHCR manifest JSON invalid: %v", err)
		}
		if len(doc.Manifests) > 0 {
			child := ""
			for _, m := range doc.Manifests {
				if m.Platform.OS == "linux" && m.Platform.Architecture == "amd64" {
					child = m.Digest
					break
				}
			}
			if child == "" {
				t.Fatalf("GHCR OCI index missing linux/amd64 child manifest")
			}
			childRaw, _ := fetchManifest(child)
			if err := json.Unmarshal(childRaw, &doc); err != nil {
				t.Fatalf("GHCR child manifest JSON invalid: %v", err)
			}
		}
		if doc.Config.Digest == "" {
			t.Fatalf("GHCR linux/amd64 manifest missing config digest")
		}
		blobReq, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://ghcr.io/v2/"+repo+"/blobs/"+doc.Config.Digest, nil)
		if err != nil {
			t.Fatal(err)
		}
		blobReq.Header.Set("Authorization", "Bearer "+tok.Token)
		blobResp, err := client.Do(blobReq)
		if err != nil {
			t.Fatalf("GHCR config blob check failed: %v", err)
		}
		blobResp.Body.Close()
		if blobResp.StatusCode != http.StatusOK {
			t.Fatalf("GHCR config blob %s status = %d", doc.Config.Digest, blobResp.StatusCode)
		}
		t.Logf("GHCR image ghcr.io/%s:latest OK: digest=%s config=%s", repo, digest, doc.Config.Digest)
	})

	t.Run("Strata_TargetPathsExist", func(t *testing.T) {
		rawDocker, err := os.ReadFile("../../image/Dockerfile")
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(`ARG STRATA_COMMIT=([0-9a-f]{40})`).FindStringSubmatch(string(rawDocker))
		if len(m) != 2 {
			t.Fatal("Dockerfile missing pinned 40-hex STRATA_COMMIT")
		}
		targetCommit := m[1]
		for _, path := range []string{
			"engine/CMakeLists.txt",
			"engine/src/nemochonk/CMakeLists.txt",
			"engine/src/nemochonk/ncx/ncx_main.cu",
			"engine/src/nemochonk/ncx/ncx_serve.inc",
			"engine/src/nemochonk/ncx/ncx_vision.hpp",
			"engine/src/glimmer/CMakeLists.txt",
			"engine/src/glimmer/glimmer_main.cpp",
			"engine/src/dsv41/CMakeLists.txt",
			"engine/src/dsv41/ds4_main.cpp",
			"engine/src/dsv41/ds4_direct_gguf.cpp",
			"terminal/requirements.txt",
			"terminal/requirements-build.txt",
			"terminal/serve/server.py",
			"terminal/serve/nemochonk_kind.py",
			"terminal/serve/nemochonk_dialect.py",
			"terminal/serve/nemochonk_images.py",
			"terminal/serve/glimmer_kind.py",
			"terminal/serve/muse_kind.py",
			"terminal/serve/muse_dialect.py",
			"terminal/serve/dsv41_kind.py",
			"terminal/serve/dsml.py",
			"terminal/serve/ds_pictures.py",
			"terminal/strata_control/dsv41_family.py",
			"terminal/tools/strata_tokenizer.py",
			"terminal/tools/qwen4_split_gguf.py",
			"terminal/tools/iq_pack.py",
			"terminal/tools/vision/CMakeLists.txt",
			"terminal/data/draft_vocab_cyrillic.bin",
		} {
			url := "https://raw.githubusercontent.com/Niko1221/Strata/" + targetCommit + "/" + path
			req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Strata %s request failed: %v", path, err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("Strata file %s returned HTTP %d", path, resp.StatusCode)
			}
		}
		t.Logf("Strata (%s) required build/runtime files OK", targetCommit[:7])
	})
}

func TestEnsureAuthorizedKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".ssh", "authorized_keys")
	k1 := "ecdsa-sha2-nistp256 AAAAE2VjZHNhLXNoYTItbmlzdHAyNTY= vast-llm"
	k2 := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIA== host-key"

	if err := ensureAuthorizedKey(path, ""); err == nil {
		t.Fatal("empty key with no existing file must return an error")
	}
	if err := os.WriteFile(path, []byte(k2), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuthorizedKey(path, ""); err != nil {
		t.Fatalf("existing file must be preserved when PUBKEY_B64 is empty: %v", err)
	}
	if err := ensureAuthorizedKey(path, base64.StdEncoding.EncodeToString([]byte(k1+"\n"))); err != nil {
		t.Fatal(err)
	}
	if err := ensureAuthorizedKey(path, base64.StdEncoding.EncodeToString([]byte(k1))); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := k2 + "\n" + k1 + "\n"
	if string(got) != want {
		t.Fatalf("authorized_keys = %q, want %q", string(got), want)
	}
}

func TestLastRequestMetrics(t *testing.T) {
	raw, err := os.ReadFile("testdata/strata-last-request.json")
	if err != nil {
		t.Fatal(err)
	}
	var stats engineStats
	if err = json.Unmarshal(raw, &stats); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	engineMetrics(&b, stats, &requestLog{})
	out := b.String()
	for _, want := range []string{"llm_last_request_decode_tok_s 245.6", "llm_last_request_input_tokens 185207", "llm_last_request_cached_tokens 184803", "llm_last_request_output_tokens 3669", "llm_last_request_first_token_seconds 0.358"} {
		if !strings.Contains(out, want+"\n") {
			t.Fatal(want)
		}
	}
	if strings.Contains(out, "\nllm_last_request_reasoning_tokens ") {
		t.Fatal("invented reasoning count")
	}
	b.Reset()
	engineMetrics(&b, engineStats{}, &requestLog{})
	if strings.Contains(b.String(), "\nllm_last_request_decode_tok_s ") {
		t.Fatal("invented latest request")
	}
	for _, board := range serverDashboards("Vast #123 · Qwen") {
		var def struct{ Title string }
		if json.Unmarshal(board, &def) != nil || !strings.Contains(def.Title, "Vast #123 · Qwen") {
			t.Fatal(def.Title)
		}
	}
}
