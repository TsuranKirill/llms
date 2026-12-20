package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TsuranKirill/llms/internal/app"
	"github.com/TsuranKirill/llms/internal/router"
)

// DaemonClient communicates with a running llmsd instance via llms.control.json.
type DaemonClient struct {
	info   app.DaemonControlInfo
	client *http.Client
}

func DialDaemon(rootDir string) *DaemonClient {
	info := app.ProbeDaemon(rootDir)
	if info == nil {
		return nil
	}
	return &DaemonClient{
		info:   *info,
		client: &http.Client{Timeout: 10 * time.Minute},
	}
}

func (dc *DaemonClient) Addr() string { return dc.info.Addr }
func (dc *DaemonClient) PID() int     { return dc.info.PID }

func (dc *DaemonClient) Call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+dc.info.Addr+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+dc.info.Token)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := dc.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errObj) == nil && errObj.Error != "" {
			return fmt.Errorf("%s", errObj.Error)
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func defaultUnifiedRoot() string {
	exe, err := os.Executable()
	if err != nil {
		wd, _ := os.Getwd()
		return wd
	}
	dir := filepath.Dir(exe)
	if _, err := os.Stat(filepath.Join(dir, "vast")); err == nil {
		return dir
	}
	if wd, err := os.Getwd(); err == nil {
		if _, err := os.Stat(filepath.Join(wd, "vast")); err == nil {
			return wd
		}
	}
	return dir
}

// RunUnified is the entrypoint for llms-cli.exe supporting both clouds (vast + quickpod)
// and transparent communication with the running llmsd web daemon.
func RunUnified(version string, args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	rootDir := defaultUnifiedRoot()
	cloudFlag := ""
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--dir":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --dir требует путь")
				return 2
			}
			i++
			rootDir = args[i]
		case strings.HasPrefix(args[i], "--dir="):
			rootDir = strings.TrimPrefix(args[i], "--dir=")
		case args[i] == "--cloud" || args[i] == "-c":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --cloud требует vast, quickpod или all")
				return 2
			}
			i++
			cloudFlag = strings.ToLower(strings.TrimSpace(args[i]))
		case strings.HasPrefix(args[i], "--cloud="):
			cloudFlag = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(args[i], "--cloud=")))
		default:
			rest = append(rest, args[i])
		}
	}
	rootDir, _ = filepath.Abs(rootDir)

	if len(rest) == 0 || isHelp(rest[0]) {
		printUnifiedUsage(stdout, version)
		return 0
	}

	sub := rest[0]
	subArgs := rest[1:]
	if len(subArgs) > 0 && isHelp(subArgs[0]) && sub != "ssh" {
		printUnifiedUsage(stdout, version)
		return 0
	}

	asJSON := false
	for _, a := range subArgs {
		if a == "--json" {
			asJSON = true
		}
	}

	switch sub {
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "llms-cli %s\n", version)
		return 0
	case "start":
		return unifiedStart(rootDir, subArgs, asJSON, stdout, stderr)
	case "stop", "shutdown":
		return unifiedStop(ctx, rootDir, subArgs, asJSON, stdout, stderr)
	case "open", "ui", "open-ui":
		return unifiedOpenUI(rootDir, subArgs, asJSON, stdout, stderr)
	case "health":
		return unifiedHealth(ctx, rootDir, asJSON, stdout, stderr)
	}

	// If llmsd daemon is running, route directly through its authenticated HTTP API so UI/CLI/tunnels stay 100% in sync.
	if dc := DialDaemon(rootDir); dc != nil {
		return runViaDaemon(ctx, dc, sub, cloudFlag, subArgs, asJSON, stdout, stderr)
	}

	// Standalone fallback when llmsd is stopped.
	return runStandaloneUnified(ctx, rootDir, version, sub, cloudFlag, subArgs, asJSON, stdout, stderr)
}

