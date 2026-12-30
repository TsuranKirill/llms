package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TsuranKirill/llms/internal/profiles"
)

// Fleet owns the per-cloud inventory; a worker owns exactly one rental and SSH tunnel.
type Fleet struct {
	leaseMu        sync.Mutex
	leaseFile      *os.File
	leaseCount     int
	inventoryError string
	owner          *Core
	mu             sync.Mutex
	refreshMu      sync.Mutex
	addMu          sync.Mutex
	slots          []*Core
	loaded         bool
	selected       int
}

type serverSlot struct {
	owner                *Core
	number, api, grafana int
}
type ServerInfo struct {
	Number      int             `json:"number"`
	ID          string          `json:"id,omitempty"`
	Model       string          `json:"model"`
	ModelLabel  string          `json:"model_label,omitempty"`
	ModelVision bool            `json:"model_vision,omitempty"`
	GPU         string          `json:"gpu,omitempty"`
	VRAMGiB     float64         `json:"vram_gib,omitempty"`
	RAMGB       float64         `json:"ram_gb,omitempty"`
	Geo         string          `json:"geo,omitempty"`
	Phase       string          `json:"phase"`
	Message     string          `json:"message"`
	Progress    *ServerProgress `json:"progress,omitempty"`
	API         int             `json:"api_port"`
	Grafana     int             `json:"grafana_port"`
	Dph         float64         `json:"usd_per_hour"`
	ProviderID  string          `json:"zcode_provider"`
	RouterKey   string          `json:"router_key,omitempty"`
}

func NewPanel(dir string, cloud Cloud) *Core {
	c := NewCloud(dir, cloud)
	c.fleet = &Fleet{owner: c, selected: 1}
	return c
}

func slotID(cloud Cloud, n int) string {
	id := "llms-" + string(cloud)
	if n > 1 {
		return fmt.Sprintf("%s-%d", id, n)
	}
	return id
}

type slotProvider struct {
	Provider
	worker *Core
}

func (p slotProvider) matches(pod Pod) bool {
	w := p.worker
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.st.Operation != "" {
		return p.Provider.Owns(pod) && pod.Name == w.st.Operation
	}
	return p.Provider.Owns(pod) && (pod.UUID == w.st.ID || slices.ContainsFunc(w.st.Pending, func(r Rented) bool { return r.ID == pod.UUID }))
}
func (p slotProvider) Pods(ctx context.Context) ([]Pod, error) {
	all, err := p.Provider.Pods(ctx)
	if err != nil {
		return nil, err
	}
	var out []Pod
	for _, pod := range all {
		if p.matches(pod) {
			out = append(out, pod)
		}
	}
	return out, nil
}
func (p slotProvider) Pod(ctx context.Context, id string) (*Pod, error) {
	pod, err := p.Provider.Pod(ctx, id)
	if pod != nil && !p.matches(*pod) {
		return nil, fmt.Errorf("машина %s не принадлежит этому серверу", id)
	}
	return pod, err
}

