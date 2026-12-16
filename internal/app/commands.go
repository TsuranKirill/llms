package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// CommandInfo describes a single action in the unified Web/CLI command registry.
type CommandInfo struct {
	ID             string   `json:"id"`
	Label          string   `json:"label"`
	Menu           []string `json:"menu"`
	Enabled        bool     `json:"enabled"`
	DisabledReason *string  `json:"disabledReason"`
	Params         string   `json:"params"`
}

// CommandCall represents a request to execute a registered command by ID with optional parameters.
type CommandCall struct {
	Command string         `json:"command"`
	Params  map[string]any `json:"params,omitempty"`
}

// CommandResult is the structured outcome of executing a command.
type CommandResult struct {
	Command string `json:"command"`
	OK      bool   `json:"ok"`
	Result  any    `json:"result,omitempty"`
	Error   string `json:"error,omitempty"`
}

func disabledPtr(reason string) *string {
	if reason == "" {
		return nil
	}
	return &reason
}

var busyPhases = []string{"checking", "selecting", "renting", "booting", "downloading", "loading", "stopping"}

// UpEnabled reports whether the Up action is currently allowed and, if not, why.
// Used identically by both the GUI button and the CLI command registry.
func (c *Core) UpEnabled() (bool, string) {
	if c.fleet != nil {
		return true, ""
	}
	v := c.View()
	if slices.Contains(busyPhases, v.Phase) {
		return false, "выполняется операция: " + PhaseTitle(v.Phase)
	}
	if v.Phase == "ready" {
		return false, "машина уже работает"
	}
	return true, ""
}

// DownEnabled reports whether the Down action is currently allowed and, if not, why.
func (c *Core) DownEnabled() (bool, string) {
	v := c.View()
	if v.Phase == "stopping" {
		return false, "удаление уже выполняется"
	}
	return true, ""
}

// GrafanaEnabled reports whether the Grafana metrics dashboard is currently reachable through the tunnel.
func (c *Core) GrafanaEnabled() (bool, string) {
	if c.slot != nil {
		if t := c.tunnel(); t.alive() && t.grafana {
			return true, ""
		}
		return false, "порт Grafana этого сервера не подключён"
	}
	v := c.View()
	if v.Tunnel || probeLocalAPI(v.Cfg.LocalPort) {
		return true, ""
	}
	return false, "туннель закрыт"
}

// RemoteEnabled reports whether SSH / remote container commands have an active or known machine.
func (c *Core) RemoteEnabled() (bool, string) {
	v := c.View()
	if v.Tunnel || len(v.Machines) > 0 {
		return true, ""
	}
	return false, "нет арендованных машин"
}

// APIURL returns the local OpenAI-compatible endpoint URL for ZCode.
func (c *Core) APIURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", c.Config().LocalPort)
}

// GrafanaURL returns the local Grafana dashboard URL.
func (c *Core) GrafanaURL() string {
	return fmt.Sprintf("http://127.0.0.1:%d/d/llm-metrics", c.Config().GrafanaPort)
}

// LogsDir returns the path to the profile's logs directory.
func (c *Core) LogsDir() string {
	return filepath.Join(c.Dir, "logs")
}

// CopyAPIURL copies the local OpenAI API URL to the clipboard (GUI button "Копировать" next to URL API).
func (c *Core) CopyAPIURL() (string, error) {
	_, _ = c.EnsureLoaded()
	url := c.APIURL()
	if c.OnCopy != nil {
		if err := c.OnCopy(url); err != nil {
			return "", err
		}
		return url, nil
	}
	if err := setSystemClipboard(url); err != nil {
		return "", err
	}
	return url, nil
}

// CopyModel copies the model identifier to the clipboard (GUI button "Копировать" next to Модель).
func (c *Core) CopyModel() (string, error) {
	model := c.View().Model
	if c.OnCopy != nil {
		if err := c.OnCopy(model); err != nil {
			return "", err
		}
		return model, nil
	}
	if err := setSystemClipboard(model); err != nil {
		return "", err
	}
	return model, nil
}

// OpenGrafana opens the local Grafana dashboard in the user's browser (GUI button "Grafana · метрики").
func (c *Core) OpenGrafana() (string, error) {
	_, _ = c.EnsureLoaded()
	url := c.GrafanaURL()
	if c.slot != nil {
		if ok, why := c.GrafanaEnabled(); !ok {
			return url, errors.New(why)
		}
	}
	if c.OnOpen != nil {
		return url, c.OnOpen(url)
	}
	return url, openSystemTarget(url)
}