func printUnifiedUsage(w io.Writer, version string) {
	fmt.Fprintf(w, `llms-cli %s — единый CLI управления GPU-серверами (Vast.ai и QuickPod)

Использование:
  llms-cli [--dir <папка>] [--cloud vast|quickpod|all] <команда> [опции]

Управление веб-демоном llmsd (%s):
  start [--addr <host:port>] [--open]       запустить фоновый веб-демон llmsd
  stop [--force]                            остановить веб-демон llmsd
  open                                      открыть веб-панель в браузере (запустив llmsd при необходимости)
  health [--json]                           проверить состояние веб-демона

Основные команды (работают через llmsd или автономно):
  status [--json]                           статус облаков, активных серверов, балансов, роутера и курса ЦБ
  router [--json]                           статус единого OpenAI-роутера ZCode и активных моделей
  zcode sync [--json]                       синхронизировать единого провайдера LLMS в ZCode (при закрытом ZCode)
  offers [--model <id>] [--gpu <имя>] [--rejected] [--json]
                                            живые GPU-предложения в ₽/ч (сразу по обоим облакам)
  up --cloud <vast|quickpod> (<offer_id> | --cheapest) [--model <id>] [--gpu <имя>] [--wait] [--json]
                                            платная аренда GPU
  down --cloud <vast|quickpod> [--instance <id> | --all] [--json]
                                            удалить сервер(ы) и подтвердить остановку оплаты
  reconnect --cloud <vast|quickpod> [--instance <id>] [--json]
                                            переподключить SSH-туннель
  refresh [--json]                          принудительно сверить машины с облаком
  rate [--json]                             обновить курс доллара ЦБ РФ
  doctor [--json]                           полная read-only диагностика профилей, GHCR и ZCode
  logs [--tail 80] [--json]                 локальный журнал демона/облака
  remote-logs --cloud <vast|quickpod> [--instance <id>] [--tail 80]
                                            логи внутри арендованного контейнера
  ssh --cloud <vast|quickpod> [--instance <id>] "<команда>"
                                            выполнить команду по SSH внутри контейнера
  config --cloud <vast|quickpod> [get | set <ключ> <значение>] [--json]
                                            просмотр/изменение настроек профиля
  unblock --cloud <vast|quickpod> [<machine_id> | --all] [--json]
                                            снять блокировку хостов
  commands [--filter <текст>] [--json]      реестр всех команд (1:1 паритет с веб-UI)
  run --cloud <vast|quickpod> --cmd <id> [--params <json>] [--json]
                                            выполнить команду реестра по ID
`, version, app.DefaultWebAddr)
}

func unifiedStart(rootDir string, args []string, asJSON bool, stdout, stderr io.Writer) int {
	addr := ""
	open := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--addr" && i+1 < len(args):
			i++
			addr = args[i]
		case strings.HasPrefix(args[i], "--addr="):
			addr = strings.TrimPrefix(args[i], "--addr=")
		case args[i] == "--open":
			open = true
		}
	}
	if live := app.ProbeDaemon(rootDir); live != nil {
		if open {
			_ = app.OpenTarget("http://" + live.Addr)
		}
		if asJSON {
			writeOutJSON(stdout, map[string]any{"ok": true, "already_running": true, "pid": live.PID, "url": "http://" + live.Addr})
		} else {
			fmt.Fprintf(stdout, "llmsd уже запущен (PID %d): http://%s\n", live.PID, live.Addr)
		}
		return 0
	}
	pid, err := app.LaunchDaemon(rootDir, addr)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка запуска llmsd: %v\n", err)
		return 1
	}
	live := app.ProbeDaemon(rootDir)
	urlStr := "http://" + app.DefaultWebAddr
	if live != nil {
		urlStr = "http://" + live.Addr
		pid = live.PID
	} else if addr != "" {
		urlStr = "http://" + addr
	}
	if open {
		_ = app.OpenTarget(urlStr)
	}
	if asJSON {
		writeOutJSON(stdout, map[string]any{"ok": true, "pid": pid, "url": urlStr})
	} else {
		fmt.Fprintf(stdout, "llmsd запущен (PID %d): %s\n", pid, urlStr)
	}
	return 0
}

func unifiedStop(ctx context.Context, rootDir string, args []string, asJSON bool, stdout, stderr io.Writer) int {
	force := false
	for _, a := range args {
		if a == "--force" {
			force = true
		}
	}
	dc := DialDaemon(rootDir)
	if dc == nil {
		if asJSON {
			writeOutJSON(stdout, map[string]any{"ok": true, "stopped": false, "message": "llmsd не запущен"})
		} else {
			fmt.Fprintln(stdout, "llmsd не запущен.")
		}
		return 0
	}
	var res map[string]any
	if err := dc.Call(ctx, http.MethodPost, "/api/v1/shutdown", map[string]bool{"force": force}, &res); err != nil {
		fmt.Fprintf(stderr, "ошибка остановки: %v\n", err)
		return 1
	}
	if asJSON {
		writeOutJSON(stdout, res)
	} else {
		fmt.Fprintf(stdout, "llmsd (PID %d) остановлен.\n", dc.PID())
	}
	return 0
}

