package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/TsuranKirill/llms/internal/profiles"
)

// Core owns the rented machines and the tunnel. Up, Down and the reconnect of Tick never run at the same time.
type Core struct {
	zcodePending bool               // guarded by mu
	fleet        *Fleet             // set only on the cloud controller
	slot         *serverSlot        // set only on an isolated instance worker
	Dir          string             // folder of the profile: config.json, state.json, ssh_key.pem, logs\
	OnChange     func()             // something shown in the panel changed
	Choose       Choose             // machine selection callback
	OnLog        func(string)       // a line for the panel's journal
	OnCopy       func(string) error // set system clipboard text
	OnOpen       func(string) error // open target folder or URL in Explorer/browser

	cloud  Cloud
	p      Provider
	http   *http.Client
	debug  atomic.Bool
	poll   time.Duration // pause between polls of QuickPod and of the machine
	rates  string        // where the dollar rate comes from
	tasks  sync.WaitGroup
	busy   chan struct{}
	signer ssh.Signer
	pub    string

	creditMu        sync.Mutex // serialize balance reads from the panel, rental preflight and ticker
	configMu        sync.Mutex
	rateMu          sync.Mutex // one CBR request at a time; never held while drawing the window
	mu              sync.Mutex // guards everything below
	cfg             Config
	st              State
	phase, message  string
	credit          *float64
	tun             *tunnel
	cancelUp        context.CancelFunc
	lastCredit      time.Time
	creditError     string
	lastRateAttempt time.Time
	rateChecked     time.Time
	rateError       string
	lastStats       time.Time
	lastClean       time.Time
	lastReconcile   time.Time
	lowCreditWarned bool
}

func newCore(dir string, cloud Cloud) *Core {
	return &Core{Dir: dir, cloud: cloud, cfg: defaultConfigFor(cloud), phase: "off", poll: 5 * time.Second, busy: make(chan struct{}, 1), lastStats: time.Now(), rates: "https://www.cbr.ru/scripts/XML_daily.asp"}
}

// Machine is a rented machine as the window shows it; Main is the one the tunnel goes to.
type Machine struct {
	Rented
	Main bool
}

// View is a consistent copy of everything the window shows.
type View struct {
	Model          string
	Phase, Message string
	Cfg            Config
	Machines       []Machine
	Credit         *float64
	CreditChecked  time.Time
	CreditError    string
	Tunnel         bool
	IdleMin        int
	RateChecked    time.Time
	RateError      string
}

func (c *Core) View() View {
	c.mu.Lock()
	defer c.mu.Unlock()
	v := View{Phase: c.phase, Message: c.message, Cfg: c.cfg, Credit: c.credit, CreditChecked: c.lastCredit, CreditError: c.creditError, Tunnel: c.tun.alive(), RateChecked: c.rateChecked, RateError: c.rateError}
	if c.slot != nil {
		v.Cfg = c.Config()
		parent := c.slot.owner
		parent.mu.Lock()
		v.Credit, v.CreditChecked, v.CreditError = parent.credit, parent.lastCredit, parent.creditError
		v.RateChecked, v.RateError = parent.rateChecked, parent.rateError
		parent.mu.Unlock()
	}
	if c.st.ID != "" {
		v.Machines = append(v.Machines, Machine{Rented{
			Model:   c.st.Model,
			ID:      c.st.ID,
			Machine: c.st.Machine,
			GPU:     c.st.GPU,
			VRAMGiB: c.st.VRAMGiB,
			RAMGB:   c.st.RAMGB,
			Geo:     c.st.Geo,
			Dph:     c.st.Dph,
			Created: c.st.Created,
		}, true})
	}
	for _, r := range c.st.Pending {
		v.Machines = append(v.Machines, Machine{r, false})
	}
	v.Model = Model
	if len(v.Machines) > 0 && (c.slot != nil || v.Machines[0].Model != "") {
		v.Model = v.Machines[0].Model
	} else if c.st.Model != "" {
		v.Model = c.st.Model
	}
	if c.tun != nil {
		v.IdleMin = int(time.Since(time.Unix(c.tun.lastUse.Load(), 0)).Minutes())
	}
	return v
}

