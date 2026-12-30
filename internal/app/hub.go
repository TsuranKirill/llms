package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
	"github.com/TsuranKirill/llms/internal/router"
)

// DefaultWebAddr is the dedicated loopback address for llmsd's web UI and API (project block 18010-18019).
const DefaultWebAddr = "127.0.0.1:18010"

const maxHubLogLines = 600

// DaemonControlInfo is written to llms.control.json (0600) while llmsd is running so llms-cli can talk to it.
type DaemonControlInfo struct {
	Addr       string `json:"addr"`
	RouterAddr string `json:"router_addr,omitempty"`
	Token      string `json:"token"`
	PID        int    `json:"pid"`
	Version    string `json:"version"`
}

func DaemonControlPath(rootDir string) string {
	return filepath.Join(rootDir, "llms.control.json")
}

func WriteDaemonControl(rootDir string, info DaemonControlInfo) error {
	return writeJSON(DaemonControlPath(rootDir), info)
}

func ReadDaemonControl(rootDir string) (*DaemonControlInfo, error) {
	raw, err := os.ReadFile(DaemonControlPath(rootDir))
	if err != nil {
		return nil, err
	}
	var info DaemonControlInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	if info.Addr == "" || info.Token == "" {
		return nil, errors.New("incomplete llms.control.json")
	}
	return &info, nil
}

func RemoveDaemonControl(rootDir string) {
	_ = os.Remove(DaemonControlPath(rootDir))
}

// ProbeDaemon checks whether a live llmsd daemon answers on llms.control.json.
func ProbeDaemon(rootDir string) *DaemonControlInfo {
	info, err := ReadDaemonControl(rootDir)
	if err != nil {
		return nil
	}
	client := &http.Client{Timeout: 800 * time.Millisecond}
	req, err := http.NewRequest(http.MethodGet, "http://"+info.Addr+"/api/v1/health", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+info.Token)
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	return info
}

// LogEntry is one line in a cloud's live log stream.
type LogEntry struct {
	Time  string `json:"time"`
	Cloud string `json:"cloud"`
	Line  string `json:"line"`
}

// HubEvent is pushed to connected SSE clients on status or log changes.
type HubEvent struct {
	Type  string    `json:"type"` // "status" | "log"
	Cloud string    `json:"cloud,omitempty"`
	Log   *LogEntry `json:"log,omitempty"`
}

// ModelInfo describes a model profile for the web UI and CLI.
type ModelInfo struct {
	ID           string   `json:"id"`
	Label        string   `json:"label"`
	Context      int      `json:"context"`
	DownloadGB   float64  `json:"download_gb"`
	MinRAMGB     float64  `json:"min_ram_gb"`
	DiskGB       int      `json:"disk_gb"`
	MinInetMbps  float64  `json:"min_inet_mbps"`
	MinDiskBWMBs float64  `json:"min_disk_bw_mbs,omitempty"`
	Vision       bool     `json:"vision"`
	Reasoning    []string `json:"reasoning"`
	Description  string   `json:"description"`
}

// HubStatus aggregates live status across all clouds.
type HubStatus struct {
	Version        string                  `json:"version"`
	PID            int                     `json:"pid"`
	Addr           string                  `json:"addr,omitempty"`
	RouterAddr     string                  `json:"router_addr,omitempty"`
	Router         *router.Snapshot        `json:"router,omitempty"`
	ZCodePending   bool                    `json:"zcode_pending,omitempty"`
	ZCodeError     string                  `json:"zcode_error,omitempty"`
	StartedAt      time.Time               `json:"started_at"`
	UptimeSec      int64                   `json:"uptime_sec"`
	Rate           float64                 `json:"usd_rub"`
	RateDate       string                  `json:"usd_rub_date,omitempty"`
	RateError      string                  `json:"rate_error,omitempty"`
	TotalCreditRUB float64                 `json:"total_credit_rub"`
	ActiveMachines int                     `json:"active_machines"`
	Models         []ModelInfo             `json:"models"`
	Clouds         map[string]StatusReport `json:"clouds"`
	CloudOrder     []string                `json:"cloud_order"`
}

