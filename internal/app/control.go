package app

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/TsuranKirill/llms/internal/profiles"
)

// UpOptions configures programmatic or dialog-driven machine selection in UpWith.
type UpOptions struct {
	resumeOnly bool
	reconnect  bool
	Additional bool   `json:"additional,omitempty"`
	Model      string `json:"model,omitempty"`
	OfferID    string `json:"offer_id,omitempty"`
	Cheapest   bool   `json:"cheapest,omitempty"`
	GPU        string `json:"gpu,omitempty"`
	Dialog     bool   `json:"dialog,omitempty"`
	Wait       bool   `json:"wait,omitempty"`
}

// StatusReport is the complete state of the cloud runner for CLI and control bridge output.
type StatusReport struct {
	Servers       []ServerInfo `json:"servers,omitempty"`
	Cloud         string       `json:"cloud"`
	Profile       string       `json:"profile"`
	GUI           bool         `json:"gui"`
	PID           int          `json:"pid,omitempty"`
	Phase         string       `json:"phase"`
	PhaseName     string       `json:"phase_name"`
	Message       string       `json:"message"`
	Tunnel        bool         `json:"tunnel"`
	APIURL        string       `json:"api_url"`
	APIReady      bool         `json:"api_ready"`
	GrafanaURL    string       `json:"grafana_url"`
	Model         string       `json:"model"`
	IdleMin       int          `json:"idle_minutes"`
	CreditUSD     *float64     `json:"credit_usd,omitempty"`
	CreditRUB     *float64     `json:"credit_rub,omitempty"`
	CreditChecked *time.Time   `json:"credit_checked_at,omitempty"`
	CreditError   string       `json:"credit_error,omitempty"`
	Rate          float64      `json:"usd_rub"`
	RateDate      string       `json:"usd_rub_date,omitempty"`
	RateError     string       `json:"rate_error,omitempty"`
	Machines      []Machine    `json:"machines"`
	BlockedCount  int          `json:"blocked_count"`
}

// OfferItem is a normalized offer with RUB prices and optional rejection reason for CLI inspection.
type OfferItem struct {
	ID          string  `json:"id"`
	Machine     int64   `json:"machine_id"`
	GPU         string  `json:"gpu"`
	VRAMGiB     float64 `json:"vram_gib"`
	MemoryBW    float64 `json:"memory_bw_gbs,omitempty"`
	RAM         float64 `json:"ram_gb"`
	Threads     int     `json:"threads"`
	CPU         string  `json:"cpu"`
	PCIe        string  `json:"pcie,omitempty"`
	Lanes       string  `json:"lanes,omitempty"`
	CUDA        float64 `json:"cuda"`
	Inet        float64 `json:"inet_mbps"`
	Reliability float64 `json:"reliability_pct"`
	FreeDisk    float64 `json:"free_disk_gb"`
	DirectPorts int     `json:"direct_ports"`
	Geo         string  `json:"geo"`
	DphUSD      float64 `json:"dph_usd"`
	DphRUB      float64 `json:"dph_rub"`
	DownloadUSD float64 `json:"download_usd"`
	DownloadRUB float64 `json:"download_rub"`
	Benchmark   string  `json:"benchmark"`
	Reason      string  `json:"reason,omitempty"`
}

// OffersReport summarizes filtered and rejected offers for CLI display.
type OffersReport struct {
	Nearest       []NearOffer    `json:"nearest,omitempty"`
	Cloud         string         `json:"cloud"`
	Rate          float64        `json:"usd_rub"`
	RateDate      string         `json:"usd_rub_date"`
	CreditUSD     *float64       `json:"credit_usd,omitempty"`
	CreditRUB     *float64       `json:"credit_rub,omitempty"`
	TotalRaw      int            `json:"total_raw"`
	AcceptedCount int            `json:"accepted_count"`
	RejectedCount int            `json:"rejected_count"`
	Offers        []OfferItem    `json:"offers"`
	Reasons       []RejectReason `json:"reasons,omitempty"`
	Rejected      []OfferItem    `json:"rejected,omitempty"`
}

// ConfigReport is a redacted view of <cloud>.config.json safe for console and JSON output.
type ConfigReport struct {
	Cloud       string  `json:"cloud"`
	Path        string  `json:"path"`
	KeyName     string  `json:"api_key_field"`
	KeySet      bool    `json:"api_key_set"`
	KeyStatus   string  `json:"api_key_status"`
	Template    string  `json:"quickpod_template_uuid,omitempty"`
	LocalPort   int     `json:"local_port"`
	GrafanaPort int     `json:"grafana_port"`
	UsdRub      float64 `json:"usd_rub"`
	RateDate    string  `json:"usd_rub_date"`
	Autostart   bool    `json:"autostart"`
	LogDays     int     `json:"log_retention_days"`
	Debug       bool    `json:"debug_log"`
}

// DoctorCheck is a single diagnostic check result.
type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// DoctorReport aggregates all diagnostic checks for a cloud profile.
type DoctorReport struct {
	Cloud  string        `json:"cloud"`
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
}

var phaseTitles = map[string]string{
	"unverified":  "Не удалось проверить",
	"checking":    "Проверка",
	"off":         "Выключено",
	"selecting":   "Выбор машины",
	"renting":     "Аренда",
	"booting":     "Запуск",
	"downloading": "Скачивание модели",
	"loading":     "Загрузка модели",
	"ready":       "Работает",
	"stopping":    "Удаление",
	"error":       "Ошибка",
}

// PhaseTitle returns the Russian display name for a phase code.
func PhaseTitle(phase string) string {
	if name, ok := phaseTitles[phase]; ok {
		return name
	}
	return phase
}

// SetTestEndpoints overrides the provider base URL, CBR rate URL, and poll interval for tests.
func (c *Core) SetTestEndpoints(baseURL, ratesURL string, poll time.Duration) {
	if poll > 0 {
		c.poll = poll
	}
	if ratesURL != "" {
		c.rates = ratesURL
	}
	if baseURL != "" {
		if p, ok := c.p.(TestEndpointConfigurable); ok {
			p.SetTestEndpoints(baseURL, time.Millisecond)
		}
	}
}