func (c *Core) Config() Config {
	if c.slot != nil {
		cfg := c.slot.owner.Config()
		cfg.LocalPort = c.slot.api
		cfg.GrafanaPort = c.slot.grafana
		return cfg
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

// Go runs fn in the background; a panic there is written to the journal instead of silently ending the program.
func (c *Core) Go(name string, fn func()) {
	c.tasks.Add(1)
	go func() {
		defer c.tasks.Done()
		defer func() {
			if r := recover(); r != nil {
				c.Log(fmt.Sprintf("ОШИБКА в фоновой задаче %s: %v\n%s", name, r, debug.Stack()))
			}
		}()
		fn()
	}()
}

func (c *Core) set(phase, msg string) {
	c.mu.Lock()
	changed := c.phase != phase || c.message != msg
	c.phase, c.message = phase, msg
	if changed && c.slot != nil {
		c.st.Phase, c.st.Message = phase, msg
		c.saveState()
	}
	c.mu.Unlock()
	if changed {
		c.Log(fmt.Sprintf("[%s] %s", phase, msg))
		c.changed()
	}
}

func (c *Core) changed() {
	if c.OnChange != nil {
		c.OnChange()
	}
}

func (c *Core) sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

var rateEntries = regexp.MustCompile(`(?s)<Valute\b[^>]*>.*?</Valute>`)
var usdCode = regexp.MustCompile(`<CharCode>\s*USD\s*</CharCode>`)
var usdValue = regexp.MustCompile(`<Value>\s*([^<]+)\s*</Value>`)
var usdNominal = regexp.MustCompile(`<Nominal>\s*([0-9]+)\s*</Nominal>`)
var rateDate = regexp.MustCompile(`<ValCurs[^>]*Date="([^"]+)"`)

// parseDollarRate reads only USD's own Valute entry. CBR's Windows-1251 currency names need no decoding:
// the code, date, nominal and value are ASCII, and another currency's value must never substitute for USD.
func parseDollarRate(raw []byte) (float64, string, error) {
	date := rateDate.FindSubmatch(raw)
	if date == nil {
		return 0, "", errors.New("нет даты курса ЦБ")
	}
	if _, err := time.Parse("02.01.2006", string(date[1])); err != nil {
		return 0, "", errors.New("некорректная дата курса ЦБ")
	}
	for _, entry := range rateEntries.FindAll(raw, -1) {
		if !usdCode.Match(entry) {
			continue
		}
		value, nominal := usdValue.FindSubmatch(entry), usdNominal.FindSubmatch(entry)
		if value == nil || nominal == nil {
			return 0, "", errors.New("нет значения или номинала USD")
		}
		rate, err := strconv.ParseFloat(strings.ReplaceAll(strings.TrimSpace(string(value[1])), ",", "."), 64)
		n, nominalErr := strconv.ParseFloat(string(nominal[1]), 64)
		if err != nil || nominalErr != nil || !validNumber(rate) || !validNumber(n) || rate <= 0 || n <= 0 {
			return 0, "", errors.New("некорректный курс USD")
		}
		return rate / n, string(date[1]), nil
	}
	return 0, "", errors.New("курс USD не найден")
}

// RefreshRate requests CBR's latest published dollar rate; only a previously received rate is a fallback.
func (c *Core) RefreshRate() {
	_ = c.refreshRate(context.Background())
}

func (c *Core) refreshRate(ctx context.Context) error {
	if c.slot != nil {
		return c.slot.owner.refreshRate(ctx)
	}
	c.rateMu.Lock()
	defer c.rateMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.lastRateAttempt = time.Now()
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rate, date, err := func() (float64, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.rates, nil)
		if err != nil {
			return 0, "", err
		}
		req.Header.Set("User-Agent", "VastLLM") // the bank answers 403 to Go's default User-Agent
		resp, err := c.http.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return 0, "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return 0, "", err
		}
		return parseDollarRate(raw)
	}()
	if err != nil {
		c.mu.Lock()
		c.rateError = err.Error()
		cfg := c.cfg
		c.mu.Unlock()
		if cfg.UsdRub > 0 {
			date := cfg.RateDate
			if date == "" {
				date = "дата неизвестна"
			}
			c.Log(fmt.Sprintf("курс ЦБ недоступен (%v), использую сохранённый %.2f ₽/$, курс от %s", err, cfg.UsdRub, date))
		} else {
			c.Log(fmt.Sprintf("курс ЦБ недоступен (%v), цены в рублях пока не рассчитаны. Обновите список", err))
		}
		c.changed()
		return err
	}
	c.configMu.Lock()
	c.mu.Lock()
	c.cfg.UsdRub, c.cfg.RateDate = rate, date
	c.rateChecked, c.rateError = time.Now(), ""
	cfg := c.cfg
	c.mu.Unlock()
	c.writeConfig(cfg)
	c.configMu.Unlock()
	c.Log(fmt.Sprintf("курс ЦБ: %.2f ₽/$, курс от %s (запрошен сейчас)", rate, date))
	c.changed()
	return nil
}

var dockerLayerLineRe = regexp.MustCompile(`^([0-9a-f]{12}):\s*(.*)$`)

// pullTracker tracks Docker image pull progress across cloud status_msg polls using real layer sizes from GHCR.
type pullTracker struct {
	layers     []registryLayer
	indexByID  map[string]int
	totalBytes int64
	done       map[string]bool // downloaded or already present
	pulled     map[string]bool // fully extracted / already exists
	seenAny    bool
}

func newPullTracker(m registryManifest) *pullTracker {
	idx := make(map[string]int, len(m.Layers))
	for i, l := range m.Layers {
		idx[l.ID] = i
	}
	return &pullTracker{
		layers:     m.Layers,
		indexByID:  idx,
		totalBytes: m.TotalBytes,
		done:       map[string]bool{},
		pulled:     map[string]bool{},
	}
}

type bootProgress struct {
	stage, event string
}

// observe reads the last provider event and preserves completed layers between polls.
func (p *pullTracker) observe(state, rawMsg string) bootProgress {
	state = strings.TrimSpace(state)
	if state == "" {
		state = "ожидание"
	}
	var lastLine string
	for _, raw := range strings.FieldsFunc(rawMsg, func(r rune) bool { return r == '\n' || r == '\r' }) {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		lastLine = line
		m := dockerLayerLineRe.FindStringSubmatch(strings.ToLower(line))
		if m == nil {
			if strings.Contains(strings.ToLower(line), "pulling from") {
				p.seenAny = true
			}
			continue
		}
		id, detail := m[1], strings.TrimSpace(m[2])
		p.seenAny = true
		switch {
		case strings.Contains(detail, "pull complete"), strings.Contains(detail, "already exists"):
			p.done[id] = true
			p.pulled[id] = true
			// Docker extracts layers strictly in order, so all earlier layers are already done.
			if idx, ok := p.indexByID[id]; ok {
				for i := 0; i < idx; i++ {
					p.done[p.layers[i].ID] = true
					p.pulled[p.layers[i].ID] = true
				}
			}
		case strings.Contains(detail, "extracting"):
			p.done[id] = true
			if idx, ok := p.indexByID[id]; ok {
				for i := 0; i < idx; i++ {
					p.done[p.layers[i].ID] = true
					p.pulled[p.layers[i].ID] = true
				}
			}
		case strings.Contains(detail, "download complete"), strings.Contains(detail, "verifying checksum"):
			p.done[id] = true
		}
		// Annotate large layer lines (> 10 MiB) with their exact size so retries/downloads make sense.
		if idx, ok := p.indexByID[id]; ok && p.layers[idx].Size >= 10<<20 {
			sizeGiB := float64(p.layers[idx].Size) / float64(1<<30)
			sizeLabel := fmt.Sprintf("%.0f МиБ", float64(p.layers[idx].Size)/float64(1<<20))
			if sizeGiB >= 0.5 {
				sizeLabel = fmt.Sprintf("%.2f ГиБ", sizeGiB)
			}
			origDetail := strings.TrimSpace(line[len(id)+1:])
			if origDetail != "" {
				lastLine = fmt.Sprintf("%s (%s): %s", id, sizeLabel, origDetail)
			} else {
				lastLine = fmt.Sprintf("%s (%s)", id, sizeLabel)
			}
		}
	}
	if !p.seenAny || len(p.layers) == 0 || p.totalBytes <= 0 {
		return bootProgress{state, lastLine}
	}
	var doneBytes int64
	doneCount := 0
	for _, l := range p.layers {
		if p.done[l.ID] {
			doneBytes += l.Size
			doneCount++
		}
	}
	pct := int(doneBytes * 100 / p.totalBytes)
	if pct >= 100 && len(p.pulled) < len(p.layers) {
		pct = 99
	}
	doneGiB := float64(doneBytes) / float64(1<<30)
	totalGiB := float64(p.totalBytes) / float64(1<<30)
	prefix := fmt.Sprintf("образ %d%% (%.2f/%.2f ГиБ · слоёв %d/%d)", pct, doneGiB, totalGiB, doneCount, len(p.layers))
	return bootProgress{prefix, lastLine}
}