func unifiedOpenUI(rootDir string, args []string, asJSON bool, stdout, stderr io.Writer) int {
	live := app.ProbeDaemon(rootDir)
	if live == nil {
		if code := unifiedStart(rootDir, nil, false, io.Discard, stderr); code != 0 {
			return code
		}
		live = app.ProbeDaemon(rootDir)
	}
	urlStr := "http://" + app.DefaultWebAddr
	if live != nil {
		urlStr = "http://" + live.Addr
	}
	urlOnly := false
	for _, a := range args {
		if a == "--url-only" {
			urlOnly = true
		}
	}
	if !urlOnly {
		if err := app.OpenTarget(urlStr); err != nil {
			fmt.Fprintf(stderr, "не удалось открыть браузер (%s): %v\n", urlStr, err)
			return 1
		}
	}
	if asJSON {
		writeOutJSON(stdout, map[string]any{"ok": true, "url": urlStr})
	} else {
		fmt.Fprintln(stdout, urlStr)
	}
	return 0
}

func unifiedHealth(ctx context.Context, rootDir string, asJSON bool, stdout, stderr io.Writer) int {
	dc := DialDaemon(rootDir)
	if dc == nil {
		if asJSON {
			writeOutJSON(stdout, map[string]any{"ok": false, "running": false})
		} else {
			fmt.Fprintln(stdout, "llmsd не запущен.")
		}
		return 1
	}
	var res map[string]any
	if err := dc.Call(ctx, http.MethodGet, "/api/v1/health", nil, &res); err != nil {
		fmt.Fprintf(stderr, "ошибка health: %v\n", err)
		return 1
	}
	if asJSON {
		writeOutJSON(stdout, res)
	} else {
		fmt.Fprintf(stdout, "llmsd работает: http://%s (PID %d, активных машин: %v)\n", dc.Addr(), dc.PID(), res["active_machines"])
	}
	return 0
}

func requireSingleCloud(cloudFlag string) (app.Cloud, error) {
	if cloudFlag == "" || cloudFlag == "all" {
		return "", fmt.Errorf("для этой команды укажите --cloud vast или --cloud quickpod")
	}
	return app.ParseCloud(cloudFlag)
}