// EnsureLoaded loads ssh_key.pem, state.json, and config.json without starting background loops.
func (c *Core) EnsureLoaded() (string, error) {
	if c.slot != nil {
		return "", nil
	}
	c.mu.Lock()
	hasSigner := c.signer != nil
	c.mu.Unlock()
	if !hasSigner {
		signer, pub, err := loadKey(c.path("ssh_key.pem"))
		if err != nil {
			return "", err
		}
		c.mu.Lock()
		c.signer, c.pub = signer, pub
		c.mu.Unlock()
	}
	c.loadState()
	hint := c.loadConfig()
	c.debug.Store(c.Config().Debug)
	return hint, nil
}

// UpWith rents a machine using programmatic options (OfferID or Cheapest) or the GUI chooser.
func (c *Core) UpWith(ctx context.Context, opts UpOptions) error {
	if c.fleet != nil {
		return c.fleet.up(ctx, opts)
	}
	if err := opts.validateModel(); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(ctx)
	waitBusy := opts.OfferID != "" || opts.Cheapest || opts.Wait
	if waitBusy {
		waitTimer := time.NewTimer(15 * time.Second)
		defer waitTimer.Stop()
		select {
		case c.busy <- struct{}{}:
		case <-runCtx.Done():
			cancel()
			return runCtx.Err()
		case <-waitTimer.C:
			cancel()
			return fmt.Errorf("программа занята (%s)", c.View().Phase)
		}
		c.mu.Lock()
		c.cancelUp = cancel
		c.mu.Unlock()
	} else {
		c.mu.Lock()
		select {
		case c.busy <- struct{}{}:
			c.cancelUp = cancel
		default:
			c.mu.Unlock()
			cancel()
			return fmt.Errorf("операция уже выполняется (%s)", c.View().Phase)
		}
		c.mu.Unlock()
	}
	defer func() {
		cancel()
		c.mu.Lock()
		c.cancelUp = nil
		c.mu.Unlock()
		<-c.busy
	}()

	if _, err := c.EnsureLoaded(); err != nil {
		c.set("error", err.Error())
		return err
	}
	if hint := c.loadConfig(); hint != "" {
		c.set("error", hint)
		return errors.New(hint)
	}
	c.debug.Store(c.Config().Debug)

	if v := c.View(); len(v.Machines) > 0 && opts.Model != "" && opts.Model != v.Model {
		return fmt.Errorf("на машине уже выбрана модель %s", v.Model)
	}
	if opts.resumeOnly && len(c.View().Machines) == 0 {
		return errors.New("аренда уже завершена")
	}
	if opts.reconnect {
		c.closeTunnel()
	}
	choose := c.Choose
	if opts.Dialog && c.OnShow != nil {
		c.OnShow()
	}
	if opts.OfferID != "" || opts.Cheapest {
		choose = c.programmaticChoose(opts)
	}
	err := c.upWith(runCtx, choose)
	if err != nil && runCtx.Err() == nil {
		c.set("error", err.Error())
	}
	return err
}

func (opts UpOptions) validateModel() error {
	if _, err := modelEnvironment(opts.Model); err != nil {
		return err
	}
	if opts.Dialog && opts.Model != "" {
		return errors.New("при --dialog выберите модель в окне")
	}
	return nil
}

func matchesGPU(gpuName, filter string) bool {
	f := strings.TrimSpace(filter)
	if f == "" || strings.EqualFold(f, AllGPUs) || strings.EqualFold(f, "all") {
		return true
	}
	g := strings.ToUpper(strings.TrimSpace(gpuName))
	u := strings.ToUpper(f)
	return g == u || strings.Contains(g, u)
}

func (c *Core) programmaticChoose(opts UpOptions) Choose {
	attempts := 0
	return func(ctx context.Context, load func(context.Context) (SelectionData, error)) (Offer, bool, error) {
		attempts++
		if opts.OfferID != "" && attempts > 1 {
			return Offer{}, false, fmt.Errorf("предложение %s уже занято", opts.OfferID)
		}
		if attempts > 3 {
			return Offer{}, false, errors.New("не удалось арендовать машину после 3 попыток (предложения заняты)")
		}
		d, err := load(ctx)
		if err != nil {
			return Offer{}, false, err
		}
		if opts.OfferID != "" {
			for _, o := range d.List.Offers {
				if o.ID == opts.OfferID {
					return o.forModel(opts.Model), true, nil
				}
			}
			// Check whether the offer exists in raw offers but was rejected by hardware filters.
			if all, rawErr := c.p.Offers(ctx); rawErr == nil {
				c.mu.Lock()
				blocked := c.blockedLocked()
				c.mu.Unlock()
				for _, o := range all {
					if o.ID == opts.OfferID {
						if reason := rejection(o, blocked); reason != "" {
							return Offer{}, false, fmt.Errorf("предложение %s отклонено фильтром: %s", opts.OfferID, readableRejection(reason))
						}
					}
				}
			}
			return Offer{}, false, fmt.Errorf("подходящее предложение с ID %s не найдено", opts.OfferID)
		}
		for _, o := range d.List.Offers {
			if matchesGPU(o.GPU, opts.GPU) {
				return o.forModel(opts.Model), true, nil
			}
		}
		if opts.GPU != "" {
			return Offer{}, false, fmt.Errorf("нет подходящих предложений для фильтра GPU %q (всего подходящих: %d, отсеяно: %d)", opts.GPU, len(d.List.Offers), d.List.Rejected)
		}
		return Offer{}, false, fmt.Errorf("нет подходящих предложений в %s (отсеяно фильтром: %d)", c.p.Name(), d.List.Rejected)
	}
}

func localModelID(port int) string {
	if port <= 0 {
		return ""
	}
	client := &http.Client{Timeout: 1500 * time.Millisecond}
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/v1/models", port), nil)
	if err != nil {
		return ""
	}
	req.Close = true
	resp, err := client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var models struct{ Data []struct{ ID string } }
	if json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&models) != nil || len(models.Data) != 1 {
		return ""
	}
	return models.Data[0].ID
}

func probeLocalAPI(port int) bool {
	id := localModelID(port)
	_, known := profiles.Lookup(id)
	return known
}