func (b bootProgress) describe() string {
	stage, event := b.stage, b.event
	if stage == "loading" {
		stage = "запуск контейнера"
	}
	low := strings.ToLower(event)
	switch {
	case strings.Contains(low, "unexpected eof"):
		event = "соединение оборвалось при чтении (unexpected EOF). Ждём новый статус"
	case strings.Contains(low, "connection reset by peer"):
		event = "удалённая сторона сбросила соединение (connection reset by peer). Ждём новый статус"
	case strings.Contains(low, "i/o timeout"), strings.Contains(low, "tls handshake timeout"):
		event = "истекло время ожидания сетевого ответа. Ждём новый статус"
	case strings.Contains(low, "no space left on device"):
		event = "на удалённой машине закончилось место (no space left on device). Ждём новый статус"
	case strings.Contains(low, "no such host"):
		event = "на стороне облака не удалось найти адрес узла (no such host). Ждём новый статус"
	case strings.Contains(low, "retrying in"):
		event = "облако повторит загрузку слоя: " + event
	}
	if event == "" {
		return stage
	}
	return stage + " · " + event
}

// dial waits for the container and opens SSH to its own sshd (port 22 mapped to a random external port).
func (c *Core) dial(ctx context.Context, id, pinned string, boot time.Duration) (*ssh.Client, string, error) {
	start := time.Now()
	stallDeadline := start.Add(boot)
	hardDeadline := start.Add(boot + min(boot, 10*time.Minute))
	stallGrace := min(boot, 5*time.Minute)

	var tracker *pullTracker
	if c.http != nil && boot >= time.Minute {
		manifestCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if m, err := fetchGHCRManifest(manifestCtx, c.http, defaultImage); err == nil && len(m.Layers) > 0 {
			tracker = newPullTracker(m)
		}
		cancel()
	}
	if tracker == nil {
		tracker = newPullTracker(registryManifest{})
	}

	var running time.Time
	last := errors.New("машина не запустилась вовремя")
	lastAPI := ""
	var lastProgress bootProgress
	lastPortError := ""
	lastBootDetail := ""
	lastSSHErr := ""
	sshAttempts := 0
	for time.Now().Before(stallDeadline) && time.Now().Before(hardDeadline) {
		inst, err := c.p.Pod(ctx, id)
		if err == nil && lastAPI != "" {
			c.logf("%s #%s: связь с API восстановлена", c.p.Name(), short(id))
			lastAPI = ""
			lastProgress = bootProgress{}
		}
		switch {
		case ctx.Err() != nil:
			return nil, "", ctx.Err()
		case err != nil:
			if err.Error() != lastAPI {
				lastAPI = err.Error()
				c.set("booting", fmt.Sprintf("%s #%s: не удалось проверить статус машины. Повторяем запрос к API: %s", c.p.Name(), short(id), lastAPI))
			}
		case inst == nil:
			return nil, "", errors.New("машина исчезла")
		case inst.fatalBootError() != "":
			msg := inst.fatalBootError()
			c.Log(fmt.Sprintf("машина %s: %s", short(id), msg))
			return nil, "", errors.New(msg)
		case inst.running():
			if running.IsZero() {
				running = time.Now()
			}
			lastProgress = bootProgress{}
			c.set("booting", "контейнер запущен, подключаюсь по SSH")
			addr, addrErr := c.p.SSHAddress(*inst)
			if addrErr != nil {
				statusKey := "running/no-port:" + addrErr.Error()
				if statusKey != lastPortError {
					lastPortError = statusKey
					c.Log(fmt.Sprintf("машина %s запущена, жду SSH-порт (%v)", short(id), addrErr))
				}
			} else {
				sshAttempts++
				if sshAttempts == 1 {
					c.Log(fmt.Sprintf("SSH: подключаюсь к %s (машина %s)", addr, short(id)))
				}
				client, hostKey, err := dialSSH(ctx, addr, c.signer, pinned)
				if err == nil {
					c.Log(fmt.Sprintf("SSH: подключено к %s (попытка %d)", addr, sshAttempts))
					return client, hostKey, nil
				}
				last = err
				if err.Error() != lastSSHErr || sshAttempts%6 == 0 {
					lastSSHErr = err.Error()
					c.Log(fmt.Sprintf("SSH %s (попытка %d): %v — повтор", addr, sshAttempts, err))
				}
			}
			if time.Since(running) > 3*time.Minute {
				if sshAttempts == 0 {
					return nil, "", fmt.Errorf("за 3 мин облако не выдало адрес SSH для машины %s", short(id))
				}
				return nil, "", fmt.Errorf("SSH недоступен 3 мин после старта: %w", last)
			}
		default:
			progress := tracker.observe(inst.State, inst.StatusMsg)
			if progress != lastProgress {
				lastProgress = progress
				lastBootDetail = c.p.Name() + " #" + short(id) + ": " + progress.describe()
				c.set("booting", lastBootDetail)
				// Active image download/extraction progress extends the boot deadline up to hardDeadline.
				if tracker.seenAny {
					if next := time.Now().Add(stallGrace); next.After(stallDeadline) {
						stallDeadline = next
					}
				}
			}
		}
		if err := c.sleep(ctx, c.poll); err != nil {
			return nil, "", err
		}
	}
	elapsed := time.Since(start).Round(time.Second)
	if lastAPI != "" {
		return nil, "", fmt.Errorf("истекло время ожидания машины %s (%s). Последний запрос к API %s завершился ошибкой: %s", short(id), elapsed, c.p.Name(), lastAPI)
	}
	if !running.IsZero() {
		if sshAttempts == 0 {
			return nil, "", fmt.Errorf("за %s облако не выдало адрес SSH для машины %s", elapsed, short(id))
		}
		return nil, "", fmt.Errorf("за %s не удалось подключиться по SSH: %w", elapsed, last)
	}
	if lastBootDetail != "" {
		return nil, "", fmt.Errorf("истекло время запуска контейнера (%s). Последний статус: %s", elapsed, strings.TrimSuffix(lastBootDetail, ". Ждём новый статус"))
	}
	return nil, "", fmt.Errorf("за %s не получен статус запуска от %s", elapsed, c.p.Name())
}