// A GUI/control server holds the lease for its lifetime. A disconnected CLI
// holds it for the complete operation so a second process cannot rent from stale state.
func (f *Fleet) lease() (func(), error) {
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	if f.leaseFile == nil {
		file, err := lockPanelFile(f.owner.path("panel.lock"))
		if err != nil {
			return nil, fmt.Errorf("панель занята другим процессом или недоступна: %w", err)
		}
		f.leaseFile = file
	}
	f.leaseCount++
	return func() {
		f.leaseMu.Lock()
		defer f.leaseMu.Unlock()
		f.leaseCount--
		if f.leaseCount == 0 {
			f.leaseFile.Close()
			f.leaseFile = nil
		}
	}, nil
}
func (f *Fleet) makeWorker(n int) *Core {
	c := f.owner
	w := newCore(c.Dir, c.cloud)
	cfg := c.Config()
	w.slot = &serverSlot{c, n, cfg.LocalPort + 2*(n-1), cfg.GrafanaPort + 2*(n-1)}
	w.cfg = cfg
	w.signer, w.pub, w.http, w.poll, w.rates = c.signer, c.pub, c.http, c.poll, c.rates
	w.p = slotProvider{c.p, w}
	w.Choose = func(ctx context.Context, load func(context.Context) (SelectionData, error)) (Offer, bool, error) {
		if c.Choose == nil {
			return Offer{}, false, errors.New("окно выбора недоступно")
		}
		return c.Choose(ctx, load)
	}
	w.OnChange = c.changed
	w.OnLog = func(line string) {
		if c.OnLog != nil {
			c.OnLog(line)
		}
	}
	w.OnCopy = func(s string) error {
		if c.OnCopy == nil {
			return errors.New("буфер недоступен")
		}
		return c.OnCopy(s)
	}
	w.OnOpen = func(s string) error {
		if c.OnOpen == nil {
			return errors.New("открытие недоступно")
		}
		return c.OnOpen(s)
	}
	w.loadState()
	if w.st.Phase == "error" {
		if w.st.ID != "" || len(w.st.Pending) > 0 || w.st.Operation != "" {
			w.phase, w.message = w.st.Phase, w.st.Message
		} else {
			w.st.Phase, w.st.Message, w.st.Model = "", "", ""
			_ = w.saveState()
		}
	}
	if w.st.APIPort != 0 {
		w.slot.api, w.slot.grafana = w.st.APIPort, w.st.GrafanaPort
	}
	return w
}
func (f *Fleet) load() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loaded {
		return nil
	}
	if hint, err := f.owner.EnsureLoaded(); err != nil {
		return err
	} else if hint != "" {
		return errors.New(hint)
	}
	files, err := filepath.Glob(f.owner.path("server-*.state.json"))
	if err != nil {
		return err
	}
	maxN := 1
	for _, path := range append(files, f.owner.path("state.json")) {
		raw, e := os.ReadFile(path)
		if os.IsNotExist(e) {
			continue
		}
		var st State
		if e == nil {
			e = json.Unmarshal(raw, &st)
		}
		if e != nil {
			return fmt.Errorf("%s: состояние аренды не прочитано: %w", filepath.Base(path), e)
		}
		var n int
		if _, err := fmt.Sscanf(filepath.Base(path), string(f.owner.cloud)+".server-%d.state.json", &n); err == nil && n > maxN {
			maxN = n
		}
	}
	for n := 1; n <= maxN; n++ {
		f.slots = append(f.slots, f.makeWorker(n))
	}
	f.loaded = true
	return nil
}
func (f *Fleet) snapshot() []*Core { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.slots) }
func (w *Core) serverInfo() ServerInfo {
	v := w.View()
	slot := w.slot
	r := ServerInfo{
		Number:     slot.number,
		API:        slot.api,
		Grafana:    slot.grafana,
		Phase:      v.Phase,
		Message:    v.Message,
		Model:      v.Model,
		ProviderID: RouterProviderID,
		RouterKey:  fmt.Sprintf("%s/%d", w.cloud, slot.number),
	}
	if p, ok := profiles.Lookup(v.Model); ok {
		r.ModelLabel = p.Title
		r.ModelVision = p.Images
	} else {
		r.ModelLabel = v.Model
	}
	if len(v.Machines) > 0 {
		m := v.Machines[0]
		r.ID, r.GPU, r.VRAMGiB, r.RAMGB, r.Geo, r.Dph = m.ID, m.GPU, m.VRAMGiB, m.RAMGB, m.Geo, m.Dph
		if r.Phase == "off" {
			r.Phase = "booting"
			r.Message = "обнаружена аренда, ожидается подключение"
		}
	}
	r.Progress = ComputeProgress(r.Phase, r.Message)
	return r
}
func (c *Core) Servers() []ServerInfo {
	if c.fleet == nil {
		return nil
	}
	c.fleet.mu.Lock()
	problem := c.fleet.inventoryError
	c.fleet.mu.Unlock()
	var result []ServerInfo
	for _, w := range c.fleet.snapshot() {
		r := w.serverInfo()
		if problem != "" && (r.ID != "" || !slotFree(w) || r.Phase != "off") {
			r.Phase = "unverified"
			r.Message = problem
		}
		result = append(result, r)
	}
	return result
}
func (c *Core) Selected() *Core {
	if c.fleet == nil {
		return c
	}
	f := c.fleet
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.selected < 1 || f.selected > len(f.slots) {
		return c
	}
	return f.slots[f.selected-1]
}
func (c *Core) SelectServer(n int) {
	if c.fleet == nil {
		return
	}
	f := c.fleet
	f.mu.Lock()
	if n > 0 && n <= len(f.slots) {
		f.selected = n
	}
	f.mu.Unlock()
}
func slotFree(w *Core) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.st.Operation == "" && w.st.ID == "" && len(w.st.Pending) == 0 && len(w.busy) == 0
}
func portsFree(a, b int) bool {
	for _, p := range []int{a, b} {
		l, e := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", p))
		if e != nil {
			return false
		}
		l.Close()
	}
	return a != b
}