// StatusReport returns a snapshot of the runner state. When liveGUI is false, it queries the cloud directly.
func (c *Core) StatusReport(ctx context.Context, liveGUI bool, pid int) StatusReport {
	if c.fleet != nil {
		return c.fleet.status(ctx, liveGUI, pid)
	}
	var apiReady bool
	if !liveGUI {
		hint, loadErr := c.EnsureLoaded()
		var podsErr error
		var rented map[string]Pod
		if c.Config().UsdRub <= 0 {
			_ = c.refreshRate(ctx)
		}
		if c.Config().Key != "" {
			_, _ = c.refreshCredit(ctx)
			pods, err := c.ourPods()
			podsErr = err
			if err == nil {
				c.mu.Lock()
				rented = map[string]Pod{}
				for _, p := range pods {
					rented[p.UUID] = p
				}
				if c.st.ID != "" {
					if _, ok := rented[c.st.ID]; !ok {
						c.st.ID = ""
					}
				}
				var pending []Rented
				for _, r := range c.st.Pending {
					if _, ok := rented[r.ID]; ok {
						pending = append(pending, r)
					}
				}
				for id, p := range rented {
					if id != c.st.ID && !slices.ContainsFunc(pending, func(r Rented) bool { return r.ID == id }) {
						pending = append(pending, Rented{"", id, p.Machine, p.GPU, p.Geo, p.Dph, now()})
					}
				}
				c.st.Pending = pending
				c.mu.Unlock()
			}
		}
		v := c.View()
		apiReady = localModelID(v.Cfg.LocalPort) == v.Model
		phase, msg := v.Phase, v.Message
		if loadErr != nil {
			phase, msg = "error", loadErr.Error()
		} else if hint != "" {
			phase, msg = "error", hint
		} else if podsErr != nil {
			phase, msg = "error", "Не удалось проверить список машин в "+c.p.Name()+": "+podsErr.Error()
		} else if len(v.Machines) > 0 {
			if apiReady {
				phase, msg = "ready", "API модели отвечает на локальном порту"
			} else {
				phase, msg = "booting", "машина арендована в облаке (GUI не запущен)"
				if pod, ok := rented[v.Machines[0].ID]; ok {
					prefix := c.p.Name() + " #" + short(pod.UUID) + ": "
					if reason := pod.fatalBootError(); reason != "" {
						phase, msg = "error", prefix+reason
					} else if !pod.running() {
						progress := newPullTracker(registryManifest{}).observe(pod.State, pod.StatusMsg)
						msg = prefix + strings.TrimSuffix(progress.describe(), ". Ждём новый статус")
					}
				}
			}
		} else {
			phase, msg = "off", "машин нет"
		}
		c.mu.Lock()
		c.phase, c.message = phase, msg
		c.mu.Unlock()
	}

	v := c.View()
	c.mu.Lock()
	blockedCount := len(c.blockedLocked())
	c.mu.Unlock()

	if liveGUI && (c.slot == nil || v.Tunnel) {
		apiReady = localModelID(v.Cfg.LocalPort) == v.Model
	}
	var creditChecked *time.Time
	if !v.CreditChecked.IsZero() {
		creditChecked = &v.CreditChecked
	}
	var creditUSD, creditRUB *float64
	if v.Credit != nil {
		usd := *v.Credit
		creditUSD = &usd
		if v.Cfg.UsdRub > 0 {
			rub := usd * v.Cfg.UsdRub
			creditRUB = &rub
		}
	}
	machines := v.Machines
	if machines == nil {
		machines = []Machine{}
	}
	return StatusReport{
		Cloud:         c.cloud.Name(),
		Profile:       string(c.cloud),
		GUI:           liveGUI,
		PID:           pid,
		Phase:         v.Phase,
		PhaseName:     PhaseTitle(v.Phase),
		Message:       v.Message,
		Tunnel:        v.Tunnel || apiReady,
		APIURL:        fmt.Sprintf("http://127.0.0.1:%d/v1", v.Cfg.LocalPort),
		APIReady:      apiReady,
		GrafanaURL:    fmt.Sprintf("http://127.0.0.1:%d/d/llm-metrics", v.Cfg.GrafanaPort),
		Model:         v.Model,
		IdleMin:       v.IdleMin,
		CreditChecked: creditChecked,
		CreditError:   v.CreditError,
		CreditUSD:     creditUSD,
		CreditRUB:     creditRUB,
		Rate:          v.Cfg.UsdRub,
		RateDate:      v.Cfg.RateDate,
		RateError:     v.RateError,
		Machines:      machines,
		BlockedCount:  blockedCount,
	}
}

func toOfferItem(o Offer, rate float64, reason string) OfferItem {
	return OfferItem{
		ID:          o.ID,
		Machine:     o.Machine,
		GPU:         o.GPU,
		VRAMGiB:     o.VRAMMiB / 1024,
		MemoryBW:    o.MemoryBW,
		RAM:         o.RAM,
		Threads:     o.Threads,
		CPU:         o.CPU,
		PCIe:        o.PCIe,
		Lanes:       strings.TrimPrefix(o.Lanes, "x"),
		CUDA:        o.CUDA,
		Inet:        o.Inet,
		Reliability: o.Reliability,
		FreeDisk:    o.FreeDisk,
		DirectPorts: o.DirectPorts,
		Geo:         o.Geo,
		DphUSD:      o.Dph,
		DphRUB:      o.Dph * rate,
		DownloadUSD: o.DownloadUSD,
		DownloadRUB: o.DownloadUSD * rate,
		Benchmark:   Benchmark(o),
		Reason:      reason,
	}
}