// attach replaces the tunnel: the API port must be free, Grafana's is optional.
func (c *Core) attach(client *ssh.Client) error {
	cfg := c.Config()
	c.closeTunnel()
	t := newTunnel(client, func(err error) {
		c.Log(fmt.Sprintf("туннель: SSH-сессия оборвалась — %v", err))
	})
	if err := t.forward(cfg.LocalPort, 8080, true); err != nil {
		t.close()
		return fmt.Errorf("порт %d на этом ПК занят: %w", cfg.LocalPort, err)
	}
	if err := t.forward(cfg.GrafanaPort, 3000, false); err != nil {
		c.Log(fmt.Sprintf("Grafana: порт %d занят (%v)", cfg.GrafanaPort, err))
	} else {
		t.grafana = true
	}
	c.mu.Lock()
	c.tun = t
	c.mu.Unlock()
	// the card's power limit matters: the same GPU capped by its host runs up to 2x slower
	gpu, err := t.exec("nvidia-smi --query-gpu=name,power.limit,power.default_limit,memory.total,driver_version --format=csv,noheader")
	if err != nil {
		gpu = "не удалось узнать (" + err.Error() + ")"
	}
	c.Log("видеокарта машины: " + gpu)
	return nil
}

func (c *Core) closeTunnel() {
	c.mu.Lock()
	t := c.tun
	c.tun = nil
	c.mu.Unlock()
	t.close()
}

func (c *Core) tunnel() *tunnel {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tun
}

// reconnect opens a new tunnel to the main machine with its pinned host key.
func (c *Core) reconnect(ctx context.Context, wait time.Duration) error {
	c.mu.Lock()
	id, hostKey := c.st.ID, c.st.HostKey
	c.mu.Unlock()
	client, hostKey, err := c.dial(ctx, id, hostKey, wait)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.st.HostKey = hostKey
	c.saveState()
	c.mu.Unlock()
	return c.attach(client)
}

// Up rents a machine (or reconnects to the rented one) and waits until the model answers.
func (c *Core) Up() {
	_ = c.UpWith(context.Background(), UpOptions{})
}

func (c *Core) upWith(ctx context.Context, model string, choose Choose, onRented func()) error {
	start := time.Now()
	c.mu.Lock()
	id := c.st.ID
	c.mu.Unlock()
	if id == "" {
		var err error
		id, err = c.rentSelectedWith(ctx, model, choose, onRented)
		if err != nil {
			return err
		}
		if id == "" {
			c.set("off", "выбор отменён, ничего не арендовано")
			return nil
		}
	} else {
		if onRented != nil {
			onRented()
		}
		if !c.tunnel().alive() {
			c.set("booting", fmt.Sprintf("подключаюсь к машине %s", short(id)))
			if err := c.reconnect(ctx, 5*time.Minute); err != nil {
				return fmt.Errorf("машина %s не отвечает по SSH (%w). Up — повторить, Down — удалить", short(id), err)
			}
		}
	}
	err := c.waitReady(ctx, id, start)
	var bad *machineFailed
	if !errors.As(err, &bad) {
		return err
	}
	return c.failMachine(id, bad.machine, bad.reason, bad.permanent)
}