func runViaDaemon(ctx context.Context, dc *DaemonClient, sub, cloudFlag string, args []string, asJSON bool, stdout, stderr io.Writer) int {
	switch sub {
	case "status":
		var st app.HubStatus
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/status", nil, &st); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if cloudFlag != "" && cloudFlag != "all" {
			cl, err := app.ParseCloud(cloudFlag)
			if err != nil {
				fmt.Fprintf(stderr, "ошибка: %v\n", err)
				return 2
			}
			rep := st.Clouds[string(cl)]
			if asJSON {
				writeOutJSON(stdout, rep)
			} else {
				printCloudStatusSummary(stdout, rep, st.Addr)
			}
			return 0
		}
		if asJSON {
			writeOutJSON(stdout, st)
			return 0
		}
		printHubStatus(stdout, st)
		return 0

	case "offers":
		model, gpu := "", ""
		rejected := false
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == "--model" && i+1 < len(args):
				i++
				model = args[i]
			case args[i] == "--gpu" && i+1 < len(args):
				i++
				gpu = args[i]
			case args[i] == "--rejected":
				rejected = true
			}
		}
		q := url.Values{}
		if cloudFlag != "" {
			q.Set("cloud", cloudFlag)
		}
		if model != "" {
			q.Set("model", model)
		}
		if gpu != "" {
			q.Set("gpu", gpu)
		}
		if rejected {
			q.Set("rejected", "1")
		}
		var rep app.HubOffers
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/offers?"+q.Encode(), nil, &rep); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, rep)
			return 0
		}
		printHubOffers(stdout, rep)
		return 0

	case "up":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		req := map[string]any{"cloud": string(cl)}
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == "--cheapest":
				req["cheapest"] = true
			case args[i] == "--wait":
				req["wait"] = true
			case args[i] == "--additional":
				req["additional"] = true
			case args[i] == "--model" && i+1 < len(args):
				i++
				req["model"] = args[i]
			case args[i] == "--gpu" && i+1 < len(args):
				i++
				req["gpu"] = args[i]
			case !strings.HasPrefix(args[i], "-"):
				req["offer_id"] = args[i]
			}
		}
		var res map[string]any
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/up", req, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка аренды: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			fmt.Fprintf(stdout, "Запуск аренды в %s принят (отслеживайте в http://%s или llms-cli status)\n", cl.Name(), dc.Addr())
		}
		return 0

	case "down":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		inst := ""
		all := false
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == "--all":
				all = true
			case args[i] == "--instance" && i+1 < len(args):
				i++
				inst = args[i]
			}
		}
		if inst == "" {
			all = true
		}
		var res map[string]any
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/down", map[string]any{"cloud": string(cl), "instance": inst, "all": all}, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка удаления: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			fmt.Fprintf(stdout, "Удаление в %s завершено, оплата остановлена.\n", cl.Name())
		}
		return 0

	case "reconnect":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		inst := ""
		for i := 0; i < len(args); i++ {
			if args[i] == "--instance" && i+1 < len(args) {
				i++
				inst = args[i]
			}
		}
		var res map[string]any
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/reconnect", map[string]any{"cloud": string(cl), "instance": inst}, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			fmt.Fprintf(stdout, "Переподключение в %s запущено.\n", cl.Name())
		}
		return 0

	case "refresh", "tick":
		var res map[string]any
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/refresh", map[string]string{"cloud": cloudFlag}, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			fmt.Fprintln(stdout, "Состояние облаков обновлено.")
		}
		return 0

	case "rate":
		var res struct {
			Status app.HubStatus `json:"status"`
		}
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/rate", map[string]any{}, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, map[string]any{"usd_rub": res.Status.Rate, "date": res.Status.RateDate})
		} else {
			fmt.Fprintf(stdout, "Курс ЦБ РФ: 1 $ = %.2f ₽ (%s)\n", res.Status.Rate, res.Status.RateDate)
		}
		return 0

	case "router":
		var res struct {
			Router       router.Snapshot `json:"router"`
			ZCodePending bool            `json:"zcode_pending"`
			ZCodeError   string          `json:"zcode_error"`
		}
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/router", nil, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			printRouterStatus(stdout, res.Router, res.ZCodePending, res.ZCodeError)
		}
		return 0

	case "zcode":
		var res struct {
			OK      bool `json:"ok"`
			Pending bool `json:"pending"`
			Changed bool `json:"changed"`
		}
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/zcode/sync", map[string]any{}, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка синхронизации ZCode: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else if res.Pending {
			fmt.Fprintln(stdout, "ZCode сейчас открыт. Закройте ZCode - синхронизация выполнится автоматически.")
		} else if res.Changed {
			fmt.Fprintln(stdout, "Настройки ZCode обновлены на единый роутер LLMS (резервная копия сохранена рядом).")
		} else {
			fmt.Fprintln(stdout, "Настройки ZCode уже синхронизированы.")
		}
		return 0

	case "doctor":
		q := url.Values{}
		if cloudFlag != "" {
			q.Set("cloud", cloudFlag)
		}
		var rep app.HubDoctor
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/doctor?"+q.Encode(), nil, &rep); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, rep)
		} else {
			printHubDoctor(stdout, rep)
		}
		if !rep.OK {
			return 1
		}
		return 0

	case "logs":
		tail := 80
		for i := 0; i < len(args); i++ {
			if args[i] == "--tail" && i+1 < len(args) {
				i++
				if n, err := strconv.Atoi(args[i]); err == nil && n > 0 {
					tail = n
				}
			}
		}
		q := url.Values{"tail": {strconv.Itoa(tail)}}
		if cloudFlag != "" {
			q.Set("cloud", cloudFlag)
		}
		var res struct {
			Logs []app.LogEntry `json:"logs"`
		}
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/logs?"+q.Encode(), nil, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			for _, l := range res.Logs {
				fmt.Fprintf(stdout, "%s [%s] %s\n", l.Time, l.Cloud, l.Line)
			}
		}
		return 0

	case "remote-logs":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		inst := ""
		tail := 80
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == "--instance" && i+1 < len(args):
				i++
				inst = args[i]
			case args[i] == "--tail" && i+1 < len(args):
				i++
				if n, err := strconv.Atoi(args[i]); err == nil && n > 0 {
					tail = n
				}
			}
		}
		q := url.Values{"cloud": {string(cl)}, "instance": {inst}, "tail": {strconv.Itoa(tail)}}
		var res struct {
			Output string `json:"output"`
		}
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/remote-logs?"+q.Encode(), nil, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			fmt.Fprintln(stdout, res.Output)
		}
		return 0

	case "ssh":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		inst := ""
		var parts []string
		for i := 0; i < len(args); i++ {
			if args[i] == "--instance" && i+1 < len(args) {
				i++
				inst = args[i]
				continue
			}
			if args[i] == "--json" {
				continue
			}
			parts = append(parts, args[i])
		}
		cmdStr := strings.TrimSpace(strings.Join(parts, " "))
		var res struct {
			Output string `json:"output"`
		}
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/ssh", map[string]string{"cloud": string(cl), "instance": inst, "command": cmdStr}, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка SSH: %v\n", err)
			return 1
		}
		if asJSON {
			writeOutJSON(stdout, res)
		} else {
			fmt.Fprint(stdout, res.Output)
		}
		return 0

	case "config":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		var clean []string
		for _, a := range args {
			if a != "--json" {
				clean = append(clean, a)
			}
		}
		if len(clean) >= 3 && clean[0] == "set" {
			var res map[string]any
			if err := dc.Call(ctx, http.MethodPost, "/api/v1/config", map[string]string{"cloud": string(cl), "key": clean[1], "value": clean[2]}, &res); err != nil {
				fmt.Fprintf(stderr, "ошибка: %v\n", err)
				return 1
			}
			writeOutJSON(stdout, res)
			return 0
		}
		var res map[string]any
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/config?cloud="+string(cl), nil, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		writeOutJSON(stdout, res)
		return 0

	case "unblock":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		req := map[string]any{"cloud": string(cl)}
		for _, a := range args {
			if a == "--all" {
				req["all"] = true
			} else if n, err := strconv.ParseInt(a, 10, 64); err == nil {
				req["machine_id"] = n
			}
		}
		var res map[string]any
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/unblock", req, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		writeOutJSON(stdout, res)
		return 0

	case "commands":
		q := url.Values{}
		if cloudFlag != "" {
			q.Set("cloud", cloudFlag)
		}
		var res any
		if err := dc.Call(ctx, http.MethodGet, "/api/v1/commands?"+q.Encode(), nil, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		writeOutJSON(stdout, res)
		return 0

	case "run":
		cl, err := requireSingleCloud(cloudFlag)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 2
		}
		cmdID := ""
		var params map[string]any
		for i := 0; i < len(args); i++ {
			switch {
			case args[i] == "--cmd" && i+1 < len(args):
				i++
				cmdID = args[i]
			case args[i] == "--params" && i+1 < len(args):
				i++
				_ = json.Unmarshal([]byte(args[i]), &params)
			}
		}
		var res app.CommandResult
		if err := dc.Call(ctx, http.MethodPost, "/api/v1/exec", map[string]any{"cloud": string(cl), "command": cmdID, "params": params}, &res); err != nil {
			fmt.Fprintf(stderr, "ошибка: %v\n", err)
			return 1
		}
		writeOutJSON(stdout, res)
		return 0

	default:
		fmt.Fprintf(stderr, "неизвестная команда %q. Запустите llms-cli --help\n", sub)
		return 2
	}
}