// OffersReport fetches and filters cloud offers for CLI display.
func (c *Core) OffersReport(ctx context.Context, gpuFilter, model string, limit int, includeRejected bool) (OffersReport, error) {
	if _, err := modelEnvironment(model); err != nil {
		return OffersReport{}, err
	}
	if _, err := c.EnsureLoaded(); err != nil {
		return OffersReport{}, err
	}
	_ = c.refreshRate(ctx)
	cfg := c.Config()
	rate := cfg.UsdRub
	c.mu.Lock()
	blocked := c.blockedLocked()
	c.mu.Unlock()

	all, err := c.p.Offers(ctx)
	if err != nil {
		return OffersReport{}, err
	}
	filtered := FilterOffers(all, blocked)

	rep := OffersReport{
		Cloud:         c.cloud.Name(),
		Rate:          rate,
		RateDate:      cfg.RateDate,
		TotalRaw:      len(all),
		AcceptedCount: len(filtered.Offers),
		RejectedCount: filtered.Rejected,
		Nearest:       filtered.Nearest,
		Offers:        []OfferItem{},
		Reasons:       filtered.Reasons,
	}
	if cfg.Key != "" {
		if credit, err := c.p.Credit(ctx); err == nil {
			rep.CreditUSD = &credit
			if rate > 0 {
				rub := credit * rate
				rep.CreditRUB = &rub
			}
		}
	}
	for _, o := range filtered.Offers {
		if !matchesGPU(o.GPU, gpuFilter) {
			continue
		}
		rep.Offers = append(rep.Offers, toOfferItem(o.forModel(model), rate, ""))
		if limit > 0 && len(rep.Offers) >= limit {
			break
		}
	}
	if includeRejected {
		for _, o := range all {
			reason := rejection(o, blocked)
			if reason == "" || !matchesGPU(o.GPU, gpuFilter) {
				continue
			}
			rep.Rejected = append(rep.Rejected, toOfferItem(o.forModel(model), rate, readableRejection(reason)))
			if limit > 0 && len(rep.Rejected) >= limit {
				break
			}
		}
	}
	return rep, nil
}

// ExecSSH runs a shell command on the active rented container.
func (c *Core) ExecSSH(ctx context.Context, command string) (string, error) {
	if c.fleet != nil {
		if err := c.fleet.load(); err != nil {
			return "", err
		}
		return c.fleet.defaultWorker().ExecSSH(ctx, command)
	}
	if strings.TrimSpace(command) == "" {
		return "", errors.New("пустая SSH-команда")
	}
	if t := c.tunnel(); t.alive() {
		return execSSHClient(ctx, t.client, command)
	}
	if _, err := c.EnsureLoaded(); err != nil {
		return "", err
	}
	c.mu.Lock()
	id, hostKey := c.st.ID, c.st.HostKey
	if id == "" && len(c.st.Pending) > 0 {
		id = c.st.Pending[0].ID
		hostKey = ""
	}
	signer := c.signer
	c.mu.Unlock()

	if id == "" {
		pods, err := c.ourPods()
		if err != nil {
			return "", err
		}
		if len(pods) == 0 {
			return "", errors.New("нет арендованных машин")
		}
		id = pods[0].UUID
		hostKey = ""
	}
	pod, err := c.p.Pod(ctx, id)
	if err != nil {
		return "", err
	}
	if pod == nil {
		return "", fmt.Errorf("машина %s не найдена в %s", short(id), c.p.Name())
	}
	addr, err := c.p.SSHAddress(*pod)
	if err != nil {
		return "", fmt.Errorf("машина %s (%s): %w", short(id), pod.State, err)
	}
	client, _, err := dialSSH(ctx, addr, signer, hostKey)
	if err != nil {
		return "", err
	}
	defer client.Close()
	return execSSHClient(ctx, client, command)
}

func execSSHClient(ctx context.Context, client *ssh.Client, command string) (string, error) {
	s, err := client.NewSession()
	if err != nil {
		return "", err
	}
	defer s.Close()
	type res struct {
		out []byte
		err error
	}
	done := make(chan res, 1)
	go func() {
		out, err := s.CombinedOutput(command)
		done <- res{out, err}
	}()
	select {
	case r := <-done:
		return strings.TrimSpace(string(r.out)), r.err
	case <-ctx.Done():
		_ = s.Close()
		return "", ctx.Err()
	}
}

// RemoteLogs collects /opt/llm/state, GPU status, and recent lines of container logs via SSH.
func (c *Core) RemoteLogs(ctx context.Context, tailLines int) (string, error) {
	if tailLines <= 0 {
		tailLines = 40
	}
	script := fmt.Sprintf(
		`echo "=== /opt/llm/state ==="; cat /opt/llm/state 2>/dev/null || echo "(нет файла)"; `+
			`echo ""; echo "=== GPU ==="; nvidia-smi --query-gpu=name,power.limit,memory.used,memory.total,utilization.gpu --format=csv,noheader 2>/dev/null || echo "(nvidia-smi недоступен)"; `+
			`for f in /var/log/llmd-boot.log /var/log/llm/llmd.log /var/log/llm/prepare.log /var/log/llm/strata.log /var/log/llm/engine.log; do `+
			`if [ -f "$f" ]; then echo ""; echo "=== $f (последние %d строк) ==="; tail -n %d "$f"; fi; done`,
		tailLines, tailLines,
	)
	return c.ExecSSH(ctx, script)
}

// ClearBlocks removes temporary or permanent host blocks from <cloud>.state.json (all when machineID == 0).
func (c *Core) ClearBlocks(machineID int64) int {
	_, _ = c.EnsureLoaded()
	c.mu.Lock()
	defer c.mu.Unlock()
	before := len(c.st.Blocked)
	if machineID <= 0 {
		c.st.Blocked = []Block{}
	} else {
		var keep []Block
		for _, b := range c.st.Blocked {
			if b.Machine != machineID {
				keep = append(keep, b)
			}
		}
		c.st.Blocked = keep
	}
	removed := before - len(c.st.Blocked)
	if removed > 0 {
		_ = c.saveState()
	}
	return removed
}

// ConfigReport returns a safe view of the current configuration with the API key masked.
func (c *Core) ConfigReport() ConfigReport {
	_, _ = c.EnsureLoaded()
	cfg := c.Config()
	status := "[не задан]"
	if cfg.Key != "" {
		status = "[задан]"
	}
	return ConfigReport{
		Cloud:       c.cloud.Name(),
		Path:        c.path("config.json"),
		KeyName:     c.cloud.KeyName(),
		KeySet:      cfg.Key != "",
		KeyStatus:   status,
		Template:    cfg.Template,
		LocalPort:   cfg.LocalPort,
		GrafanaPort: cfg.GrafanaPort,
		UsdRub:      cfg.UsdRub,
		RateDate:    cfg.RateDate,
		Autostart:   cfg.Autostart,
		LogDays:     cfg.LogDays,
		Debug:       cfg.Debug,
	}
}