// CloudOfferItem enriches an OfferItem with cloud metadata for unified cross-cloud sorting.
type CloudOfferItem struct {
	OfferItem
	Cloud        string   `json:"cloud"`
	CloudName    string   `json:"cloud_name"`
	RAMUnit      string   `json:"ram_unit"`
	DownloadNote string   `json:"download_note,omitempty"`
	HoursLeft    *float64 `json:"hours_left,omitempty"`
}

// HubOffers aggregates offers across one or all clouds.
type HubOffers struct {
	Model         string                  `json:"model"`
	Rate          float64                 `json:"usd_rub"`
	RateDate      string                  `json:"usd_rub_date,omitempty"`
	Offers        []CloudOfferItem        `json:"offers"`
	Clouds        map[string]OffersReport `json:"clouds"`
	Errors        map[string]string       `json:"errors,omitempty"`
	TotalRaw      int                     `json:"total_raw"`
	AcceptedCount int                     `json:"accepted_count"`
	RejectedCount int                     `json:"rejected_count"`
}

// HubDoctor aggregates doctor reports across one or all clouds plus global router/ZCode checks.
type HubDoctor struct {
	OK     bool                    `json:"ok"`
	Global []DoctorCheck           `json:"global,omitempty"`
	Clouds map[string]DoctorReport `json:"clouds"`
}

// Hub owns all configured cloud panels (Vast + QuickPod) inside one daemon process.
type Hub struct {
	RootDir   string
	Version   string
	StartedAt time.Time

	panels map[Cloud]*Core

	mu           sync.Mutex
	addr         string
	router       *router.Router
	routerAddr   string
	routerKey    string
	zcodePending bool
	zcodeErr     string
	releases     []func()
	cancel       context.CancelFunc
	logs         map[Cloud][]LogEntry
	subs         map[chan HubEvent]struct{}
	wg           sync.WaitGroup
	started      bool
	onCloseFn    func()
}

// ParseCloud parses "vast" or "quickpod" case-insensitively.
func ParseCloud(s string) (Cloud, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(CloudVast):
		return CloudVast, nil
	case string(CloudQuickPod):
		return CloudQuickPod, nil
	default:
		return "", fmt.Errorf("неизвестное облако %q (ожидается vast или quickpod)", s)
	}
}

// NewHub initializes panels for every registered cloud under rootDir/<cloud>.
func NewHub(rootDir, version string) *Hub {
	h := &Hub{
		RootDir:   rootDir,
		Version:   version,
		StartedAt: time.Now(),
		panels:    make(map[Cloud]*Core, len(AllClouds())),
		logs:      make(map[Cloud][]LogEntry, len(AllClouds())),
		subs:      make(map[chan HubEvent]struct{}),
	}
	for _, cloud := range AllClouds() {
		dir := filepath.Join(rootDir, string(cloud))
		_ = os.MkdirAll(dir, 0o755)
		c := NewPanel(dir, cloud)
		cl := cloud
		c.OnChange = func() {
			h.broadcast(HubEvent{Type: "status", Cloud: string(cl)})
		}
		c.OnLog = func(line string) {
			h.appendLog(cl, line)
		}
		c.OnCopy = setSystemClipboard
		c.OnOpen = openSystemTarget
		h.panels[cloud] = c
	}
	return h
}

func (h *Hub) SetAddr(addr string) {
	h.mu.Lock()
	h.addr = addr
	h.mu.Unlock()
}

func (h *Hub) Addr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.addr
}

// AttachRouter binds the live local OpenAI router and its API key to the hub.
func (h *Hub) AttachRouter(rt *router.Router, apiKey string) {
	h.mu.Lock()
	h.router = rt
	h.routerKey = apiKey
	if rt != nil {
		h.routerAddr = rt.Addr()
	}
	h.mu.Unlock()
}

func (h *Hub) RouterAddr() string {
	h.mu.Lock()
	rt := h.router
	addr := h.routerAddr
	h.mu.Unlock()
	if rt != nil {
		return rt.Addr()
	}
	if addr != "" {
		return addr
	}
	return DefaultRouterAddr
}

func (h *Hub) RouterBaseURL() string {
	return "http://" + h.RouterAddr() + "/v1"
}