func runStandaloneUnified(ctx context.Context, rootDir, version, sub, cloudFlag string, args []string, asJSON bool, stdout, stderr io.Writer) int {
	if cloudFlag == "" || cloudFlag == "all" {
		if sub == "status" || sub == "doctor" || sub == "offers" || sub == "logs" || sub == "router" || sub == "zcode" {
			hub := app.NewHub(rootDir, version)
			for _, cl := range app.AllClouds() {
				p, _ := hub.Panel(cl)
				_, _ = p.EnsureLoaded()
			}
			switch sub {
			case "router":
				rs := hub.RouterSnapshot()
				if asJSON {
					writeOutJSON(stdout, map[string]any{"router": rs})
				} else {
					printRouterStatus(stdout, rs, false, "")
				}
				return 0
			case "zcode":
				pending, changed, err := hub.SyncZCode()
				if err != nil {
					fmt.Fprintf(stderr, "ошибка синхронизации ZCode: %v\n", err)
					return 1
				}
				if asJSON {
					writeOutJSON(stdout, map[string]any{"ok": true, "pending": pending, "changed": changed})
				} else if pending {
					fmt.Fprintln(stdout, "ZCode сейчас открыт. Закройте ZCode и повторите llms-cli zcode sync.")
				} else if changed {
					fmt.Fprintln(stdout, "Настройки ZCode обновлены на единый роутер LLMS (резервная копия сохранена рядом).")
				} else {
					fmt.Fprintln(stdout, "Настройки ZCode уже синхронизированы.")
				}
				return 0
			case "status":
				st := hub.Status(ctx)
				for _, cl := range app.AllClouds() {
					p, _ := hub.Panel(cl)
					st.Clouds[string(cl)] = p.StatusReport(ctx, false, 0)
				}
				if asJSON {
					writeOutJSON(stdout, st)
				} else {
					printHubStatus(stdout, st)
				}
				return 0
			case "doctor":
				rep := hub.Doctor(ctx, "all")
				if asJSON {
					writeOutJSON(stdout, rep)
				} else {
					printHubDoctor(stdout, rep)
				}
				if !rep.OK {
					return 1
				}
				return 0
			case "offers":
				model, gpu := "", ""
				rejected := false
				for i := 0; i < len(args); i++ {
					switch {
					case args[i] == "--model" && i+1 < len(args):
						i++
						model = args[i]
					case args[i] == "--gpu" && i+1 < len(args):
						i++
						gpu = args[i]
					case args[i] == "--rejected":
						rejected = true
					}
				}
				rep := hub.Offers(ctx, "all", gpu, model, 50, rejected)
				if asJSON {
					writeOutJSON(stdout, rep)
				} else {
					printHubOffers(stdout, rep)
				}
				return 0
			case "logs":
				for _, cl := range app.AllClouds() {
					p, _ := hub.Panel(cl)
					if _, lines, err := p.ReadLogs(40); err == nil {
						for _, line := range lines {
							fmt.Fprintf(stdout, "[%s] %s\n", cl, line)
						}
					}
				}
				return 0
			}
		}
		fmt.Fprintln(stderr, "ошибка: укажите --cloud vast или --cloud quickpod (или запустите llmsd)")
		return 2
	}
	cl, err := app.ParseCloud(cloudFlag)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка: %v\n", err)
		return 2
	}
	profileDir := filepath.Join(rootDir, string(cl))
	fwd := append([]string{"--dir", profileDir, sub}, args...)
	return Run(cl, version, fwd, stdout, stderr)
}

func writeOutJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func printHubDoctor(w io.Writer, rep app.HubDoctor) {
	if len(rep.Global) > 0 {
		fmt.Fprintln(w, "=== Doctor: Роутер и ZCode ===")
		for _, ch := range rep.Global {
			tag := "[OK]  "
			if !ch.OK {
				tag = "[FAIL]"
			}
			fmt.Fprintf(w, "  %s %-15s %s\n", tag, ch.Name+":", ch.Detail)
		}
	}
	for _, cl := range app.AllClouds() {
		if dr, ok := rep.Clouds[string(cl)]; ok {
			fmt.Fprintf(w, "=== Doctor: %s ===\n", dr.Cloud)
			for _, ch := range dr.Checks {
				tag := "[OK]  "
				if !ch.OK {
					tag = "[FAIL]"
				}
				fmt.Fprintf(w, "  %s %-15s %s\n", tag, ch.Name+":", ch.Detail)
			}
		}
	}
}

func printRouterStatus(w io.Writer, rs router.Snapshot, zPending bool, zErr string) {
	state := "остановлен"
	if rs.Running {
		state = "работает"
	}
	fmt.Fprintf(w, "Роутер ZCode: %s (%s)\n", rs.BaseURL, state)
	if rs.Error != "" {
		fmt.Fprintf(w, "Ошибка:       %s\n", rs.Error)
	}
	if zErr != "" {
		fmt.Fprintf(w, "ZCode:        ошибка: %s\n", zErr)
	} else if zPending {
		fmt.Fprintln(w, "ZCode:        ожидается закрытие ZCode для синхронизации")
	} else {
		fmt.Fprintln(w, "ZCode:        провайдер LLMS")
	}
	if len(rs.ActiveModels) == 0 {
		fmt.Fprintln(w, "Модели:       нет готовых серверов")
	} else {
		var parts []string
		for _, m := range rs.ActiveModels {
			parts = append(parts, fmt.Sprintf("%s (%d серв., в работе %d)", m.ID, m.Ready, m.Inflight))
		}
		fmt.Fprintf(w, "Модели:       %s\n", strings.Join(parts, "; "))
	}
	for _, u := range rs.Upstreams {
		st := "booting"
		if u.Ready {
			st = "ready"
		}
		fmt.Fprintf(w, "  %-11s | %-32s | %-12s | %5.1f ₽/ч | %-7s | в работе: %d | всего: %d\n",
			u.Key, u.Model, u.GPU, u.DphRUB, st, u.Inflight, u.RequestsTotal)
	}
}