// SetConfigField updates a single configuration field and persists <cloud>.config.json.
func (c *Core) SetConfigField(key, val string) (ConfigReport, error) {
	_, _ = c.EnsureLoaded()
	cfg := c.Config()
	k := strings.ToLower(strings.TrimSpace(key))
	v := strings.TrimSpace(val)

	switch k {
	case "local_port":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			return ConfigReport{}, errors.New("local_port должен быть числом от 1 до 65535")
		}
		if n == cfg.GrafanaPort {
			return ConfigReport{}, errors.New("local_port и grafana_port должны различаться")
		}
		cfg.LocalPort = n
	case "grafana_port":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 65535 {
			return ConfigReport{}, errors.New("grafana_port должен быть числом от 1 до 65535")
		}
		if n == cfg.LocalPort {
			return ConfigReport{}, errors.New("local_port и grafana_port должны различаться")
		}
		cfg.GrafanaPort = n
	case "autostart":
		b, err := strconv.ParseBool(v)
		if err != nil {
			return ConfigReport{}, errors.New("autostart должен быть true или false")
		}
		cfg.Autostart = b
	case "log_retention_days", "log_days":
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 3650 {
			return ConfigReport{}, errors.New("log_retention_days должен быть от 1 до 3650")
		}
		cfg.LogDays = n
	case "debug_log", "debug":
		b, err := strconv.ParseBool(v)
		if err != nil {
			return ConfigReport{}, errors.New("debug_log должен быть true или false")
		}
		cfg.Debug = b
		c.debug.Store(b)
	case "quickpod_template_uuid", "template":
		if !c.cloud.NeedsTemplate() {
			return ConfigReport{}, errors.New("quickpod_template_uuid используется только в профиле QuickPod")
		}
		if v == "" {
			return ConfigReport{}, errors.New("quickpod_template_uuid не может быть пустым")
		}
		cfg.Template = v
	default:
		return ConfigReport{}, fmt.Errorf("неизвестный или защищённый параметр %q (доступны: local_port, grafana_port, autostart, log_retention_days, debug_log, quickpod_template_uuid)", key)
	}
	c.setConfig(cfg)
	if k == "autostart" && c.OnSyncAutostart != nil {
		c.OnSyncAutostart()
	}
	c.Log(fmt.Sprintf("CLI обновил настройку %s=%s", k, v))
	return c.ConfigReport(), nil
}