func (h *Hub) RouterSnapshot() router.Snapshot {
	h.mu.Lock()
	rt := h.router
	addr := h.routerAddr
	h.mu.Unlock()
	if rt != nil {
		return rt.Snapshot()
	}
	if addr == "" {
		addr = DefaultRouterAddr
	}
	return router.Snapshot{
		Addr:         addr,
		BaseURL:      "http://" + addr + "/v1",
		Running:      false,
		ActiveModels: []router.ModelSummary{},
		Upstreams:    []router.UpstreamStatus{},
	}
}

// Upstreams implements router.Source by collecting every configured server slot across all clouds.
func (h *Hub) Upstreams() []router.Upstream {
	var rate float64
	for _, cloud := range AllClouds() {
		if c, ok := h.panels[cloud]; ok {
			if cfg := c.Config(); cfg.UsdRub > 0 {
				rate = cfg.UsdRub
				break
			}
		}
	}
	var out []router.Upstream
	for _, cloud := range AllClouds() {
		c, ok := h.panels[cloud]
		if !ok || c.fleet == nil {
			continue
		}
		for _, w := range c.fleet.snapshot() {
			info := w.serverInfo()
			if info.ID == "" && (info.Phase == "off" || info.Phase == "error") {
				continue
			}
			ready := info.Phase == "ready" && w.tunnel().alive() && info.API > 0 && info.Model != ""
			out = append(out, router.Upstream{
				Key:    fmt.Sprintf("%s/%d", cloud, info.Number),
				Cloud:  string(cloud),
				Slot:   info.Number,
				ID:     info.ID,
				GPU:    info.GPU,
				Model:  info.Model,
				Port:   info.API,
				Ready:  ready,
				DphRUB: info.Dph * rate,
			})
		}
	}
	return out
}

// NotifyStatusChanged broadcasts a lightweight status refresh to connected SSE clients.
func (h *Hub) NotifyStatusChanged() {
	h.broadcast(HubEvent{Type: "status"})
}

// SyncZCode ensures ZCode's provider_config.json points to the single local LLMS router.
func (h *Hub) SyncZCode() (pending bool, changed bool, err error) {
	h.mu.Lock()
	key := h.routerKey
	h.mu.Unlock()
	if key == "" {
		if k, e := EnsureRouterKey(h.RootDir); e == nil {
			key = k
			h.mu.Lock()
			h.routerKey = k
			h.mu.Unlock()
		} else {
			return false, false, e
		}
	}
	baseURL := h.RouterBaseURL()
	pending, changed, err = SyncZCodeRouter(baseURL, key)

	h.mu.Lock()
	prevPending := h.zcodePending
	h.zcodePending = pending
	if err != nil {
		h.zcodeErr = err.Error()
	} else {
		h.zcodeErr = ""
	}
	h.mu.Unlock()

	if changed {
		h.appendLog(CloudVast, fmt.Sprintf("ZCode синхронизирован на единый роутер %s", baseURL))
		h.broadcast(HubEvent{Type: "status"})
	} else if pending && !prevPending {
		h.appendLog(CloudVast, "ZCode открыт - подключение переключится на единый роутер автоматически после его закрытия")
		h.broadcast(HubEvent{Type: "status"})
	}
	return pending, changed, err
}

func (h *Hub) SetOnClose(fn func()) {
	h.mu.Lock()
	h.onCloseFn = fn
	h.mu.Unlock()
}

func (h *Hub) Panel(cloud Cloud) (*Core, error) {
	c, ok := h.panels[cloud]
	if !ok {
		return nil, fmt.Errorf("облако %q не зарегистрировано", cloud)
	}
	return c, nil
}

