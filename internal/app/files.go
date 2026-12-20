// Package app is the VastLLM logic without the window: files next to the exe, the QuickPod API,
// explicit machine selection, renting, the SSH tunnel and the 30-second upkeep tick.
package app

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

const (
	// Label marks the machines rented by this program (the pod's altname at QuickPod).
	Label = "vast-llm"
	// Model is the default name the engine answers to when LLMS_MODEL is unset (image/model.json).
	Model = profiles.Default
	// defaultImage is the container image published from image/ on main.
	defaultImage = "ghcr.io/tsurankirill/llms:latest"
)

// Config is config.json next to the exe.
type Config struct {
	Key string `json:"-"`
	// the account's template (console.quickpod.io → Templates): image ghcr.io/tsurankirill/llms:latest, launch mode docker
	Template    string  `json:"quickpod_template_uuid,omitempty"`
	RateDate    string  `json:"usd_rub_date"`
	LocalPort   int     `json:"local_port"`
	GrafanaPort int     `json:"grafana_port"`
	UsdRub      float64 `json:"usd_rub"`
	// start with Windows (minimized to the tray) and reconnect to the rented machine by itself
	Autostart bool `json:"autostart"`
	// logs\vast-llm-<date>.log next to the exe; files older than this are deleted
	LogDays int `json:"log_retention_days"`
	// extra "debug:" lines in the log file (API calls, SSH attempts, tunnel statistics)
	Debug bool `json:"debug_log"`
}

func defaultConfig() Config { return defaultConfigFor(CloudQuickPod) }

type configFile struct {
	Config
	QuickPodKey string `json:"quickpod_api_key,omitempty"`
	VastKey     string `json:"vast_api_key,omitempty"`
}

// Rented is a known machine whose startup has not completed.
type Rented struct {
	Model   string    `json:"model,omitempty"`
	ID      string    `json:"pod_uuid"`
	Machine int64     `json:"machine"`
	GPU     string    `json:"gpu"`
	VRAMGiB float64   `json:"vram_gib,omitempty"`
	RAMGB   float64   `json:"ram_gb,omitempty"`
	Geo     string    `json:"geo"`
	Dph     float64   `json:"usd_per_hour"`
	Created time.Time `json:"created"`
}

// State is state.json: every rented machine, written right after renting.
type State struct {
	Phase       string    `json:"phase,omitempty"`
	Message     string    `json:"message,omitempty"`
	APIPort     int       `json:"api_port,omitempty"`
	GrafanaPort int       `json:"grafana_port,omitempty"`
	Operation   string    `json:"operation,omitempty"`
	Model       string    `json:"model,omitempty"`
	Provider    string    `json:"provider"` // "quickpod"; a state.json without it is not read
	ID          string    `json:"pod_uuid"`
	Machine     int64     `json:"machine_id"`
	GPU         string    `json:"gpu"`
	VRAMGiB     float64   `json:"vram_gib,omitempty"`
	RAMGB       float64   `json:"ram_gb,omitempty"`
	Geo         string    `json:"geo"`
	Dph         float64   `json:"usd_per_hour"`
	Created     time.Time `json:"created"`
	HostKey     string    `json:"host_key"`
	Blocked     []Block   `json:"blocked"` // machines not to rent for a while, and why
	Pending     []Rented  `json:"pending"`
}

// Block keeps a machine out of the offers until a time: for good when it cannot run the engine (no AVX2, too little
// memory), for hours when it failed once (a download, SSH) - a busy or vanished offer is no fault of the machine.
type Block struct {
	Machine int64     `json:"machine"`
	Until   time.Time `json:"until"`
	Reason  string    `json:"reason"`
}

func now() time.Time { return time.Now().UTC() }

func (c *Core) path(name string) string {
	if c.slot != nil && c.slot.number > 1 && name == "state.json" {
		return filepath.Join(c.Dir, fmt.Sprintf("%s.server-%d.state.json", c.cloud, c.slot.number))
	}
	return filepath.Join(c.Dir, string(c.cloud)+"."+name)
}

// loadConfig reads config.json (creating it on first start) and returns what the user still has to do, if anything.
func (c *Core) loadConfig() string {
	if c.slot != nil {
		return ""
	}
	name := string(c.cloud) + ".config.json"
	file := configFile{Config: defaultConfigFor(c.cloud)}
	raw, err := os.ReadFile(c.path("config.json"))
	if os.IsNotExist(err) {
		c.setConfig(file.Config)
		return "создан " + name + " рядом с программой: впишите " + c.cloud.KeyName() + c.templateHint()
	}
	if err == nil {
		err = json.Unmarshal(raw, &file)
	}
	if err != nil {
		return name + " не читается: " + err.Error()
	}
	cfg := file.Config
	if !c.cloud.NeedsTemplate() {
		cfg.Key, cfg.Template = strings.TrimSpace(file.VastKey), ""
	} else {
		cfg.Key = strings.TrimSpace(file.QuickPodKey)
	}
	if cfg.LocalPort < 1 || cfg.LocalPort > 65535 || cfg.GrafanaPort < 1 || cfg.GrafanaPort > 65535 || cfg.LocalPort == cfg.GrafanaPort {
		return "порты в " + name + " должны быть разными, от 1 до 65535"
	}
	if !validNumber(cfg.UsdRub) || cfg.UsdRub <= 0 {
		cfg.UsdRub, cfg.RateDate = 0, "" // the first rate comes from CBR, never a prefilled number
	}
	c.setConfig(cfg)
	if cfg.Key == "" || c.cloud.NeedsTemplate() && strings.TrimSpace(cfg.Template) == "" {
		return "впишите " + c.cloud.KeyName() + c.templateHint() + " в " + name + " и нажмите Up"
	}
	return ""
}