// OpenDir opens the profile working directory in Windows Explorer (GUI button "Папка программы").
func (c *Core) OpenDir() (string, error) {
	if c.OnOpen != nil {
		return c.Dir, c.OnOpen(c.Dir)
	}
	return c.Dir, openSystemTarget(c.Dir)
}

// OpenLogsDir opens the logs folder in Windows Explorer (GUI button "Файлы логов").
func (c *Core) OpenLogsDir() (string, error) {
	logs := c.LogsDir()
	_ = os.MkdirAll(logs, 0o755)
	if c.OnOpen != nil {
		return logs, c.OnOpen(logs)
	}
	return logs, openSystemTarget(logs)
}

// Commands returns the complete registry of Web and CLI commands with their live enabled/disabled state.
func (c *Core) Commands(live bool) []CommandInfo {
	if !live {
		_, _ = c.EnsureLoaded()
	}
	upOK, upWhy := c.UpEnabled()
	downOK, downWhy := c.DownEnabled()
	grafOK, grafWhy := c.GrafanaEnabled()
	remOK, remWhy := c.RemoteEnabled()

	list := []CommandInfo{
		{
			ID:             "cloud.up",
			Label:          "Up · выбрать и запустить",
			Menu:           []string{"Cloud"},
			Enabled:        upOK,
			DisabledReason: disabledPtr(upWhy),
			Params:         `{"offer_id":str?,"additional":bool=false,"cheapest":bool=false,"gpu":str?,"model":str?,"wait":bool=false}`,
		},
		{
			ID:             "cloud.down",
			Label:          "Удалить сервер",
			Menu:           []string{"Cloud"},
			Enabled:        downOK,
			DisabledReason: disabledPtr(downWhy),
			Params:         `{"instance":str?,"all":bool=false,"reason":str="CLI"}`,
		},
		{
			ID:             "open.grafana",
			Label:          "Grafana · метрики",
			Menu:           []string{"Cloud"},
			Enabled:        grafOK,
			DisabledReason: disabledPtr(grafWhy),
			Params:         `{"open_browser":bool=true}`,
		},
		{
			ID:             "clipboard.copyUrl",
			Label:          "Копировать URL API",
			Menu:           []string{"ZCode"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "clipboard.copyModel",
			Label:          "Копировать модель",
			Menu:           []string{"ZCode"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "open.dir",
			Label:          "Папка программы",
			Menu:           []string{"Logs"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "open.logs",
			Label:          "Файлы логов",
			Menu:           []string{"Logs"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "offers.list",
			Label:          "Обновить список",
			Menu:           []string{"Selection"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{"gpu":str?,"model":str?,"limit":0..500=15,"rejected":bool=false}`,
		},
		{
			ID:             "rate.refresh",
			Label:          "Обновить курс ЦБ РФ",
			Menu:           []string{"Selection"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "status.get",
			Label:          "Статус программы и машин",
			Menu:           []string{"Diagnostics"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "cloud.startup",
			Label:          "Стартовая сверка с облаком",
			Menu:           []string{"Cloud"},
			Enabled:        upOK,
			DisabledReason: disabledPtr(upWhy),
			Params:         `{}`,
		},
		{
			ID:             "cloud.tick",
			Label:          "Фоновая проверка (баланс и туннель)",
			Menu:           []string{"Cloud"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "config.get",
			Label:          "Показать настройки",
			Menu:           []string{"Config"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
		{
			ID:             "config.set",
			Label:          "Изменить настройку",
			Menu:           []string{"Config"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{"key":"local_port|grafana_port|autostart|log_retention_days|debug_log|quickpod_template_uuid","value":str}`,
		},
		{
			ID:             "hosts.unblock",
			Label:          "Разблокировать хосты",
			Menu:           []string{"Config"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{"machine_id":int=0}`,
		},
		{
			ID:             "logs.tail",
			Label:          "Журнал работы",
			Menu:           []string{"Logs"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{"tail":1..10000=50}`,
		},
		{
			ID:             "remote.logs",
			Label:          "Логи контейнера по SSH",
			Menu:           []string{"Diagnostics"},
			Enabled:        remOK,
			DisabledReason: disabledPtr(remWhy),
			Params:         `{"tail":1..10000=40}`,
		},
		{
			ID:             "remote.ssh",
			Label:          "Выполнить команду по SSH",
			Menu:           []string{"Diagnostics"},
			Enabled:        remOK,
			DisabledReason: disabledPtr(remWhy),
			Params:         `{"command":str}`,
		},
		{
			ID:             "doctor.run",
			Label:          "Полная диагностика профиля",
			Menu:           []string{"Diagnostics"},
			Enabled:        true,
			DisabledReason: nil,
			Params:         `{}`,
		},
	}
	if c.fleet != nil {
		for _, cmd := range []struct{ id, label, params string }{
			{"servers.refresh", "Обновить статусы", "{}"}, {"servers.select", "Выбрать сервер", "{instance}"}, {"servers.add", "+ Сервер", "{model, offer_id, cheapest, wait}"}, {"servers.reconnect", "Переподключить", "{instance}"}, {"servers.remove", "Удалить этот сервер", "{instance}"}, {"servers.removeAll", "Удалить все серверы этого облака", "{all:true}"}} {
			list = append(list, CommandInfo{ID: cmd.id, Label: cmd.label, Menu: []string{"Серверы"}, Enabled: true, Params: cmd.params})
		}
	}
	return list
}

// ExecuteCommand runs a command from the registry by ID and returns its structured result.
func (c *Core) ExecuteCommand(ctx context.Context, live bool, pid int, id string, params map[string]any) (any, error) {
	if params == nil {
		params = map[string]any{}
	}
	boolParam := func(k string, def bool) bool {
		v, ok := params[k]
		if !ok || v == nil {
			return def
		}
		if b, err := strconv.ParseBool(str(v)); err == nil {
			return b
		}
		return def
	}
	intParam := func(k string, def int) int {
		v, ok := params[k]
		if !ok || v == nil {
			return def
		}
		if n, err := strconv.Atoi(str(v)); err == nil {
			return n
		}
		return def
	}

	if c.fleet != nil {
		f := c.fleet
		instance := strings.TrimSpace(str(params["instance"]))
		switch id {
		case "servers.refresh":
			err := f.refresh(ctx)
			return c.Servers(), err
		case "servers.select", "servers.reconnect":
			if err := f.refresh(ctx); err != nil {
				return nil, err
			}
			w, err := f.target(instance)
			if err != nil {
				return nil, err
			}
			if id == "servers.select" {
				c.SelectServer(w.slot.number)
				c.changed()
				return w.serverInfo(), nil
			}
			return nil, c.ReconnectServer(ctx, instance)
		case "servers.add":
			opts := UpOptions{Additional: true, Model: str(params["model"]), OfferID: str(params["offer_id"]), GPU: str(params["gpu"]), Cheapest: boolParam("cheapest", false), Wait: boolParam("wait", false)}
			if opts.OfferID == "" && !opts.Cheapest {
				return nil, errors.New("укажите offer_id или cheapest")
			}
			if live && !opts.Wait {
				c.Go("добавление", func() {
					if err := c.UpWith(context.Background(), opts); err != nil {
						c.Log(err.Error())
					}
				})
				return c.Servers(), nil
			}
			return nil, c.UpWith(ctx, opts)
		case "cloud.down", "down", "servers.remove", "servers.removeAll":
			all := boolParam("all", false)
			if id == "servers.removeAll" && !all {
				return nil, errors.New("подтвердите удаление всех серверов параметром all")
			}
			if id == "servers.remove" && instance == "" {
				return nil, errors.New("укажите instance")
			}
			if all && instance != "" {
				return nil, errors.New("выберите instance или all")
			}
			err := f.down(ctx, instance, all, "CLI")
			return c.Servers(), err
		case "logs.tail", "logs", "remote.logs", "remote.ssh", "ssh", "open.grafana", "clipboard.copyUrl", "clipboard.copyModel":
			if err := f.load(); err != nil {
				return nil, err
			}
			w := f.defaultWorker()
			if instance != "" {
				var err error
				w, err = f.target(instance)
				if err != nil {
					return nil, err
				}
			}
			return w.ExecuteCommand(ctx, live, pid, id, params)
		}
	}
	switch id {
	case "commands.list", "commands":
		return c.Commands(live), nil

	case "status.get", "status":
		return c.StatusReport(ctx, live, pid), nil

	case "cloud.up", "up":
		opts := UpOptions{
			Additional: boolParam("additional", false),
			Model:      strings.TrimSpace(str(params["model"])),
			OfferID:    strings.TrimSpace(str(params["offer_id"])),
			Cheapest:   boolParam("cheapest", false),
			GPU:        strings.TrimSpace(str(params["gpu"])),
			Wait:       boolParam("wait", false),
		}
		if err := opts.validateModel(); err != nil {
			return nil, err
		}
		if opts.Additional && c.fleet != nil {
			return c.ExecuteCommand(ctx, live, pid, "servers.add", params)
		}
		_, _ = c.EnsureLoaded()
		if len(c.View().Machines) == 0 && opts.OfferID == "" && !opts.Cheapest {
			return nil, errors.New("укажите offer_id или cheapest=true для запуска аренды")
		}
		if live && !opts.Wait {
			c.Go("CLI Up", func() {
				_ = c.UpWith(context.Background(), opts)
			})
			return c.StatusReport(ctx, live, pid), nil
		}
		err := c.UpWith(ctx, opts)
		return c.StatusReport(ctx, live, pid), err

	case "cloud.down", "down":
		reason := cmp.Or(strings.TrimSpace(str(params["reason"])), "CLI")
		c.Down(reason)
		rep := c.StatusReport(ctx, live, pid)
		if rep.Phase == "error" {
			return rep, errors.New(rep.Message)
		}
		return rep, nil

	case "cloud.startup", "startup":
		c.Startup()
		return c.StatusReport(ctx, live, pid), nil

	case "cloud.tick", "tick":
		c.Tick()
		return c.StatusReport(ctx, live, pid), nil

	case "rate.refresh", "rate":
		_, _ = c.EnsureLoaded()
		err := c.refreshRate(ctx)
		cfg := c.Config()
		v := c.View()
		res := map[string]any{
			"usd_rub":      cfg.UsdRub,
			"usd_rub_date": cfg.RateDate,
			"rate_error":   v.RateError,
		}
		if err != nil && cfg.UsdRub <= 0 {
			return res, err
		}
		return res, nil

	case "offers.list", "offers":
		gpu := strings.TrimSpace(str(params["gpu"]))
		limit := intParam("limit", 15)
		rejected := boolParam("rejected", false)
		return c.OffersReport(ctx, gpu, strings.TrimSpace(str(params["model"])), limit, rejected)

	case "open.grafana", "grafana":
		_, _ = c.EnsureLoaded()
		url := c.GrafanaURL()
		openBrowser := boolParam("open_browser", true)
		if openBrowser {
			if _, err := c.OpenGrafana(); err != nil {
				return map[string]any{"url": url}, err
			}
		}
		return map[string]any{"url": url, "opened": openBrowser, "tunnel": c.View().Tunnel}, nil

	case "open.dir":
		dir, err := c.OpenDir()
		return map[string]any{"path": dir, "opened": err == nil}, err

	case "open.logs":
		logs, err := c.OpenLogsDir()
		return map[string]any{"path": logs, "opened": err == nil}, err

	case "clipboard.copyUrl":
		val, err := c.CopyAPIURL()
		return map[string]any{"field": "api_url", "copied": val}, err

	case "clipboard.copyModel":
		val, err := c.CopyModel()
		return map[string]any{"field": "model", "copied": val}, err

	case "config.get":
		return c.ConfigReport(), nil

	case "config.set":
		key := strings.TrimSpace(str(params["key"]))
		val := strings.TrimSpace(str(params["value"]))
		if key == "" {
			return nil, errors.New("не указан параметр key для config.set")
		}
		return c.SetConfigField(key, val)

	case "hosts.unblock", "unblock":
		if c.fleet != nil {
			release, err := c.fleet.lease()
			if err != nil {
				return nil, err
			}
			defer release()
			if err = c.fleet.load(); err != nil {
				return nil, err
			}
			var mid int64
			if raw := params["machine_id"]; raw != nil {
				mid, err = strconv.ParseInt(str(raw), 10, 64)
				if err != nil || mid < 0 {
					return nil, errors.New("неверный ID хоста")
				}
			}
			removed := 0
			for _, w := range c.fleet.snapshot() {
				removed += w.ClearBlocks(mid)
			}
			return map[string]any{"removed": removed}, nil
		}
		var machineID int64
		if raw, ok := params["machine_id"]; ok && raw != nil {
			machineID, _ = strconv.ParseInt(str(raw), 10, 64)
		}
		removed := c.ClearBlocks(machineID)
		return map[string]any{"removed": removed}, nil

	case "logs.tail", "logs":
		tail := intParam("tail", 50)
		path, lines, err := c.ReadLogs(tail)
		if err != nil {
			return nil, err
		}
		return map[string]any{"path": path, "lines": lines}, nil

	case "remote.logs":
		tail := intParam("tail", 40)
		out, err := c.RemoteLogs(ctx, tail)
		return map[string]any{"output": out}, err

	case "remote.ssh", "ssh":
		cmdStr := strings.TrimSpace(str(params["command"]))
		out, err := c.ExecSSH(ctx, cmdStr)
		return map[string]any{"command": cmdStr, "output": out}, err

	case "doctor.run", "doctor":
		rep := c.Doctor(ctx)
		if !rep.OK {
			return rep, errors.New("обнаружены проблемы при диагностике профиля")
		}
		return rep, nil

	default:
		return nil, fmt.Errorf("неизвестная команда %q", id)
	}
}