func printHubStatus(w io.Writer, st app.HubStatus) {
	if st.Addr != "" {
		fmt.Fprintf(w, "Веб-панель:   http://%s (llmsd PID %d, v%s)\n", st.Addr, st.PID, st.Version)
	} else {
		fmt.Fprintln(w, "Веб-панель:   llmsd не запущен (автономная проверка)")
	}
	if st.Router != nil {
		state := "остановлен"
		if st.Router.Running {
			state = "работает"
		}
		fmt.Fprintf(w, "Роутер ZCode: %s (%s, активных моделей: %d)\n", st.Router.BaseURL, state, len(st.Router.ActiveModels))
	}
	if st.Rate > 0 {
		fmt.Fprintf(w, "Курс ЦБ РФ:   1 $ = %.2f ₽ (%s)\n", st.Rate, st.RateDate)
	}
	for _, cl := range st.CloudOrder {
		if rep, ok := st.Clouds[cl]; ok {
			fmt.Fprintln(w)
			printCloudStatusSummary(w, rep, st.Addr)
		}
	}
}

func printCloudStatusSummary(w io.Writer, rep app.StatusReport, _ string) {
	bal := "—"
	if rep.CreditRUB != nil && rep.CreditUSD != nil {
		bal = fmt.Sprintf("%.0f ₽ ($%.2f)", *rep.CreditRUB, *rep.CreditUSD)
	} else if rep.CreditError != "" {
		bal = "ошибка: " + rep.CreditError
	}
	fmt.Fprintf(w, "[%s] Статус: [%s] %s | Баланс: %s | Машин: %d\n", rep.Cloud, rep.Phase, rep.Message, bal, len(rep.Machines))
	for _, s := range rep.Servers {
		if s.ID == "" && s.Phase == "off" {
			continue
		}
		rk := s.RouterKey
		if rk == "" {
			rk = fmt.Sprintf("slot-%d", s.Number)
		}
		statusText := fmt.Sprintf("[%s] %s", s.Phase, s.Message)
		if s.Progress != nil && s.Progress.Step > 0 && s.Phase != "ready" {
			detail := s.Progress.Detail
			if detail != "" {
				detail = " · " + detail
			}
			statusText = fmt.Sprintf("[Шаг %d/%d · %d%%] %s%s", s.Progress.Step, s.Progress.TotalSteps, s.Progress.Percent, s.Progress.Label, detail)
		}
		fmt.Fprintf(w, "  #%d %s | %s | %s | %s | роутер %s | Grafana :%d\n", s.Number, s.ID, s.Model, s.GPU, statusText, rk, s.Grafana)
	}
}

func printHubOffers(w io.Writer, rep app.HubOffers) {
	fmt.Fprintf(w, "Модель: %s | Подходящих: %d (всего %d, отсеяно %d) | Курс: %.2f ₽/$\n",
		rep.Model, rep.AcceptedCount, rep.TotalRaw, rep.RejectedCount, rep.Rate)
	for cl, msg := range rep.Errors {
		fmt.Fprintf(w, "  ! %s: %s\n", cl, msg)
	}
	limit := min(len(rep.Offers), 20)
	for _, o := range rep.Offers[:limit] {
		fmt.Fprintf(w, "  [%-8s] #%-10s %-18s %6.1f ₽/ч | скач ≈ %4.0f ₽ | %3.0f %s RAM | %2dп | %s\n",
			o.CloudName, o.ID, o.GPU, o.DphRUB, o.DownloadRUB, o.RAM, o.RAMUnit, o.Threads, o.Geo)
	}
}