func (c *Core) templateHint() string {
	if c.cloud.NeedsTemplate() {
		return " и quickpod_template_uuid"
	}
	return ""
}

func (c *Core) setConfig(cfg Config) {
	c.configMu.Lock()
	defer c.configMu.Unlock()
	c.mu.Lock()
	c.cfg = cfg
	c.mu.Unlock()
	c.writeConfig(cfg)
}

// writeConfig persists a snapshot. Callers hold configMu to serialize atomic replacements.
func (c *Core) writeConfig(cfg Config) {
	file := configFile{Config: cfg}
	if !c.cloud.NeedsTemplate() {
		file.VastKey = cfg.Key
		file.Template = ""
	} else {
		file.QuickPodKey = cfg.Key
	}
	if err := writeJSON(c.path("config.json"), file); err != nil {
		c.Log(string(c.cloud) + ".config.json не записан: " + err.Error())
	}
}

// saveState replaces state.json by a rename, so a crash never leaves it half-written (no fsync: a power loss can still
// lose the last write). Callers hold c.mu.
func (c *Core) saveState() error {
	if c.slot != nil {
		c.st.APIPort, c.st.GrafanaPort = c.slot.api, c.slot.grafana
	}
	c.st.Provider = string(c.cloud)
	if c.st.Blocked == nil {
		c.st.Blocked = []Block{} // written as [] rather than null
	}
	if c.st.Pending == nil {
		c.st.Pending = []Rented{}
	}
	if err := writeJSON(c.path("state.json"), c.st); err != nil {
		c.logLocked("state.json не записан: " + err.Error())
		return err
	}
	return nil
}

// loadState reads state.json of this provider. Another version's file is skipped: its machine numbers mean nothing at
// QuickPod, and Startup finds this program's machines by their label.
func (c *Core) loadState() {
	raw, err := os.ReadFile(c.path("state.json"))
	if os.IsNotExist(err) {
		return
	}
	var head struct {
		Provider string `json:"provider"`
	}
	if err == nil {
		err = json.Unmarshal(raw, &head)
	}
	if err == nil && head.Provider != string(c.cloud) {
		c.Log(string(c.cloud) + ".state.json от другого облака — машины будут найдены по метке")
		return
	}
	var st State
	if err == nil {
		err = json.Unmarshal(raw, &st)
	}
	if err != nil {
		// not fatal: Startup adopts every machine with our label that QuickPod still lists
		c.Log(string(c.cloud) + ".state.json не читается (" + err.Error() + "), машины будут найдены по метке")
		return
	}
	c.mu.Lock()
	c.st = st
	c.mu.Unlock()
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var logMu sync.Mutex

// Append writes one line to logs\vast-llm-<date>.log, one file per day; usable before Core exists and from crash handlers.
func Append(dir string, cloud Cloud, line string) {
	logMu.Lock()
	defer logMu.Unlock()
	logs := filepath.Join(dir, "logs")
	t := time.Now()
	// a journal that cannot be written has nowhere to report it: the line is dropped
	if os.MkdirAll(logs, 0o755) != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(logs, string(cloud)+"-"+t.Format("2006-01-02")+".log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\r\n", t.Format("2006-01-02 15:04:05.000"), line)
}

// Log goes to the file and to the window.
func (c *Core) Log(line string) {
	if c.slot != nil {
		line = fmt.Sprintf("[сервер %d] %s", c.slot.number, line)
	}
	Append(c.Dir, c.cloud, line)
	if c.OnLog != nil {
		c.OnLog(time.Now().Format("15:04:05 ") + line)
	}
}

func (c *Core) logf(format string, a ...any) { c.Log(fmt.Sprintf(format, a...)) }

// logLocked is Log for callers that hold c.mu: the window callback must not run under the lock.
func (c *Core) logLocked(line string) { go c.Log(line) }

func (c *Core) debugf(format string, a ...any) {
	if c.debug.Load() {
		Append(c.Dir, c.cloud, "debug: "+fmt.Sprintf(format, a...))
	}
}

// cleanLogs deletes day logs older than log_retention_days.
func (c *Core) cleanLogs() {
	days := max(1, c.Config().LogDays)
	files, err := filepath.Glob(filepath.Join(c.Dir, "logs", string(c.cloud)+"-*.log"))
	if err != nil { // Glob fails only on a malformed pattern, e.g. a '[' in the folder name
		c.debugf("журналы не просмотрены: %v", err)
		return
	}
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil || time.Since(info.ModTime()) < time.Duration(days)*24*time.Hour {
			continue
		}
		if err := os.Remove(f); err != nil {
			c.debugf("старый журнал %s не удалён: %v", filepath.Base(f), err)
			continue
		}
		c.debugf("удалён старый журнал %s", filepath.Base(f))
	}
}