// Start loads cloud configs, preloads recent log lines, launches startup reconciliation and the 30s upkeep ticker.
func (h *Hub) Start(ctx context.Context) error {
	h.mu.Lock()
	if h.started {
		h.mu.Unlock()
		return nil
	}
	runCtx, cancel := context.WithCancel(ctx)
	h.cancel = cancel
	h.started = true
	h.mu.Unlock()

	for _, cloud := range AllClouds() {
		c := h.panels[cloud]
		if c.fleet != nil {
			if rel, err := c.fleet.lease(); err == nil {
				h.mu.Lock()
				h.releases = append(h.releases, rel)
				h.mu.Unlock()
			} else {
				h.appendLog(cloud, "предупреждение: "+err.Error())
			}
		}
		if _, lines, err := c.ReadLogs(120); err == nil && len(lines) > 0 {
			h.mu.Lock()
			for _, line := range lines {
				h.logs[cloud] = append(h.logs[cloud], LogEntry{Cloud: string(cloud), Line: line})
			}
			if len(h.logs[cloud]) > maxHubLogLines {
				h.logs[cloud] = h.logs[cloud][len(h.logs[cloud])-maxHubLogLines:]
			}
			h.mu.Unlock()
		}
		_, _ = c.EnsureLoaded()
		cl := cloud
		h.wg.Add(1)
		go func() {
			defer h.wg.Done()
			h.panels[cl].Startup()
			h.broadcast(HubEvent{Type: "status", Cloud: string(cl)})
		}()
	}

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		_, _, _ = h.SyncZCode()
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				for _, cloud := range AllClouds() {
					c := h.panels[cloud]
					c.Tick()
				}
				h.mu.Lock()
				needSync := h.zcodePending
				h.mu.Unlock()
				if needSync {
					_, _, _ = h.SyncZCode()
				}
				h.broadcast(HubEvent{Type: "status"})
			}
		}
	}()
	return nil
}

// Stop shuts down background tickers, closes local SSH tunnels cleanly (without destroying rented GPUs), and releases leases.
func (h *Hub) Stop() {
	h.mu.Lock()
	if h.cancel != nil {
		h.cancel()
		h.cancel = nil
	}
	h.started = false
	releases := h.releases
	h.releases = nil
	h.mu.Unlock()

	for _, cloud := range AllClouds() {
		c := h.panels[cloud]
		c.closeTunnel()
		if c.fleet != nil {
			for _, w := range c.fleet.snapshot() {
				w.closeTunnel()
			}
		}
	}
	for _, rel := range releases {
		if rel != nil {
			rel()
		}
	}
	h.wg.Wait()
}

func (h *Hub) appendLog(cloud Cloud, line string) {
	entry := LogEntry{
		Time:  time.Now().Format("15:04:05"),
		Cloud: string(cloud),
		Line:  line,
	}
	h.mu.Lock()
	buf := append(h.logs[cloud], entry)
	if len(buf) > maxHubLogLines {
		buf = buf[len(buf)-maxHubLogLines:]
	}
	h.logs[cloud] = buf
	h.mu.Unlock()
	h.broadcast(HubEvent{Type: "log", Cloud: string(cloud), Log: &entry})
}