// ReadLogs returns the path and last tailLines lines of the latest log file for this cloud.
func (c *Core) ReadLogs(tailLines int) (string, []string, error) {
	if tailLines <= 0 {
		tailLines = 50
	}
	pattern := filepath.Join(c.Dir, "logs", string(c.cloud)+"-*.log")
	files, err := filepath.Glob(pattern)
	if err != nil {
		return "", nil, err
	}
	if len(files) == 0 {
		return "", nil, nil
	}
	slices.Sort(files)
	latest := files[len(files)-1]
	raw, err := os.ReadFile(latest)
	if err != nil {
		return latest, nil, err
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	if c.slot != nil {
		lines = slices.DeleteFunc(lines, func(l string) bool { return !isServerLog(l, c.slot.number) })
	}
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	return latest, lines, nil
}

// Doctor runs end-to-end read-only checks for config, SSH keys, CBR rate, cloud API, GHCR image, and ZCode config.
func (c *Core) Doctor(ctx context.Context) DoctorReport {
	var checks []DoctorCheck
	add := func(name string, ok bool, detail string) {
		checks = append(checks, DoctorCheck{Name: name, OK: ok, Detail: detail})
	}

	hint, keyErr := c.EnsureLoaded()
	cfg := c.Config()
	if keyErr != nil {
		add("ssh_key", false, keyErr.Error())
	} else {
		fp := ""
		if c.signer != nil {
			fp = ssh.FingerprintSHA256(c.signer.PublicKey())
		}
		add("ssh_key", true, fmt.Sprintf("%s (%s)", filepath.Base(c.path("ssh_key.pem")), fp))
	}

	if hint != "" {
		add("config", false, hint)
	} else {
		detail := fmt.Sprintf("%s, порты %d/%d, ключ задан", filepath.Base(c.path("config.json")), cfg.LocalPort, cfg.GrafanaPort)
		if c.cloud.NeedsTemplate() {
			detail += fmt.Sprintf(", шаблон %s", cfg.Template)
		}
		add("config", true, detail)
	}

	if err := c.refreshRate(ctx); err != nil {
		if c.Config().UsdRub > 0 {
			add("cbr_rate", true, fmt.Sprintf("ЦБ недоступен (%v), используется сохранённый %.2f ₽/$ от %s", err, c.Config().UsdRub, c.Config().RateDate))
		} else {
			add("cbr_rate", false, fmt.Sprintf("курс ЦБ не получен: %v", err))
		}
	} else {
		add("cbr_rate", true, fmt.Sprintf("1 $ = %.2f ₽ (курс ЦБ от %s)", c.Config().UsdRub, c.Config().RateDate))
	}
	rate := c.Config().UsdRub

	if cfg.Key == "" {
		add("cloud_auth", false, "API-ключ не задан")
	} else {
		credit, creditErr := c.p.Credit(ctx)
		pods, podsErr := c.p.Pods(ctx)
		if creditErr != nil || podsErr != nil {
			err := cmp.Or(creditErr, podsErr)
			add("cloud_auth", false, err.Error())
		} else {
			ours := 0
			for _, p := range pods {
				if c.p.Owns(p) {
					ours++
				}
			}
			bal := fmt.Sprintf("$%.2f", credit)
			if rate > 0 {
				bal = fmt.Sprintf("%.0f ₽ ($%.2f)", credit*rate, credit)
			}
			add("cloud_auth", true, fmt.Sprintf("баланс %s, машин программы: %d (всего в аккаунте: %d)", bal, ours, len(pods)))
		}
		if reg, ok := c.p.(SSHKeyRegistrar); ok && c.pub != "" {
			if registered, err := reg.HasSSHKey(ctx, c.pub); err != nil {
				add("cloud_ssh_key", false, fmt.Sprintf("проверка SSH-ключа в %s: %v", c.cloud.Name(), err))
			} else if !registered {
				add("cloud_ssh_key", false, "SSH-ключ ещё не зарегистрирован")
			} else {
				add("cloud_ssh_key", true, fmt.Sprintf("публичный SSH-ключ зарегистрирован в аккаунте %s", c.cloud.Name()))
			}
		}
	}

	if cfg.Key != "" || c.cloud.AllowPublicOffers() {
		all, err := c.p.Offers(ctx)
		if err != nil {
			add("offers", false, err.Error())
		} else {
			c.mu.Lock()
			blocked := c.blockedLocked()
			c.mu.Unlock()
			filtered := FilterOffers(all, blocked)
			if len(filtered.Offers) == 0 {
				add("offers", false, fmt.Sprintf("получено %d предложений, подходящих: 0", len(all)))
			} else {
				best := filtered.Offers[0]
				price := fmt.Sprintf("$%.3f/ч", best.Dph)
				if rate > 0 {
					price = fmt.Sprintf("%.1f ₽/ч", best.Dph*rate)
				}
				add("offers", true, fmt.Sprintf("подходящих: %d из %d, от %s (%s)", len(filtered.Offers), len(all), price, best.GPU))
			}
		}
	}

	if digest, err := checkGHCRImage(ctx, c.http, defaultImage); err != nil {
		add("ghcr_image", false, fmt.Sprintf("%s: %v", defaultImage, err))
	} else {
		add("ghcr_image", true, fmt.Sprintf("%s доступен (%s)", defaultImage, digest))
	}

	apiReady := probeLocalAPI(cfg.LocalPort)
	if apiReady {
		add("local_ports", true, fmt.Sprintf("API 127.0.0.1:%d отвечает (/v1/models OK)", cfg.LocalPort))
	} else {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", cfg.LocalPort))
		if err == nil {
			l.Close()
			add("local_ports", true, fmt.Sprintf("порт API 127.0.0.1:%d свободен (ожидает запуска)", cfg.LocalPort))
		} else {
			add("local_ports", false, fmt.Sprintf("порт 127.0.0.1:%d занят другим процессом, но /v1/models не отвечает", cfg.LocalPort))
		}
	}

	if c.fleet != nil {
		ep, e := c.zEndpoints()
		path, pe := zPath()
		raw, re := os.ReadFile(path)
		if e != nil || pe != nil || re != nil {
			add("zcode_config", false, "конфигурация ZCode недоступна")
		} else {
			for _, target := range ep {
				updated, e := updateZCode(raw, []zEndpoint{target})
				ok := e == nil && bytes.Equal(updated, raw)
				name := slotID(target.cloud, target.n)
				msg := fmt.Sprintf("%s · API :%d · модели и reasoning", name, target.port)
				if !ok {
					msg += " · ожидается синхронизация"
				}
				add("zcode_"+name, ok, msg)
			}
		}
	} else if zCheck, ok, present := checkZCodeProvider(c.cloud, cfg.LocalPort); present {
		add("zcode_config", ok, zCheck)
	}

	allOK := true
	for _, ch := range checks {
		if !ch.OK {
			allOK = false
			break
		}
	}
	return DoctorReport{Cloud: c.cloud.Name(), OK: allOK, Checks: checks}
}

type registryLayer struct {
	ID   string // first 12 hex chars of sha256 digest (matches docker pull output)
	Size int64
}

type registryManifest struct {
	Digest       string
	ConfigDigest string
	Layers       []registryLayer
	TotalBytes   int64
}

func checkGHCRImage(ctx context.Context, client *http.Client, image string) (string, error) {
	m, err := fetchGHCRManifest(ctx, client, image)
	if err != nil {
		return "", err
	}
	return m.Digest, nil
}

func fetchGHCRManifest(ctx context.Context, client *http.Client, image string) (registryManifest, error) {
	trimmed := strings.TrimPrefix(image, "ghcr.io/")
	repo, tag, ok := strings.Cut(trimmed, ":")
	if !ok {
		tag = "latest"
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	tokReq, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://ghcr.io/token?service=ghcr.io&scope=repository:"+repo+":pull", nil)
	if err != nil {
		return registryManifest{}, err
	}
	tokResp, err := client.Do(tokReq)
	if err != nil {
		return registryManifest{}, err
	}
	defer tokResp.Body.Close()
	var tok struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(tokResp.Body).Decode(&tok)
	if tokResp.StatusCode != http.StatusOK || tok.Token == "" {
		return registryManifest{}, fmt.Errorf("token HTTP %d", tokResp.StatusCode)
	}
	return fetchRegistryManifest(ctx, client, "https://ghcr.io", tok.Token, repo, tag)
}

const ociManifestAccept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

// verifyRegistryManifest resolves an image tag (following an OCI index/manifest list to linux/amd64 if present)
// and verifies that both the target manifest and its config blob exist.
func verifyRegistryManifest(ctx context.Context, client *http.Client, registryURL, token, repo, ref string) (string, error) {
	m, err := fetchRegistryManifest(ctx, client, registryURL, token, repo, ref)
	if err != nil {
		return "", err
	}
	return m.Digest, nil
}

func fetchRegistryManifest(ctx context.Context, client *http.Client, registryURL, token, repo, ref string) (registryManifest, error) {
	fetch := func(target string) ([]byte, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, registryURL+"/v2/"+repo+"/manifests/"+target, nil)
		if err != nil {
			return nil, "", err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		req.Header.Set("Accept", ociManifestAccept)
		resp, err := client.Do(req)
		if err != nil {
			return nil, "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, "", fmt.Errorf("manifest %s HTTP %d", target, resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return nil, "", err
		}
		return raw, resp.Header.Get("Docker-Content-Digest"), nil
	}

	raw, digest, err := fetch(ref)
	if err != nil {
		return registryManifest{}, err
	}
	var doc struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Layers []struct {
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"layers"`
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return registryManifest{}, fmt.Errorf("invalid manifest JSON: %w", err)
	}
	if len(doc.Manifests) > 0 {
		child := ""
		for _, m := range doc.Manifests {
			if m.Platform.OS == "linux" && m.Platform.Architecture == "amd64" && m.Digest != "" {
				child = m.Digest
				break
			}
		}
		if child == "" {
			return registryManifest{}, errors.New("OCI index has no linux/amd64 manifest")
		}
		childRaw, childDigest, err := fetch(child)
		if err != nil {
			return registryManifest{}, fmt.Errorf("linux/amd64 child %w", err)
		}
		doc.Config.Digest = ""
		doc.Layers = nil
		if err := json.Unmarshal(childRaw, &doc); err != nil {
			return registryManifest{}, fmt.Errorf("invalid child manifest JSON: %w", err)
		}
		if digest == "" {
			digest = childDigest
		}
	}
	if doc.Config.Digest == "" {
		return registryManifest{}, errors.New("manifest has no config digest")
	}
	blobReq, err := http.NewRequestWithContext(ctx, http.MethodHead, registryURL+"/v2/"+repo+"/blobs/"+doc.Config.Digest, nil)
	if err != nil {
		return registryManifest{}, err
	}
	if token != "" {
		blobReq.Header.Set("Authorization", "Bearer "+token)
	}
	blobResp, err := client.Do(blobReq)
	if err != nil {
		return registryManifest{}, err
	}
	blobResp.Body.Close()
	if blobResp.StatusCode != http.StatusOK {
		return registryManifest{}, fmt.Errorf("config blob HTTP %d", blobResp.StatusCode)
	}
	if len(digest) > 19 {
		digest = digest[:19]
	}
	res := registryManifest{
		Digest:       digest,
		ConfigDigest: doc.Config.Digest,
		Layers:       make([]registryLayer, 0, len(doc.Layers)),
	}
	for _, l := range doc.Layers {
		id := strings.TrimPrefix(l.Digest, "sha256:")
		if len(id) > 12 {
			id = id[:12]
		}
		if id != "" {
			res.Layers = append(res.Layers, registryLayer{ID: id, Size: max(0, l.Size)})
			res.TotalBytes += max(0, l.Size)
		}
	}
	return res, nil
}

func checkZCodeProvider(cloud Cloud, port int) (string, bool, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false, false
	}
	path := filepath.Join(home, ".zcode", "v2", "provider_config.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", false, false
	}
	wantURL := fmt.Sprintf("http://127.0.0.1:%d/v1", port)
	var settings struct {
		Config struct {
			ProviderConfigRules struct {
				ProviderRules []struct {
					ProviderID string
					Config     struct {
						API              struct{ BaseURL string }
						PersonalModelIDs []string
					}
				}
			}
		}
	}
	if err := json.Unmarshal(raw, &settings); err != nil {
		return "ошибка чтения настроек ZCode: " + err.Error(), false, true
	}
	for _, p := range settings.Config.ProviderConfigRules.ProviderRules {
		if p.ProviderID != "llms-"+string(cloud) || strings.TrimRight(p.Config.API.BaseURL, "/") != wantURL {
			continue
		}
		for _, id := range profiles.IDs() {
			if !slices.Contains(p.Config.PersonalModelIDs, id) {
				return fmt.Sprintf("ZCode: добавьте модель %s для %s", id, wantURL), false, true
			}
		}
		return fmt.Sprintf("ZCode настроен (%s, все модели)", wantURL), true, true
	}
	return fmt.Sprintf("проверьте URL %s и список моделей провайдера llms-%s", wantURL, cloud), false, true
}

// controlInfo is written to <cloud>.control.json while the GUI or daemon process is running.
type controlInfo struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
	PID   int    `json:"pid"`
	Cloud string `json:"cloud"`
}

// StartControl starts the loopback HTTP control server so <cloud>-cli.exe can coordinate with the live GUI process.
func (c *Core) StartControl() (stop func(), startErr error) {
	release := func() {}
	if c.fleet != nil {
		var err error
		release, err = c.fleet.lease()
		if err != nil {
			return nil, err
		}
		defer func() {
			if startErr != nil {
				release()
			}
		}()
	}
	var rawToken [24]byte
	if _, err := rand.Read(rawToken[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(rawToken[:])
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	pid := os.Getpid()
	info := controlInfo{
		Addr:  l.Addr().String(),
		Token: token,
		PID:   pid,
		Cloud: string(c.cloud),
	}
	controlPath := c.path("control.json")
	if err := writeJSON(controlPath, info); err != nil {
		l.Close()
		return nil, err
	}

	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+token {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			next(w, r)
		}
	}

	mux.HandleFunc("/ping", auth(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": pid, "cloud": string(c.cloud)})
	}))

	mux.HandleFunc("/show", auth(func(w http.ResponseWriter, r *http.Request) {
		if c.OnShow != nil {
			c.OnShow()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	}))

	mux.HandleFunc("/hide", auth(func(w http.ResponseWriter, r *http.Request) {
		err := c.HideWindow()
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": err == nil, "error": errStr})
	}))

	mux.HandleFunc("/close", auth(func(w http.ResponseWriter, r *http.Request) {
		if c.OnClose == nil {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "окно GUI не запущено"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		go func() {
			time.Sleep(40 * time.Millisecond)
			c.OnClose()
		}()
	}))

	mux.HandleFunc("/commands", auth(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(c.Commands(true))
	}))

	mux.HandleFunc("/exec", auth(func(w http.ResponseWriter, r *http.Request) {
		var call CommandCall
		_ = json.NewDecoder(r.Body).Decode(&call)
		if call.Command == "window.close" {
			if c.OnClose == nil {
				_ = json.NewEncoder(w).Encode(CommandResult{Command: call.Command, OK: false, Error: "окно GUI не запущено"})
				return
			}
			_ = json.NewEncoder(w).Encode(CommandResult{Command: call.Command, OK: true, Result: map[string]any{"closing": true, "pid": pid}})
			go func() {
				time.Sleep(40 * time.Millisecond)
				c.OnClose()
			}()
			return
		}
		res, err := c.ExecuteCommand(r.Context(), true, pid, call.Command, call.Params)
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		_ = json.NewEncoder(w).Encode(CommandResult{
			Command: call.Command,
			OK:      err == nil,
			Result:  res,
			Error:   errStr,
		})
	}))

	mux.HandleFunc("/status", auth(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(c.StatusReport(r.Context(), true, pid))
	}))

	mux.HandleFunc("/up", auth(func(w http.ResponseWriter, r *http.Request) {
		var opts UpOptions
		_ = json.NewDecoder(r.Body).Decode(&opts)
		if opts.Wait {
			err := c.UpWith(r.Context(), opts)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": c.StatusReport(r.Context(), true, pid),
				"error":  errStr,
			})
			return
		}
		started := make(chan error, 1)
		c.Go("CLI Up", func() {
			err := c.UpWith(context.Background(), opts)
			select {
			case started <- err:
			default:
			}
		})
		select {
		case err := <-started:
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": c.StatusReport(r.Context(), true, pid),
				"error":  errStr,
			})
		case <-time.After(350 * time.Millisecond):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": c.StatusReport(r.Context(), true, pid),
				"error":  "",
			})
		}
	}))

	mux.HandleFunc("/down", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Reason string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reason := cmp.Or(strings.TrimSpace(req.Reason), "CLI")
		if c.fleet != nil {
			if err := c.fleet.down(r.Context(), "", false, reason); err != nil {
				http.Error(w, err.Error(), http.StatusConflict)
				return
			}
		} else {
			c.Down(reason)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": c.StatusReport(r.Context(), true, pid),
		})
	}))

	mux.HandleFunc("/ssh", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Command string `json:"command"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		out, err := c.ExecSSH(r.Context(), req.Command)
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"output": out,
			"error":  errStr,
		})
	}))

	mux.HandleFunc("/config", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			var req struct {
				Key   string `json:"key"`
				Value string `json:"value"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			rep, err := c.SetConfigField(req.Key, req.Value)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"config": rep,
				"error":  errStr,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"config": c.ConfigReport(),
		})
	}))

	srv := &http.Server{Handler: mux}
	go func() {
		_ = srv.Serve(l)
	}()

	return func() {
		defer release()
		_ = srv.Close()
		_ = l.Close()
		var disk controlInfo
		if raw, err := os.ReadFile(controlPath); err == nil && json.Unmarshal(raw, &disk) == nil && disk.Addr == info.Addr {
			_ = os.Remove(controlPath)
		}
	}, nil
}

// ControlClient talks to a running GUI or daemon instance over its loopback control server.
type ControlClient struct {
	info   controlInfo
	client *http.Client
}

// ProbeControl returns a connected ControlClient if a live instance is listening, or nil otherwise.
func ProbeControl(dir string, cloud Cloud) *ControlClient {
	path := filepath.Join(dir, string(cloud)+".control.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var info controlInfo
	if err := json.Unmarshal(raw, &info); err != nil || info.Addr == "" || info.Token == "" {
		return nil
	}
	cc := &ControlClient{
		info:   info,
		client: &http.Client{Timeout: 10 * time.Minute},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	var ping struct {
		OK bool `json:"ok"`
	}
	if err := cc.call(ctx, http.MethodGet, "/ping", nil, &ping); err != nil || !ping.OK {
		return nil
	}
	return cc
}

func (cc *ControlClient) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+cc.info.Addr+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cc.info.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := cc.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("control HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (cc *ControlClient) PID() int {
	return cc.info.PID
}

func (cc *ControlClient) Status(ctx context.Context) (StatusReport, error) {
	var rep StatusReport
	err := cc.call(ctx, http.MethodGet, "/status", nil, &rep)
	return rep, err
}

func (cc *ControlClient) Show(ctx context.Context) error {
	var res struct {
		OK bool `json:"ok"`
	}
	return cc.call(ctx, http.MethodPost, "/show", nil, &res)
}

func (cc *ControlClient) Hide(ctx context.Context) error {
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := cc.call(ctx, http.MethodPost, "/hide", nil, &res); err != nil {
		return err
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

func (cc *ControlClient) Close(ctx context.Context) error {
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := cc.call(ctx, http.MethodPost, "/close", nil, &res); err != nil {
		return err
	}
	if res.Error != "" {
		return errors.New(res.Error)
	}
	return nil
}

func (cc *ControlClient) Commands(ctx context.Context) ([]CommandInfo, error) {
	var cmds []CommandInfo
	err := cc.call(ctx, http.MethodGet, "/commands", nil, &cmds)
	return cmds, err
}

func (cc *ControlClient) Exec(ctx context.Context, command string, params map[string]any) (CommandResult, error) {
	var res CommandResult
	if err := cc.call(ctx, http.MethodPost, "/exec", CommandCall{Command: command, Params: params}, &res); err != nil {
		return CommandResult{Command: command, OK: false, Error: err.Error()}, err
	}
	if !res.OK && res.Error != "" {
		return res, errors.New(res.Error)
	}
	return res, nil
}

func (cc *ControlClient) Up(ctx context.Context, opts UpOptions) (StatusReport, error) {
	var res struct {
		Status StatusReport `json:"status"`
		Error  string       `json:"error"`
	}
	client := cc
	if opts.Wait {
		local := *cc
		hc := *cc.client
		hc.Timeout = 0
		local.client = &hc
		client = &local
	}
	if err := client.call(ctx, http.MethodPost, "/up", opts, &res); err != nil {
		return StatusReport{}, err
	}
	if res.Error != "" {
		return res.Status, errors.New(res.Error)
	}
	return res.Status, nil
}

func (cc *ControlClient) Down(ctx context.Context, reason string) (StatusReport, error) {
	var res struct {
		Status StatusReport `json:"status"`
	}
	err := cc.call(ctx, http.MethodPost, "/down", map[string]string{"reason": reason}, &res)
	return res.Status, err
}

func (cc *ControlClient) ExecSSH(ctx context.Context, command string) (string, error) {
	var res struct {
		Output string `json:"output"`
		Error  string `json:"error"`
	}
	if err := cc.call(ctx, http.MethodPost, "/ssh", map[string]string{"command": command}, &res); err != nil {
		return "", err
	}
	if res.Error != "" {
		return res.Output, errors.New(res.Error)
	}
	return res.Output, nil
}

func (cc *ControlClient) GetConfig(ctx context.Context) (ConfigReport, error) {
	var res struct {
		Config ConfigReport `json:"config"`
	}
	err := cc.call(ctx, http.MethodGet, "/config", nil, &res)
	return res.Config, err
}

func (cc *ControlClient) SetConfig(ctx context.Context, key, val string) (ConfigReport, error) {
	var res struct {
		Config ConfigReport `json:"config"`
		Error  string       `json:"error"`
	}
	if err := cc.call(ctx, http.MethodPost, "/config", map[string]string{"key": key, "value": val}, &res); err != nil {
		return ConfigReport{}, err
	}
	if res.Error != "" {
		return res.Config, errors.New(res.Error)
	}
	return res.Config, nil
}