// Adopt the actual model after recovering a rental without local metadata.
func (c *Core) verifyRunningModel(id string) error {
	actual := localModelID(c.Config().LocalPort)
	if actual == "" {
		return fmt.Errorf("/v1/models машины %s не вернул единственный ID модели", short(id))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.st.ID != id {
		return errors.New("активная машина изменилась")
	}
	if c.st.Model != "" && c.st.Model != actual {
		return fmt.Errorf("заказана %s, API машины отдаёт %s. Проверьте версию образа и нажмите Down", c.st.Model, actual)
	}
	if _, known := profiles.Lookup(actual); !known {
		return fmt.Errorf("машина %s отдаёт неподдерживаемую модель %s", short(id), actual)
	}
	if c.slot != nil && c.tun != nil {
		title := fmt.Sprintf("%s #%s · %s", c.cloud.Name(), id, actual)
		tun := c.tun
		c.Go("Grafana", func() {
			if _, err := tun.exec("echo " + base64.StdEncoding.EncodeToString([]byte(title)) + " | base64 -d > /opt/monitoring/instance-title.tmp && mv /opt/monitoring/instance-title.tmp /opt/monitoring/instance-title"); err != nil {
				c.Log("Grafana: " + err.Error())
			}
		})
	}
	if c.st.Model == "" {
		c.st.Model = actual
		return c.saveState()
	}
	return nil
}

func permanentFailure(reason string) bool {
	r := strings.ToLower(reason)
	for _, part := range []string{"avx2", "мало памяти", "out of memory", "cuda", "архитектур", "architecture", "no kernel image", "forward compatibility"} {
		if strings.Contains(r, part) {
			return true
		}
	}
	return false
}

func (c *Core) failMachine(id string, machine int64, reason string, permanent bool) error {
	c.Log(fmt.Sprintf("машина %s не подошла: %s — удаляю", short(id), reason))
	c.closeTunnel()
	c.mu.Lock()
	c.blockLocked(machine, permanent, reason)
	c.mu.Unlock()
	if err := c.destroy(id); err != nil {
		return fmt.Errorf("запуск не удался (%s); удаление %s не подтверждено: %w. Нажмите Down", reason, short(id), err)
	}
	c.mu.Lock()
	if c.st.ID == id {
		c.st.ID, c.st.HostKey = "", ""
	}
	c.st.Pending = without(c.st.Pending, id)
	if c.slot != nil {
		c.st.Operation = ""
	}
	c.saveState()
	c.mu.Unlock()
	return fmt.Errorf("запуск не удался: %s. Машина удалена. Новый выбор — кнопкой Up", reason)
}

// machineFailed: Up deletes the failed machine and finishes without another rent.
type machineFailed struct {
	machine   int64
	reason    string
	permanent bool // it can never run the engine (no AVX2, too little memory): never rent it again
}

func (e *machineFailed) Error() string { return e.reason }

// blockLocked keeps a machine out of the offers: for good when it can never run the engine, otherwise for 3 hours.
// Callers hold c.mu.
func (c *Core) blockLocked(machine int64, permanent bool, reason string) {
	until := time.Now().Add(3 * time.Hour)
	if permanent {
		until = time.Time{}
	}
	c.st.Blocked = append(c.st.Blocked, Block{machine, until.UTC(), reason})
	c.saveState()
}

// blockedLocked drops the expired blocks and returns the machines still blocked. Callers hold c.mu.
func (c *Core) blockedLocked() []int64 {
	var keep []Block
	var machines []int64
	for _, b := range c.st.Blocked {
		if b.Until.IsZero() || time.Now().Before(b.Until) {
			keep = append(keep, b)
			machines = append(machines, b.Machine)
		}
	}
	c.st.Blocked = keep
	return machines
}

// blockedMachines returns active blocked machine IDs across the cloud owner and all Fleet slots.
func (c *Core) blockedMachines() []int64 {
	root := c
	if c.slot != nil {
		root = c.slot.owner
	}
	seen := map[int64]bool{}
	var out []int64
	collect := func(core *Core) {
		core.mu.Lock()
		ids := core.blockedLocked()
		core.mu.Unlock()
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	collect(root)
	if root.fleet != nil {
		for _, w := range root.fleet.snapshot() {
			if w != root {
				collect(w)
			}
		}
	}
	return out
}

// rentSelectedWith rents exactly the accepted offer, or resumes an existing pending machine.
func (c *Core) rentSelectedWith(ctx context.Context, model string, choose Choose, onRented func()) (string, error) {
	if c.signer == nil {
		var err error
		if c.signer, c.pub, err = loadKey(c.path("ssh_key.pem")); err != nil {
			return "", err
		}
	}
	c.mu.Lock()
	pending := append([]Rented(nil), c.st.Pending...)
	c.mu.Unlock()
	var r Rented
	if len(pending) > 0 {
		r = pending[0]
	} else {
		if choose == nil {
			return "", errors.New("окно выбора машины не подключено")
		}
		notice := ""
		for {
			c.set("selecting", "выберите машину или отмените аренду")
			o, accepted, err := choose(ctx, func(ctx context.Context) (SelectionData, error) {
				d, err := c.selectionForModel(ctx, model)
				d.Notice = notice
				return d, err
			})
			if err != nil {
				return "", err
			}
			if !accepted {
				c.Log("выбор машины отменён, аренда не выполнялась")
				return "", nil
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			cfg := c.Config()
			if !validNumber(cfg.UsdRub) || cfg.UsdRub <= 0 {
				return "", errors.New("курс ЦБ не получен: обновите список перед арендой")
			}
			credit, err := c.refreshCredit(ctx)
			if err != nil {
				return "", fmt.Errorf("баланс %s не проверен: %w", c.p.Name(), err)
			}
			if credit < o.Dph+o.DownloadUSD {
				return "", fmt.Errorf("пополните %s: на балансе %.0f ₽, нужно не менее %.0f ₽ на час и скачивание", c.p.Name(), credit*cfg.UsdRub, (o.Dph+o.DownloadUSD)*cfg.UsdRub)
			}
			c.set("renting", "арендую выбранную "+describe(o))
			operation := rentName()
			if c.slot != nil {
				if c.cloud == CloudVast {
					operation = VastLabel + "-" + operation
				}
				c.mu.Lock()
				if c.st.Operation != "" {
					c.mu.Unlock()
					return "", errors.New("предыдущая аренда ожидает сверки с облаком")
				}
				c.st.Operation = operation
				c.st.Model = o.Model
				persistErr := c.saveState()
				c.mu.Unlock()
				if persistErr != nil {
					return "", persistErr
				}
			}
			id, err := c.p.Rent(ctx, o, RentOptions{Template: cfg.Template, PublicKeyB64: base64.StdEncoding.EncodeToString([]byte(c.pub)), Name: operation})
			if errors.Is(err, ErrOfferUnavailable) {
				if c.slot != nil {
					c.mu.Lock()
					c.st.Operation = ""
					saveErr := c.saveState()
					c.mu.Unlock()
					if saveErr != nil {
						return "", saveErr
					}
				}
				notice = "Предложение занято. Список обновлён"
				c.Log(notice)
				continue
			}
			if err != nil {
				if c.slot != nil && !errors.Is(err, errRentalUnconfirmed) {
					c.mu.Lock()
					c.st.Operation = ""
					persistErr := c.saveState()
					c.mu.Unlock()
					if persistErr != nil {
						return "", errors.Join(err, persistErr)
					}
				}
				c.reconcileNow()
				return "", err
			}
			r = Rented{
				Model:   o.Model,
				ID:      id,
				Machine: o.Machine,
				GPU:     o.GPU,
				VRAMGiB: o.VRAMMiB / 1024,
				RAMGB:   o.RAM,
				Geo:     o.Geo,
				Dph:     o.Dph,
				Created: now(),
			}
			c.mu.Lock()
			c.st.Pending = append(c.st.Pending, r)
			saveErr := c.saveState()
			c.mu.Unlock()
			if saveErr != nil {
				return "", c.failMachine(id, o.Machine, "ID аренды не записан: "+saveErr.Error(), false)
			}
			c.Log(fmt.Sprintf("арендована %s: %s, %.1f ₽/ч, скачивание ≈ %.0f ₽", short(id), describe(o), o.Dph*cfg.UsdRub, o.DownloadUSD*cfg.UsdRub))
			break
		}
	}
	if onRented != nil {
		onRented()
	}
	c.set("booting", "машина качает образ и запускается (~5 мин)")
	client, hostKey, err := c.dial(ctx, r.ID, "", 10*time.Minute)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", c.failMachine(r.ID, r.Machine, err.Error(), false)
	}
	if ctx.Err() != nil {
		client.Close()
		return "", ctx.Err()
	}
	c.mu.Lock()
	c.st.Pending = without(c.st.Pending, r.ID)
	c.st.Model, c.st.ID, c.st.Machine, c.st.GPU, c.st.VRAMGiB, c.st.RAMGB, c.st.Geo, c.st.Dph, c.st.Created = r.Model, r.ID, r.Machine, r.GPU, r.VRAMGiB, r.RAMGB, r.Geo, r.Dph, r.Created
	c.st.HostKey = hostKey
	c.saveState()
	c.mu.Unlock()
	if err := c.attach(client); err != nil {
		if c.slot != nil {
			return "", err
		}
		return "", c.failMachine(r.ID, r.Machine, err.Error(), false)
	}
	return r.ID, nil
}

func rentName() string {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		panic(err)
	}
	return Label + "-" + hex.EncodeToString(nonce[:])
}

// waitReady follows /opt/llm/state, which llmd in the container keeps up to date.
func (c *Core) waitReady(ctx context.Context, id string, start time.Time) error {
	for deadline := time.Now().Add(60 * time.Minute); time.Now().Before(deadline); {
		if !c.tunnel().alive() {
			c.Log("связь потеряна, переподключаюсь")
			if err := c.reconnect(ctx, 3*time.Minute); err != nil {
				return fmt.Errorf("связь с машиной %s потеряна (%w). Она не удалена: Up — повторить, Down — удалить", short(id), err)
			}
		}
		// cat fails until llmd writes the file, so an error here just means the machine is still booting
		state, _ := c.tunnel().exec("cat /opt/llm/state 2>/dev/null")
		phase, detail, _ := strings.Cut(state, " ")
		switch phase {
		case "ready":
			if err := c.verifyRunningModel(id); err != nil {
				return err
			}
			c.set("ready", "готово за "+clock(time.Since(start)))
			return nil
		case "failed":
			c.mu.Lock()
			machine := c.st.Machine
			c.mu.Unlock()
			// llmd's own checks of the hardware: such a machine can never run the engine
			never := permanentFailure(detail)
			return &machineFailed{machine, detail, never}
		case "downloading":
			c.set("downloading", "качаю модель: "+detail)
		case "preparing":
			c.set("loading", "готовлю веса модели для движка (~2 мин)")
		case "loading":
			c.set("loading", "загружаю модель в память и GPU")
		default:
			c.set("booting", "контейнер запускается")
		}
		if err := c.sleep(ctx, c.poll); err != nil {
			return err
		}
	}
	c.mu.Lock()
	machine := c.st.Machine
	c.mu.Unlock()
	return &machineFailed{machine, "модель не загрузилась за 60 минут", false}
}

// destroy confirms absence using the provider's complete inventory.
func (c *Core) destroy(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	for attempt := range 40 {
		// A stale/corrupt state must never authorize deleting another program's instance.
		pod, err := c.p.Pod(ctx, id)
		if err == nil && pod == nil {
			c.Log(fmt.Sprintf("машина %s удалена (подтверждено API)", short(id)))
			return nil
		}
		if err == nil && !c.p.Owns(*pod) {
			return fmt.Errorf("машина %s имеет чужую метку; удаление запрещено", short(id))
		}
		if err == nil && attempt%6 == 0 {
			if err := c.p.Destroy(ctx, id); err != nil {
				c.Log(fmt.Sprintf("delete %s: %v", short(id), err))
			}
		}
		if err := c.sleep(ctx, c.poll); err != nil {
			break
		}
	}
	return fmt.Errorf("удаление %s не подтверждено %s", short(id), c.p.Name())
}

// ourPods lists every machine of this program QuickPod still has, known to state.json or not.
func (c *Core) ourPods() ([]Pod, error) {
	pods, err := c.p.Pods(context.Background())
	var ours []Pod
	for _, p := range pods {
		if c.p.Owns(p) && p.UUID != "" {
			ours = append(ours, p)
		}
	}
	return ours, err
}

// destroyPending removes an extra known machine after cloud confirmation.
func (c *Core) destroyPending(id string) {
	if err := c.destroy(id); err != nil {
		c.Log(err.Error())
		return
	}
	c.mu.Lock()
	c.st.Pending = without(c.st.Pending, id)
	c.saveState()
	c.mu.Unlock()
	c.changed()
}

// Down cancels Up and verifies the entire labeled inventory before reporting payment stopped.
func (c *Core) Down(reason string) {
	if c.fleet != nil {
		if err := c.fleet.down(context.Background(), "", false, reason); err != nil {
			c.set("error", err.Error())
		}
		return
	}
	c.mu.Lock()
	if c.cancelUp != nil {
		c.cancelUp()
	}
	c.mu.Unlock()
	c.busy <- struct{}{}
	defer func() { <-c.busy }()
	c.closeTunnel()
	c.set("stopping", "проверяю и удаляю машины ("+reason+")")
	var known []string
	c.mu.Lock()
	if c.st.ID != "" {
		known = append(known, c.st.ID)
	}
	for _, r := range c.st.Pending {
		if !slices.Contains(known, r.ID) {
			known = append(known, r.ID)
		}
	}
	c.mu.Unlock()
	ours, listErr := c.ourPods()
	for _, p := range ours {
		if !slices.Contains(known, p.UUID) {
			known = append(known, p.UUID)
		}
	}
	var left []string
	for _, id := range known {
		if err := c.destroy(id); err != nil {
			c.Log(err.Error())
			left = append(left, id)
		}
	}
	// A rent whose response arrived late can appear after the first inventory read.
	for pass := 0; pass < 3; pass++ {
		live, err := c.ourPods()
		listErr = err
		if err != nil {
			break
		}
		if len(live) == 0 {
			break
		}
		for _, p := range live {
			if !slices.Contains(left, p.UUID) {
				if err := c.destroy(p.UUID); err != nil {
					c.Log(err.Error())
					left = append(left, p.UUID)
				}
			}
		}
	}
	final, err := c.ourPods()
	if err != nil {
		listErr = err
	}
	for _, p := range final {
		if !slices.Contains(left, p.UUID) {
			left = append(left, p.UUID)
		}
	}
	if c.slot != nil {
		c.mu.Lock()
		unresolved := c.st.Operation != "" && len(known) == 0
		c.mu.Unlock()
		if unresolved || listErr != nil || len(left) > 0 {
			reason := "облако пока не подтвердило результат аренды или удаления"
			if listErr != nil {
				reason = listErr.Error()
			}
			c.set("error", reason+". Метка сохранена. Обновите статусы и повторите удаление.")
			return
		}
	}
	c.mu.Lock()
	c.st = State{Blocked: c.st.Blocked}
	for _, id := range left {
		c.st.Pending = append(c.st.Pending, Rented{ID: id, Created: now()})
	}
	c.saveState()
	c.mu.Unlock()
	if listErr != nil {
		c.set("error", "полный список машин "+c.p.Name()+" не подтверждён: "+listErr.Error()+". Нажмите Down ещё раз")
		return
	}
	if len(left) > 0 {
		c.set("error", "удаление "+shorts(left)+" не подтверждено — нажмите Down ещё раз")
		return
	}
	if len(known) == 0 {
		c.set("off", "машин нет (подтверждено API)")
	} else {
		c.set("off", "машины удалены, оплата остановлена")
	}
}

func (c *Core) checkCredit() {
	_, _ = c.refreshCredit(context.Background())
}

func (c *Core) refreshCredit(ctx context.Context) (float64, error) {
	if c.slot != nil {
		return c.slot.owner.refreshCredit(ctx)
	}
	c.creditMu.Lock()
	defer c.creditMu.Unlock()
	credit, err := c.p.Credit(ctx)
	if errors.Is(ctx.Err(), context.Canceled) {
		return 0, ctx.Err()
	}
	c.mu.Lock()
	previousError := c.creditError
	if err != nil {
		c.creditError = err.Error()
		c.mu.Unlock()
		if previousError != err.Error() {
			c.logf("Не удалось обновить баланс %s: %v", c.p.Name(), err)
			c.changed()
		}
		return 0, err
	}
	c.credit, c.lastCredit, c.creditError = &credit, time.Now(), ""
	warn := credit < 1 && !c.lowCreditWarned
	c.lowCreditWarned = credit < 1
	c.mu.Unlock()
	if previousError != "" {
		c.logf("Баланс %s снова доступен", c.p.Name())
	}
	c.debugf("баланс %s %.0f ₽", c.p.Name(), credit*c.Config().UsdRub)
	if warn {
		c.Log(fmt.Sprintf("⚠ баланс %s почти кончился: %.0f ₽. Пополните облако: остановленная машина продолжает оплачивать диск", c.p.Name(), credit*c.Config().UsdRub))
	}
	c.changed()
	return credit, nil
}

// reconcile, every 10 minutes beside no Up or Down: a machine of this program that QuickPod lists and state.json does
// not (a rent whose answer was lost) is billed unseen - it is taken into state.json, so the window shows it and Down
// deletes it.
func (c *Core) reconcile() {
	hasKey := c.Config().Key != "" // Key takes c.mu itself: it must not be called under the lock
	c.mu.Lock()
	due := time.Since(c.lastReconcile) > 10*time.Minute && hasKey
	if due {
		c.lastReconcile = time.Now()
	}
	c.mu.Unlock()
	if !due {
		return
	}
	c.reconcileNow()
}

func (c *Core) reconcileNow() {
	ours, err := c.ourPods()
	if err != nil {
		c.debugf("сверка с %s: %v", c.p.Name(), err)
		return
	}
	c.mu.Lock()
	var found []string
	for _, p := range ours {
		known := p.UUID == c.st.ID
		for _, r := range c.st.Pending {
			known = known || r.ID == p.UUID
		}
		if !known {
			c.st.Pending = append(c.st.Pending, Rented{
				Model:   c.st.Model,
				ID:      p.UUID,
				Machine: p.Machine,
				GPU:     p.GPU,
				VRAMGiB: p.VRAMGiB,
				RAMGB:   p.RAMGB,
				Geo:     p.Geo,
				Dph:     p.Dph,
				Created: now(),
			})
			found = append(found, p.UUID)
		}
	}
	if len(found) > 0 {
		c.saveState()
	}
	c.mu.Unlock()
	if len(found) > 0 {
		c.logf("⚠ у %s есть машины этой программы, о которых она не знала: %s — они оплачиваются, Down удалит их", c.p.Name(), shorts(found))
		c.changed()
	}
}

// Tick runs every 30 s: balance, the check for unseen machines, and the tunnel to the main machine is reopened when it
// drops.
func (c *Core) Tick() {
	if c.fleet != nil {
		c.fleet.tick()
		return
	}
	c.mu.Lock()
	id, creditAge, cleanAge, rateAge := c.st.ID, time.Since(c.lastCredit), time.Since(c.lastClean), time.Since(c.lastRateAttempt)
	c.mu.Unlock()
	if rateAge > time.Hour {
		c.RefreshRate()
	}
	if creditAge > 10*time.Minute && c.Config().Key != "" {
		c.checkCredit()
	}
	if cleanAge > 24*time.Hour {
		c.mu.Lock()
		c.lastClean = time.Now()
		c.mu.Unlock()
		c.cleanLogs()
	}
	select {
	case c.busy <- struct{}{}: // a reconnect can take minutes: one at a time, and never beside Up or Down
	default:
		return
	}
	defer func() { <-c.busy }()
	c.reconcile()
	if id == "" {
		return
	}
	if !c.tunnel().alive() {
		c.restoreTunnel(id)
	}
	c.mu.Lock()
	report := time.Since(c.lastStats) > 10*time.Minute
	if report {
		c.lastStats = time.Now()
	}
	c.mu.Unlock()
	if t := c.tunnel(); report && t != nil {
		c.debugf("туннель %v, машина %s, запросов через туннель за 10 мин: %d", t.alive(), short(id), t.requests.Swap(0))
	}
}

func (c *Core) restoreTunnel(id string) {
	ctx := context.Background()
	c.Log("связь потеряна, переподключаюсь")
	inst, err := c.p.Pod(ctx, id)
	switch {
	case err != nil:
		c.Log(fmt.Sprintf("переподключение не удалось: %v", err))
		return
	case inst == nil:
		c.closeTunnel()
		c.mu.Lock()
		c.st.ID = ""
		c.saveState()
		c.mu.Unlock()
		c.set("error", "машина пропала у "+c.p.Name()+" — нажмите Up")
		return
	case inst.stopped():
		credit, err := c.refreshCredit(ctx)
		balance := "баланс проверить не удалось"
		if rate := c.Config().UsdRub; err == nil && rate > 0 {
			balance = fmt.Sprintf("баланс %.0f ₽", credit*rate)
		}
		c.set("error", fmt.Sprintf("%s остановил машину %s (%s). Диск продолжает оплачиваться. Down удалит машину", c.p.Name(), short(id), balance))
		return
	}
	if err := c.reconnect(ctx, 3*time.Minute); err != nil {
		c.Log(fmt.Sprintf("переподключение не удалось: %v", err))
		return
	}
	c.Log("связь восстановлена")
	if state, _ := c.tunnel().exec("cat /opt/llm/state 2>/dev/null"); state == "ready" {
		if err := c.verifyRunningModel(id); err != nil {
			c.set("error", err.Error())
			return
		}
		c.set("ready", "связь восстановлена")
	}
}

// Startup reconciles state.json with what is really rented at QuickPod (after a restart or a PC reboot), then reconnects.
func (c *Core) Startup() {
	if c.fleet != nil {
		c.fleet.start()
		return
	}
	c.busy <- struct{}{}
	held := true
	defer func() {
		if held {
			<-c.busy
		}
	}()
	c.set("checking", "проверяю машины облака")
	var err error
	if c.signer, c.pub, err = loadKey(c.path("ssh_key.pem")); err != nil {
		c.set("error", err.Error())
		return
	}
	c.loadState()
	hint := c.loadConfig()
	cfg := c.Config()
	c.debug.Store(cfg.Debug)
	if hint != "" {
		c.set("error", hint)
	}
	c.Log(fmt.Sprintf("настройки: %s, образ %s, порты %d/%d, журнал %d дн", c.p.Name(), defaultImage, cfg.LocalPort, cfg.GrafanaPort, cfg.LogDays))
	c.Go("rate", c.RefreshRate)
	if c.Config().Key == "" {
		return
	}
	c.checkCredit()
	live, err := c.p.Pods(context.Background())
	if err != nil {
		c.set("error", "не удалось проверить "+c.p.Name()+": "+err.Error())
		return
	}
	c.mu.Lock()
	rented := map[string]Pod{}
	for _, p := range live {
		if c.p.Owns(p) {
			rented[p.UUID] = p
		}
	}
	if _, ok := rented[c.st.ID]; c.st.ID != "" && !ok {
		c.logLocked(fmt.Sprintf("машины %s у %s больше нет", short(c.st.ID), c.p.Name()))
		c.st.ID = ""
	}
	known := map[string]bool{c.st.ID: true}
	var pending []Rented
	for _, r := range c.st.Pending {
		if _, ok := rented[r.ID]; ok {
			pending = append(pending, r)
			known[r.ID] = true
		}
	}
	for id, i := range rented { // rented by this program but missing from state.json: adopt, never lose track
		if !known[id] {
			pending = append(pending, Rented{
				ID:      id,
				Machine: i.Machine,
				GPU:     i.GPU,
				VRAMGiB: i.VRAMGiB,
				RAMGB:   i.RAMGB,
				Geo:     i.Geo,
				Dph:     i.Dph,
				Created: now(),
			})
		}
	}
	c.st.Pending = pending
	c.saveState()
	main, extra := c.st.ID, append([]Rented(nil), pending...)
	c.mu.Unlock()
	c.Log(fmt.Sprintf("в %s машин этой программы: %d", c.p.Name(), len(rented)))
	switch {
	case main != "" || len(extra) > 0:
		<-c.busy
		held = false
		c.Up()
	default:
		c.set("off", "машин нет")
	}
}

func without(list []Rented, id string) []Rented {
	var out []Rented
	for _, r := range list {
		if r.ID != id {
			out = append(out, r)
		}
	}
	return out
}

func ids(list []Rented) string {
	var s []string
	for _, r := range list {
		s = append(s, r.ID)
	}
	return shorts(s)
}

// Short is how the window names a machine.
func (r Rented) Short() string { return short(r.ID) }

// short is the first block of a pod UUID: enough to tell machines apart in the window and the journal.
func short(uuid string) string {
	if head, _, ok := strings.Cut(uuid, "-"); ok {
		return head
	}
	return uuid
}

func shorts(list []string) string {
	s := make([]string, len(list))
	for i, id := range list {
		s[i] = short(id)
	}
	return strings.Join(s, ", ")
}

// describe is how an offer shows in the window and the journal.
func describe(o Offer) string {
	return fmt.Sprintf("%s · %s, %d потоков · %.0f ГБ RAM · PCIe %s x%s · %s · сеть %.0f Мбит/с", o.GPU, o.CPU, o.Threads, o.RAM, o.PCIe, o.Lanes, o.Geo, o.Inet)
}

func clock(d time.Duration) string {
	return fmt.Sprintf("%02d:%02d", int(d.Minutes()), int(d.Seconds())%60)
}

func yesNo(b bool) string {
	if b {
		return "да"
	}
	return "нет"
}