func (h *Hub) Subscribe() (<-chan HubEvent, func()) {
	ch := make(chan HubEvent, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *Hub) broadcast(ev HubEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (h *Hub) Logs(cloudFilter string, tail int) []LogEntry {
	if tail <= 0 {
		tail = 150
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []LogEntry
	if cloudFilter == "" || cloudFilter == "all" {
		for _, cl := range AllClouds() {
			out = append(out, h.logs[cl]...)
		}
	} else if cl, err := ParseCloud(cloudFilter); err == nil {
		out = append(out, h.logs[cl]...)
	}
	if len(out) > tail {
		out = out[len(out)-tail:]
	}
	if out == nil {
		out = []LogEntry{}
	}
	return out
}

func modelCatalog() []ModelInfo {
	ids := profiles.IDs()
	out := make([]ModelInfo, 0, len(ids))
	for _, id := range ids {
		p, ok := profiles.Lookup(id)
		if !ok {
			continue
		}
		out = append(out, ModelInfo{
			ID:           p.ID,
			Label:        p.Title,
			Context:      262144,
			DownloadGB:   p.DownloadGB,
			MinRAMGB:     p.MinRAMGB,
			DiskGB:       p.DiskGB,
			MinInetMbps:  p.MinInetMbps,
			MinDiskBWMBs: p.MinDiskBWMBs,
			Vision:       p.Images,
			Reasoning:    p.Reasoning,
			Description:  p.Description,
		})
	}
	return out
}

func (h *Hub) Status(ctx context.Context) HubStatus {
	rs := h.RouterSnapshot()
	h.mu.Lock()
	zPending := h.zcodePending
	zErr := h.zcodeErr
	h.mu.Unlock()

	st := HubStatus{
		Version:      h.Version,
		PID:          os.Getpid(),
		Addr:         h.Addr(),
		RouterAddr:   rs.Addr,
		Router:       &rs,
		ZCodePending: zPending,
		ZCodeError:   zErr,
		StartedAt:    h.StartedAt,
		UptimeSec:    int64(time.Since(h.StartedAt).Seconds()),
		Models:       modelCatalog(),
		Clouds:       make(map[string]StatusReport, len(AllClouds())),
		CloudOrder:   make([]string, 0, len(AllClouds())),
	}
	pid := os.Getpid()
	for _, cloud := range AllClouds() {
		st.CloudOrder = append(st.CloudOrder, string(cloud))
		c := h.panels[cloud]
		rep := c.StatusReport(ctx, true, pid)
		st.Clouds[string(cloud)] = rep
		if st.Rate == 0 && rep.Rate > 0 {
			st.Rate = rep.Rate
			st.RateDate = rep.RateDate
		}
		if st.RateError == "" && rep.RateError != "" {
			st.RateError = rep.RateError
		}
		if rep.CreditRUB != nil {
			st.TotalCreditRUB += *rep.CreditRUB
		}
		st.ActiveMachines += len(rep.Machines)
	}
	return st
}

func (h *Hub) ActiveMachineCount() int {
	total := 0
	for _, cloud := range AllClouds() {
		c := h.panels[cloud]
		if c.fleet != nil {
			for _, w := range c.fleet.snapshot() {
				total += len(w.View().Machines)
			}
		} else {
			total += len(c.View().Machines)
		}
	}
	return total
}

func (h *Hub) Offers(ctx context.Context, cloudFilter, gpuFilter, model string, limit int, includeRejected bool) HubOffers {
	if model == "" {
		model = profiles.GSQDFlash2
	}
	var targets []Cloud
	if cloudFilter == "" || cloudFilter == "all" {
		targets = AllClouds()
	} else if cl, err := ParseCloud(cloudFilter); err == nil {
		targets = []Cloud{cl}
	}
	res := HubOffers{
		Model:  model,
		Offers: []CloudOfferItem{},
		Clouds: make(map[string]OffersReport, len(targets)),
		Errors: map[string]string{},
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, cloud := range targets {
		cl := cloud
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := h.panels[cl]
			rep, err := c.OffersReport(ctx, gpuFilter, model, limit, includeRejected)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				res.Errors[string(cl)] = err.Error()
				return
			}
			res.Clouds[string(cl)] = rep
			if res.Rate == 0 && rep.Rate > 0 {
				res.Rate = rep.Rate
				res.RateDate = rep.RateDate
			}
			res.TotalRaw += rep.TotalRaw
			res.AcceptedCount += rep.AcceptedCount
			res.RejectedCount += rep.RejectedCount
			spec := cl.Spec()
			for _, item := range rep.Offers {
				var hoursLeft *float64
				if rep.CreditRUB != nil && item.DphRUB > 0 {
					rem := (*rep.CreditRUB - item.DownloadRUB) / item.DphRUB
					if rem < 0 {
						rem = 0
					}
					hoursLeft = &rem
				}
				res.Offers = append(res.Offers, CloudOfferItem{
					OfferItem:    item,
					Cloud:        string(cl),
					CloudName:    spec.DisplayName,
					RAMUnit:      spec.RAMUnit,
					DownloadNote: spec.DownloadNote,
					HoursLeft:    hoursLeft,
				})
			}
		}()
	}
	wg.Wait()
	sort.Slice(res.Offers, func(i, j int) bool {
		a, b := res.Offers[i], res.Offers[j]
		if a.DphRUB != b.DphRUB {
			return a.DphRUB < b.DphRUB
		}
		if a.MemoryBW != b.MemoryBW {
			return a.MemoryBW > b.MemoryBW
		}
		return a.ID < b.ID
	})
	if len(res.Errors) == 0 {
		res.Errors = nil
	}
	return res
}

func (h *Hub) Doctor(ctx context.Context, cloudFilter string) HubDoctor {
	var targets []Cloud
	if cloudFilter == "" || cloudFilter == "all" {
		targets = AllClouds()
	} else if cl, err := ParseCloud(cloudFilter); err == nil {
		targets = []Cloud{cl}
	}
	out := HubDoctor{OK: true, Clouds: make(map[string]DoctorReport, len(targets))}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, cloud := range targets {
		cl := cloud
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep := h.panels[cl].Doctor(ctx)
			mu.Lock()
			out.Clouds[string(cl)] = rep
			if !rep.OK {
				out.OK = false
			}
			mu.Unlock()
		}()
	}
	wg.Wait()

	// Global checks: unified local router and ZCode single-provider sync.
	routerAddr := h.RouterAddr()
	routerKey, _ := ReadRouterKey(h.RootDir)
	if routerKey == "" {
		h.mu.Lock()
		routerKey = h.routerKey
		h.mu.Unlock()
	}
	addGlobal := func(name string, ok bool, detail string) {
		out.Global = append(out.Global, DoctorCheck{Name: name, OK: ok, Detail: detail})
		if !ok {
			out.OK = false
		}
	}
	if routerKey == "" {
		addGlobal("router", false, fmt.Sprintf("ключ %s ещё не создан (запустите llmsd)", filepath.Base(RouterKeyPath(h.RootDir))))
	} else if models, err := ProbeRouter(ctx, routerAddr, routerKey); err != nil {
		addGlobal("router", false, fmt.Sprintf("роутер http://%s/v1 не отвечает: %v", routerAddr, err))
	} else if len(models) == 0 {
		addGlobal("router", true, fmt.Sprintf("роутер http://%s/v1 работает (активных моделей: 0)", routerAddr))
	} else {
		addGlobal("router", true, fmt.Sprintf("роутер http://%s/v1 работает (активны: %s)", routerAddr, strings.Join(models, ", ")))
	}
	zOK, zMsg := CheckZCodeRouter("http://"+routerAddr+"/v1", routerKey)
	addGlobal("zcode", zOK, zMsg)

	return out
}

func (h *Hub) resolveWorker(cloud Cloud, instance string) (*Core, error) {
	c, err := h.Panel(cloud)
	if err != nil {
		return nil, err
	}
	if c.fleet == nil {
		return c, nil
	}
	w, err := c.fleet.target(instance)
	if err != nil {
		return nil, err
	}
	return w, nil
}

func (h *Hub) ExecSSHOn(ctx context.Context, cloud Cloud, instance, command string) (string, error) {
	w, err := h.resolveWorker(cloud, instance)
	if err != nil {
		return "", err
	}
	return w.ExecSSH(ctx, command)
}

func (h *Hub) RemoteLogsOn(ctx context.Context, cloud Cloud, instance string, tailLines int) (string, error) {
	w, err := h.resolveWorker(cloud, instance)
	if err != nil {
		return "", err
	}
	return w.RemoteLogs(ctx, tailLines)
}

func (h *Hub) Blocked(cloud Cloud) []Block {
	c, err := h.Panel(cloud)
	if err != nil {
		return nil
	}
	nowT := now()
	seen := map[int64]bool{}
	var active []Block
	collect := func(core *Core) {
		core.mu.Lock()
		defer core.mu.Unlock()
		for _, b := range core.st.Blocked {
			if (b.Until.IsZero() || b.Until.After(nowT)) && !seen[b.Machine] {
				seen[b.Machine] = true
				active = append(active, b)
			}
		}
	}
	collect(c)
	if c.fleet != nil {
		for _, w := range c.fleet.snapshot() {
			if w != c {
				collect(w)
			}
		}
	}
	if active == nil {
		active = []Block{}
	}
	return slices.Clone(active)
}

// ClearBlocks removes temporary and permanent host blocks across the cloud panel and all Fleet workers.
func (h *Hub) ClearBlocks(cloud Cloud, machineID int64) (int, error) {
	c, err := h.Panel(cloud)
	if err != nil {
		return 0, err
	}
	removed := c.ClearBlocks(machineID)
	if c.fleet != nil {
		for _, w := range c.fleet.snapshot() {
			if w != c {
				removed += w.ClearBlocks(machineID)
			}
		}
	}
	h.broadcast(HubEvent{Type: "status", Cloud: string(cloud)})
	return removed, nil
}

// OpenTarget opens a URL or directory in the OS default handler.
func OpenTarget(target string) error {
	return openSystemTarget(target)
}