func (c *Core) usedOtherCloudPorts() (map[int]bool, error) {
	other := map[int]bool{18010: true, 18011: true}
	for _, cloud := range AllClouds() {
		if cloud == c.cloud {
			continue
		}
		dir := filepath.Join(filepath.Dir(c.Dir), string(cloud))
		graf := cloud.Spec().DefaultGrafanaPort
		base := cloud.Spec().DefaultLocalPort
		var cfg struct {
			Grafana int `json:"grafana_port"`
			Port    int `json:"local_port"`
		}
		raw, err := os.ReadFile(filepath.Join(dir, string(cloud)+".config.json"))
		if err == nil {
			if err = json.Unmarshal(raw, &cfg); err != nil {
				return nil, err
			}
			if cfg.Grafana > 0 {
				graf = cfg.Grafana
			}
			if cfg.Port > 0 {
				base = cfg.Port
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		other[base], other[base+2] = true, true
		other[graf], other[graf+2] = true, true
		files, _ := filepath.Glob(filepath.Join(dir, string(cloud)+".server-*.state.json"))
		files = append(files, filepath.Join(dir, string(cloud)+".state.json"))
		for _, file := range files {
			var st State
			r, e := os.ReadFile(file)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return nil, e
			}
			if e = json.Unmarshal(r, &st); e != nil {
				return nil, e
			}
			if st.APIPort != 0 {
				other[st.APIPort] = true
			}
			if st.GrafanaPort != 0 {
				other[st.GrafanaPort] = true
			}
		}
	}
	return other, nil
}

// Called under refreshMu. Slots keep their ports across deletions and restarts.
func (f *Fleet) vacant() (*Core, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, w := range f.slots {
		if slotFree(w) {
			return w, nil
		}
	}
	w := f.makeWorker(len(f.slots) + 1)
	other, err := f.owner.usedOtherCloudPorts()
	if err != nil {
		return nil, err
	}
	for ; w.slot.api <= 65535 && w.slot.grafana <= 65535; w.slot.api, w.slot.grafana = w.slot.api+2, w.slot.grafana+2 {
		if slices.ContainsFunc(f.slots, func(s *Core) bool {
			return s.slot.api == w.slot.api || s.slot.grafana == w.slot.grafana || s.slot.api == w.slot.grafana || s.slot.grafana == w.slot.api
		}) || other[w.slot.api] || other[w.slot.grafana] || !portsFree(w.slot.api, w.slot.grafana) {
			continue
		}
		w.st.APIPort, w.st.GrafanaPort = w.slot.api, w.slot.grafana
		if err := w.saveState(); err != nil {
			return nil, err
		}
		f.slots = append(f.slots, w)
		return w, nil
	}
	return nil, errors.New("нет свободной пары локальных портов")
}

func (f *Fleet) refresh(ctx context.Context) (resultErr error) {
	defer func() {
		f.mu.Lock()
		f.inventoryError = ""
		if resultErr != nil {
			f.inventoryError = resultErr.Error()
		}
		f.mu.Unlock()
	}()
	release, leaseErr := f.lease()
	if leaseErr != nil {
		return leaseErr
	}
	defer release()
	f.refreshMu.Lock()
	defer f.refreshMu.Unlock()
	if err := f.load(); err != nil {
		return err
	}
	before := map[string]bool{}
	for _, w := range f.snapshot() {
		r := w.serverInfo()
		if r.ID != "" {
			before[r.ID] = true
		}
	}
	pods, err := f.owner.p.Pods(ctx)
	if err != nil {
		return fmt.Errorf("не удалось проверить %s: %w", f.owner.cloud.Name(), err)
	}
	live := map[string]Pod{}
	for _, p := range pods {
		if f.owner.p.Owns(p) {
			live[p.UUID] = p
		}
	}
	// Split legacy pending entries into independent slots, persisting the destination first.
	workers := f.snapshot()
	claimed := map[string]bool{}
	for _, w := range workers {
		w.mu.Lock()
		if w.st.ID != "" {
			claimed[w.st.ID] = true
		}
		if len(w.st.Pending) > 0 && w.st.ID == "" {
			claimed[w.st.Pending[0].ID] = true
		}
		w.mu.Unlock()
	}
	for _, w := range workers {
		if len(w.busy) > 0 {
			continue
		}
		w.mu.Lock()
		pending := slices.Clone(w.st.Pending)
		if w.st.ID == "" && len(pending) > 0 {
			pending = pending[1:]
		}
		w.mu.Unlock()
		for _, r := range pending {
			if _, ok := live[r.ID]; ok && !claimed[r.ID] {
				dest, err := f.vacant()
				if err != nil {
					return err
				}
				dest.mu.Lock()
				dest.st.Pending = []Rented{r}
				err = dest.saveState()
				dest.mu.Unlock()
				if err != nil {
					return err
				}
				claimed[r.ID] = true
			}
			w.mu.Lock()
			w.st.Pending = without(w.st.Pending, r.ID)
			err := w.saveState()
			w.mu.Unlock()
			if err != nil {
				return err
			}
		}
	}
	for _, p := range pods {
		if !f.owner.p.Owns(p) || p.UUID == "" || claimed[p.UUID] {
			continue
		}
		var dest *Core
		for _, w := range f.snapshot() {
			w.mu.Lock()
			match := w.st.Operation != "" && w.st.Operation == p.Name
			w.mu.Unlock()
			if match {
				dest = w
				break
			}
		}
		if dest != nil && len(dest.busy) > 0 {
			continue
		}
		if dest == nil {
			dest, err = f.vacant()
			if err != nil {
				return err
			}
		}
		dest.mu.Lock()
		if dest.st.ID == "" && len(dest.st.Pending) == 0 {
			dest.st.Pending = []Rented{{
				Model:   dest.st.Model,
				ID:      p.UUID,
				Machine: p.Machine,
				GPU:     p.GPU,
				VRAMGiB: p.VRAMGiB,
				RAMGB:   p.RAMGB,
				Geo:     p.Geo,
				Dph:     p.Dph,
				Created: now(),
			}}
			err = dest.saveState()
		}
		dest.mu.Unlock()
		if err != nil {
			return err
		}
	}
	for _, w := range f.snapshot() {
		if len(w.busy) > 0 {
			continue
		}
		w.mu.Lock()
		id := w.st.ID
		if id == "" && len(w.st.Pending) > 0 {
			id = w.st.Pending[0].ID
		}
		livePod, present := live[id]
		if present && id != "" {
			if w.st.ID == id {
				if w.st.VRAMGiB == 0 && livePod.VRAMGiB > 0 {
					w.st.VRAMGiB = livePod.VRAMGiB
				}
				if w.st.RAMGB == 0 && livePod.RAMGB > 0 {
					w.st.RAMGB = livePod.RAMGB
				}
			}
			for i := range w.st.Pending {
				if w.st.Pending[i].ID == id {
					if w.st.Pending[i].VRAMGiB == 0 && livePod.VRAMGiB > 0 {
						w.st.Pending[i].VRAMGiB = livePod.VRAMGiB
					}
					if w.st.Pending[i].RAMGB == 0 && livePod.RAMGB > 0 {
						w.st.Pending[i].RAMGB = livePod.RAMGB
					}
				}
			}
		}
		if id != "" && before[id] && !present {
			w.st.ID, w.st.HostKey, w.st.Operation = "", "", ""
			w.st.Pending = nil
			err = w.saveState()
		}
		w.mu.Unlock()
		if err != nil {
			return err
		}
		if id != "" && before[id] && !present {
			w.closeTunnel()
			w.set("off", "машина больше не числится в облаке")
		}
	}
	return nil
}
func (f *Fleet) start() {
	if err := f.refresh(context.Background()); err != nil {
		f.owner.set("error", err.Error())
		return
	}
	f.owner.Go("курс", f.owner.RefreshRate)
	f.owner.Go("баланс", f.owner.checkCredit)
	for _, w := range f.snapshot() {
		if !slotFree(w) {
			w.Go("восстановление", func() {
				if w.serverInfo().ID != "" {
					_ = w.UpWith(context.Background(), UpOptions{resumeOnly: true})
				}
			})
		}
	}
	f.owner.changed()
}
func (f *Fleet) tick() {
	if err := f.refresh(context.Background()); err != nil {
		f.owner.Log(err.Error())
		return
	}
	f.owner.mu.Lock()
	cleanDue := time.Since(f.owner.lastClean) > 24*time.Hour
	if cleanDue {
		f.owner.lastClean = time.Now()
	}
	creditAge := time.Since(f.owner.lastCredit)
	rateAge := time.Since(f.owner.lastRateAttempt)
	f.owner.mu.Unlock()
	if cleanDue {
		f.owner.cleanLogs()
	}
	if rateAge > time.Hour {
		f.owner.RefreshRate()
	}
	if creditAge > 10*time.Minute {
		f.owner.checkCredit()
	}
	for _, w := range f.snapshot() {
		if w.serverInfo().ID != "" && !w.tunnel().alive() && len(w.busy) == 0 {
			w.Go("восстановление", func() { _ = w.UpWith(context.Background(), UpOptions{resumeOnly: true}) })
		}
	}
}
func (f *Fleet) up(ctx context.Context, opt UpOptions) error {
	release, leaseErr := f.lease()
	if leaseErr != nil {
		return leaseErr
	}
	defer release()
	if !f.addMu.TryLock() {
		return errors.New("другой запуск ещё подтверждается в облаке, подождите пару секунд")
	}
	var releaseAddOnce sync.Once
	unlockAdd := func() { releaseAddOnce.Do(func() { f.addMu.Unlock() }) }
	defer unlockAdd()
	if err := f.refresh(ctx); err != nil {
		return err
	}
	for _, worker := range f.snapshot() {
		worker.mu.Lock()
		ambiguous := worker.st.Operation != "" && worker.st.ID == "" && len(worker.st.Pending) == 0
		worker.mu.Unlock()
		if ambiguous {
			return errors.New("предыдущая аренда ещё не подтверждена; обновите статусы до следующего запуска")
		}
	}
	w := f.defaultWorker()
	needNewSlot := opt.Additional || ((opt.OfferID != "" || opt.Cheapest) && !slotFree(w))
	if needNewSlot {
		f.refreshMu.Lock()
		var err error
		w, err = f.vacant()
		f.refreshMu.Unlock()
		if err != nil {
			return err
		}
	}
	f.owner.SelectServer(w.slot.number)
	if slotFree(w) && !opt.Additional && opt.OfferID == "" && !opt.Cheapest {
		return errors.New("для новой аренды выберите предложение")
	}
	if slotFree(w) && !portsFree(w.slot.api, w.slot.grafana) {
		return fmt.Errorf("локальные порты %d/%d заняты", w.slot.api, w.slot.grafana)
	}
	opt.onRented = unlockAdd
	return w.UpWith(ctx, opt)
}
func (f *Fleet) defaultWorker() *Core {
	chosen := f.owner.Selected()
	if chosen == f.owner || !slotFree(chosen) {
		return chosen
	}
	if single, err := f.target(""); err == nil {
		return single
	}
	return chosen
}
func (f *Fleet) target(id string) (*Core, error) {
	var found []*Core
	for _, w := range f.snapshot() {
		info := w.serverInfo()
		if id != "" && (info.ID == id || ("slot-"+strconv.Itoa(info.Number)) == id) {
			return w, nil
		}
		if !slotFree(w) {
			found = append(found, w)
		}
	}
	if id == "" && len(found) == 1 {
		return found[0], nil
	}
	if id == "" && len(found) == 0 {
		return nil, errors.New("нет активных серверов")
	}
	return nil, fmt.Errorf("укажите ID сервера (--instance); активных серверов: %d", len(found))
}
func (f *Fleet) down(ctx context.Context, id string, all bool, reason string) error {
	release, leaseErr := f.lease()
	if leaseErr != nil {
		return leaseErr
	}
	defer release()
	if !all && id != "" {
		if err := f.load(); err != nil {
			return err
		}
		if w, err := f.target(id); err == nil && slotFree(w) {
			if v := w.View(); v.Phase == "error" || v.Phase == "unverified" {
				w.mu.Lock()
				w.st.Model = ""
				w.mu.Unlock()
				w.set("off", "")
			}
			return nil
		}
	}
	if err := f.refresh(ctx); err != nil {
		return err
	}
	f.refreshMu.Lock()
	defer f.refreshMu.Unlock()
	targets := f.snapshot()
	if !all {
		w, err := f.target(id)
		if err != nil {
			return err
		}
		targets = []*Core{w}
	}
	var errs []error
	for _, w := range targets {
		if slotFree(w) {
			if v := w.View(); v.Phase == "error" || v.Phase == "unverified" {
				w.mu.Lock()
				w.st.Model = ""
				w.mu.Unlock()
				w.set("off", "")
			}
			continue
		}
		w.Down(reason)
		if v := w.View(); v.Phase == "error" {
			errs = append(errs, errors.New(v.Message))
			continue
		}
	}
	return errors.Join(errs...)
}
func (f *Fleet) status(ctx context.Context, gui bool, pid int) StatusReport {
	if !gui {
		if err := f.refresh(ctx); err != nil {
			return StatusReport{Cloud: f.owner.cloud.Name(), Phase: "error", Message: err.Error(), InventoryError: err.Error()}
		}
		_, _ = f.owner.refreshCredit(ctx)
	}
	selected := f.defaultWorker()
	if selected == f.owner {
		return StatusReport{Cloud: f.owner.cloud.Name(), Phase: "checking", Message: "загружается список серверов"}
	}
	rep := selected.StatusReport(ctx, true, pid)
	rep.GUI = gui
	f.mu.Lock()
	rep.InventoryError = f.inventoryError
	f.mu.Unlock()
	rep.Servers = f.owner.Servers()
	rep.Machines = nil
	for _, w := range f.snapshot() {
		rep.Machines = append(rep.Machines, w.View().Machines...)
	}
	if !gui && len(rep.Machines) > 0 && !rep.APIReady {
		rep.Phase = "booting"
		rep.Message = "машина арендована в облаке"
	}
	if rep.Machines == nil {
		rep.Machines = []Machine{}
	}
	return rep
}

func (c *Core) RefreshServers(ctx context.Context) error {
	if c.fleet == nil {
		return errors.New("панель не инициализирована")
	}
	return c.fleet.refresh(ctx)
}
func (c *Core) RemoveServer(ctx context.Context, id string, all bool) error {
	return c.fleet.down(ctx, id, all, "вручную")
}
func (c *Core) MarkStopping(id string, all bool) {
	if c.fleet == nil {
		return
	}
	if err := c.fleet.load(); err != nil {
		return
	}
	var targets []*Core
	if all {
		targets = c.fleet.snapshot()
	} else if w, err := c.fleet.target(id); err == nil {
		targets = []*Core{w}
	}
	for _, w := range targets {
		if slotFree(w) {
			continue
		}
		w.mu.Lock()
		cancel := w.cancelUp
		w.mu.Unlock()
		if cancel != nil {
			cancel()
		}
		w.set("stopping", "остановка сервера в фоне…")
	}
}
func (c *Core) ReconnectServer(ctx context.Context, id string) error {
	w, err := c.fleet.target(id)
	if err != nil {
		return err
	}
	if w.serverInfo().ID == "" {
		return errors.New("нет арендованной машины")
	}
	return w.UpWith(ctx, UpOptions{resumeOnly: true, reconnect: true})
}

func isServerLog(line string, n int) bool {
	return strings.Contains(line, fmt.Sprintf("[сервер %d]", n))
}

func (c *Core) ServerNumber() int {
	if c.slot != nil {
		return c.slot.number
	}
	return 0
}
