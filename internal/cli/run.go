// Package cli implements the command-line companion (<cloud>-cli.exe) for inspecting,
// debugging, configuring, and controlling the cloud GPU runner alongside the GUI (<cloud>.exe).
// Every action in the GUI has a 1-to-1 command in the registry (`commands`, `run --cmd`) and CLI.
package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TsuranKirill/llms/internal/app"
	"github.com/TsuranKirill/llms/internal/profiles"
)

// Run executes the CLI command for the given cloud profile and returns an exit code.
func Run(cloud app.Cloud, version string, args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dir, rest, err := parseGlobalDir(cloud, args)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка: %v\n", err)
		return 2
	}
	if len(rest) == 0 || isHelp(rest[0]) {
		printUsage(stdout, cloud, version)
		return 0
	}

	sub := rest[0]
	subArgs := rest[1:]
	if len(subArgs) > 0 && isHelp(subArgs[0]) && sub != "ssh" {
		printUsage(stdout, cloud, version)
		return 0
	}

	if sub == "select" || sub == "reconnect" || sub == "refresh" || slices.Contains(subArgs, "--instance") || sub == "down" && slices.Contains(subArgs, "--all") {
		return serverCommand(ctx, dir, cloud, sub, subArgs, stdout, stderr)
	}
	switch sub {
	case "status":
		return cmdStatus(ctx, dir, cloud, subArgs, stdout, stderr)
	case "offers":
		return cmdOffers(ctx, dir, cloud, subArgs, stdout, stderr)
	case "up":
		return cmdUp(ctx, dir, cloud, subArgs, stdout, stderr)
	case "down":
		return cmdDown(ctx, dir, cloud, subArgs, stdout, stderr)
	case "open", "show", "gui":
		return cmdOpen(ctx, dir, cloud, subArgs, stdout, stderr)
	case "hide":
		return cmdHide(ctx, dir, cloud, subArgs, stdout, stderr)
	case "quit", "close", "exit":
		return cmdQuit(ctx, dir, cloud, subArgs, stdout, stderr)
	case "grafana":
		return cmdGrafana(ctx, dir, cloud, subArgs, stdout, stderr)
	case "open-dir":
		return cmdOpenFolder(ctx, dir, cloud, "open.dir", subArgs, stdout, stderr)
	case "open-logs":
		return cmdOpenFolder(ctx, dir, cloud, "open.logs", subArgs, stdout, stderr)
	case "copy-url":
		return cmdCopy(ctx, dir, cloud, "clipboard.copyUrl", subArgs, stdout, stderr)
	case "copy-model":
		return cmdCopy(ctx, dir, cloud, "clipboard.copyModel", subArgs, stdout, stderr)
	case "rate":
		return cmdRate(ctx, dir, cloud, subArgs, stdout, stderr)
	case "tick":
		return cmdTick(ctx, dir, cloud, subArgs, stdout, stderr)
	case "startup":
		return cmdStartup(ctx, dir, cloud, subArgs, stdout, stderr)
	case "ssh":
		return cmdSSH(ctx, dir, cloud, subArgs, stdout, stderr)
	case "remote-logs":
		return cmdRemoteLogs(ctx, dir, cloud, subArgs, stdout, stderr)
	case "logs":
		return cmdLogs(dir, cloud, subArgs, stdout, stderr)
	case "config":
		return cmdConfig(ctx, dir, cloud, subArgs, stdout, stderr)
	case "unblock":
		return cmdUnblock(dir, cloud, subArgs, stdout, stderr)
	case "doctor":
		return cmdDoctor(ctx, dir, cloud, subArgs, stdout, stderr)
	case "commands":
		return cmdCommands(ctx, dir, cloud, subArgs, stdout, stderr)
	case "run":
		return cmdRun(ctx, dir, cloud, subArgs, stdout, stderr)
	case "serve":
		return cmdServe(ctx, dir, cloud, subArgs, stdout, stderr)
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "%s-cli %s\n", string(cloud), version)
		return 0
	default:
		fmt.Fprintf(stderr, "неизвестная команда %q. Запустите %s-cli --help для справки.\n", sub, string(cloud))
		return 2
	}
}

func isHelp(arg string) bool {
	return arg == "-h" || arg == "--help" || arg == "help"
}

func parseGlobalDir(cloud app.Cloud, args []string) (string, []string, error) {
	var dir string
	var rest []string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--dir":
			if i+1 >= len(args) {
				return "", nil, errors.New("флаг --dir требует путь к папке профиля")
			}
			dir = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--dir="):
			dir = strings.TrimPrefix(args[i], "--dir=")
		default:
			rest = append(rest, args[i])
		}
	}
	if dir != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", nil, err
		}
		return abs, rest, nil
	}
	return resolveDefaultDir(cloud), rest, nil
}

func resolveDefaultDir(cloud app.Cloud) string {
	cfgName := string(cloud) + ".config.json"
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		if _, err := os.Stat(filepath.Join(exeDir, cfgName)); err == nil {
			return exeDir
		}
		if _, err := os.Stat(filepath.Join(exeDir, string(cloud)+".exe")); err == nil {
			return exeDir
		}
		if cwd, err := os.Getwd(); err == nil {
			for _, candidate := range []string{cwd, filepath.Dir(cwd)} {
				if _, err := os.Stat(filepath.Join(candidate, cfgName)); err == nil {
					return candidate
				}
			}
		}
		return exeDir
	}
	cwd, _ := os.Getwd()
	return cwd
}

func printUsage(w io.Writer, cloud app.Cloud, version string) {
	bin := string(cloud) + "-cli"
	gui := string(cloud) + ".exe"
	fmt.Fprintf(w, `%s: консольное управление %s (%s) — 1:1 паритет всех действий с %s

ИСПОЛЬЗОВАНИЕ:
  %s status [--json]
      Показать текущую фазу, статус туннеля и локального API (/v1/models), арендованные
      машины, расход и баланс в рублях по курсу ЦБ РФ. Если запущен %s, данные
      берутся из живого окна по локальному мосту управления.

  %s offers [--gpu <модель>] [--model <id>] [--limit <N>] [--rejected] [--json]
      Обновить курс ЦБ, баланс и список предложений %s, отфильтровать по жёстким
      требованиям и вывести таблицу с ценами в рублях (₽/ч и стоимость подъёма).
      --gpu <модель>   фильтр по видеокарте (например, "RTX 3090" или "RTX 4090")
      --model <id>     пересчитать цену загрузки и показать замер для выбранной модели
      --limit <N>      максимум строк (по умолчанию 15; 0 — все)
      --rejected       также вывести отсеянные предложения с точной причиной отказа

  %s up [<id_предложения> | --cheapest | --dialog] [--gpu <модель>] [--model <id>] [--additional] [--wait] [--foreground] [--json]
      Арендовать машину (или переподключиться к уже арендованной) и поднять модель.
      Если %s не запущен, автоматически запускает "%s --tray" в фоне, чтобы
      SSH-туннель (API и Grafana) продолжал работать после завершения команды CLI.
      <id_предложения> арендовать конкретное предложение из "%s offers"
      --model <id>     %s
      --cheapest       арендовать самое дешёвое подходящее предложение
      --dialog         открыть диалог выбора машины прямо в окне GUI
      --gpu <модель>   ограничить выбор указанной моделью GPU (при --cheapest)
      --wait           ждать полной готовности модели (ready) с выводом прогресса

  %s down [--instance <id> | --all] [--reason <причина>] [--json]
      Удалить выбранную машину в %s и дождаться подтверждения API. При одной аренде ID можно опустить.
      --all удаляет все машины этой панели.

  %s open [--tray] [--json]   (алиасы: show, gui)
      Открыть или развернуть окно GUI на передний план. Если %s не запущен — запускает его.
  %s hide [--json]
      Свернуть окно GUI в системный трей.
  %s quit [--json]            (алиасы: close, exit)
      Корректно закрыть окно и завершить процесс GUI.

  %s copy-url [--json]        Скопировать URL API (http://127.0.0.1:<порт>/v1) в буфер обмена.
  %s copy-model [--json]      Скопировать имя текущей модели в буфер обмена.
  %s grafana [--url-only]     Открыть дашборд метрик Grafana в браузере (или вывести URL).
  %s open-dir [--json]        Открыть папку программы в Проводнике Windows.
  %s open-logs [--json]       Открыть папку логов logs\ в Проводнике Windows.
  %s rate [--json]            Запросить свежий курс доллара ЦБ РФ.
  %s tick [--json]            Выполнить фоновую проверку (баланс, курс ЦБ, сверка, туннель).
  %s startup [--json]         Выполнить стартовую сверку машин облака с state.json.

  %s ssh "<команда>" [--json]
      Выполнить shell-команду внутри арендованного контейнера по SSH.
  %s remote-logs [--instance <id>] [--tail <N>] [--json]
      Собрать по SSH состояние /opt/llm/state, вывод nvidia-smi и последние N строк логов контейнера.
  %s logs [--tail <N>] [--json]
      Вывести последние N строк локального журнала logs\%s-ГГГГ-ММ-ДД.log.

  %s config [get | set <ключ> <значение>] [--json]
      Показать или изменить настройки в %s.config.json (API-ключ всегда скрыт).
      Ключи: local_port, grafana_port, autostart, log_retention_days, debug_log, quickpod_template_uuid.
  %s unblock [<id_хоста> | --all] [--json]
      Снять временную или постоянную блокировку хоста в %s.state.json.
  %s doctor [--json]
      Полная read-only диагностика: конфиг, SSH-ключ, ЦБ РФ, баланс, предложения, GHCR :latest, порты и ZCode.

  %s commands [--filter <текст>] [--json]
      Вывести единый реестр всех команд GUI и CLI (id, label, menu, enabled, disabledReason, params).
  %s run --cmd <id> [--params <json>] [--cmd ...] [--json]
      Выполнить одну или несколько команд реестра по ID (через живое окно GUI или автономно).
  %s serve [--stdio]
      Запустить headless-сервер управления (или отвечать на JSON-lines запросы {"id","method","params"} в stdio).

ГЛОБАЛЬНЫЕ ФЛАГИ:
  --dir <путь>   папка с %s.config.json, %s.state.json и %s.ssh_key.pem
  --json         вывод результата в формате JSON
  -h, --help     показать эту справку
`, bin, cloud.Title(), version, gui,
		bin, gui,
		bin, cloud.Name(),
		bin, gui, gui, bin, strings.Join(profiles.IDs(), ", "),
		bin, cloud.Name(),
		bin, gui,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin,
		bin, string(cloud),
		bin, string(cloud),
		bin, string(cloud),
		bin,
		bin,
		bin,
		bin,
		string(cloud), string(cloud), string(cloud))
}

func writeJSONOut(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
	return 0
}

func cmdStatus(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для status: %s\n", a)
			return 2
		}
	}
	var rep app.StatusReport
	if cc := app.ProbeControl(dir, cloud); cc != nil {
		var err error
		rep, err = cc.Status(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка запроса статуса у GUI: %v\n", err)
			return 1
		}
	} else {
		core := app.NewPanel(dir, cloud)
		rep = core.StatusReport(ctx, false, 0)
	}
	if asJSON {
		return writeJSONOut(stdout, rep)
	}
	printStatusHuman(stdout, rep)
	return 0
}

func printStatusHuman(w io.Writer, rep app.StatusReport) {
	for _, s := range rep.Servers {
		fmt.Fprintf(w, "Сервер %d · #%s · %s · %s · %s · API :%d · Grafana :%d\n", s.Number, s.ID, s.Model, s.GPU, app.PhaseTitle(s.Phase), s.API, s.Grafana)
	}

	guiText := "нет (автономный запрос)"
	if rep.GUI {
		guiText = fmt.Sprintf("запущен (PID %d)", rep.PID)
	}
	fmt.Fprintf(w, "Облако:      %s (%s)\n", rep.Cloud, rep.Profile)
	fmt.Fprintf(w, "Процесс GUI: %s\n", guiText)
	fmt.Fprintf(w, "Статус:      [%s] %s — %s\n", rep.Phase, rep.PhaseName, rep.Message)
	apiState := "не отвечает"
	if rep.APIReady {
		apiState = "работает (/v1/models OK)"
	}
	tunState := "закрыт"
	if rep.Tunnel {
		tunState = fmt.Sprintf("открыт (без запросов %d мин)", rep.IdleMin)
	}
	fmt.Fprintf(w, "Туннель SSH: %s\n", tunState)
	fmt.Fprintf(w, "Локальный API: %s (%s)\n", rep.APIURL, apiState)
	fmt.Fprintf(w, "Grafana:     %s\n", rep.GrafanaURL)
	fmt.Fprintf(w, "Модель:      %s\n", rep.Model)

	if len(rep.Machines) == 0 {
		fmt.Fprintf(w, "Машины:      нет арендованных машин\n")
	} else {
		fmt.Fprintf(w, "Машины (%d):\n", len(rep.Machines))
		for _, m := range rep.Machines {
			role := "основная"
			if !m.Main {
				role = "ожидание"
			}
			mins := int(time.Since(m.Created).Minutes())
			price := fmt.Sprintf("$%.3f/ч", m.Dph)
			if rep.Rate > 0 {
				price = fmt.Sprintf("%.1f ₽/ч ($%.3f/ч), потрачено ≈ %.0f ₽", m.Dph*rep.Rate, m.Dph, time.Since(m.Created).Hours()*m.Dph*rep.Rate)
			}
			fmt.Fprintf(w, "  - #%s (%s, хост %d): %s · %s · в работе %d мин · %s\n",
				m.Short(), role, m.Machine, m.GPU, m.Geo, mins, price)
		}
	}

	if rep.CreditUSD != nil {
		checked := ""
		if rep.CreditChecked != nil {
			checked = " · на " + rep.CreditChecked.Local().Format("15:04")
		}
		if rep.CreditRUB != nil {
			fmt.Fprintf(w, "Баланс:      %.0f ₽ ($%.2f)%s\n", *rep.CreditRUB, *rep.CreditUSD, checked)
		} else {
			fmt.Fprintf(w, "Баланс:      $%.2f%s\n", *rep.CreditUSD, checked)
		}
	}
	if rep.CreditError != "" {
		fmt.Fprintf(w, "Баланс не обновлён: %s\n", rep.CreditError)
	}
	if rep.Rate > 0 {
		fmt.Fprintf(w, "Курс ЦБ РФ:  1 $ = %.2f ₽ (от %s)\n", rep.Rate, cmp.Or(rep.RateDate, "дата неизвестна"))
	} else if rep.RateError != "" {
		fmt.Fprintf(w, "Курс ЦБ РФ:  ошибка (%s)\n", rep.RateError)
	}
}

func cmdOffers(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	var gpu, model string
	limit := 15
	limitSet := false
	includeRejected := false
	asJSON := false

	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--nearest":
			includeRejected = true
		case args[i] == "--rejected":
			includeRejected = true
		case args[i] == "--model":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --model требует ID")
				return 2
			}
			i++
			model = args[i]
		case strings.HasPrefix(args[i], "--model="):
			model = strings.TrimPrefix(args[i], "--model=")
		case args[i] == "--gpu":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --gpu требует название видеокарты")
				return 2
			}
			gpu = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--gpu="):
			gpu = strings.TrimPrefix(args[i], "--gpu=")
		case args[i] == "--limit":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --limit требует число")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 0 {
				fmt.Fprintln(stderr, "ошибка: --limit должен быть неотрицательным числом")
				return 2
			}
			limit, limitSet = n, true
			i++
		case strings.HasPrefix(args[i], "--limit="):
			n, err := strconv.Atoi(strings.TrimPrefix(args[i], "--limit="))
			if err != nil || n < 0 {
				fmt.Fprintln(stderr, "ошибка: --limit должен быть неотрицательным числом")
				return 2
			}
			limit, limitSet = n, true
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для offers: %s\n", args[i])
			return 2
		}
	}
	if asJSON && !limitSet {
		limit = 0
	}

	core := app.NewPanel(dir, cloud)
	rep, err := core.OffersReport(ctx, gpu, model, limit, includeRejected)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка получения предложений: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, rep)
	}

	fmt.Fprintf(stdout, "Облако: %s · Курс ЦБ: %.2f ₽/$ (от %s)", rep.Cloud, rep.Rate, cmp.Or(rep.RateDate, "н/д"))
	if model != "" {
		fmt.Fprintf(stdout, " · Модель: %s", model)
	}
	if rep.CreditRUB != nil {
		fmt.Fprintf(stdout, " · Баланс: %.0f ₽", *rep.CreditRUB)
	}
	fmt.Fprintf(stdout, "\nВсего предложений: %d · Подходят: %d · Отсеяно: %d\n\n", rep.TotalRaw, rep.AcceptedCount, rep.RejectedCount)

	if len(rep.Offers) == 0 {
		fmt.Fprintln(stdout, "Подходящих предложений не найдено.")
		if includeRejected {
			for _, near := range rep.Nearest {
				fmt.Fprintln(stdout, near.Description())
			}
		}
	} else {
		ramUnit := cloud.RAMUnit()
		fmt.Fprintf(stdout, "%-10s %-8s %-14s %-8s %-7s %-6s %-6s %-7s %-6s %-10s %-10s %s\n",
			"ID", "Хост", "GPU", "VRAM", "RAM", "Потоки", "CUDA", "Сеть", "Диск", "Цена", "Подъём", "Локация / CPU")
		fmt.Fprintln(stdout, strings.Repeat("-", 115))
		for _, o := range rep.Offers {
			cuda := fmt.Sprintf("%.1f", o.CUDA)
			if o.CUDA <= 0 {
				cuda = "н/д"
			}
			price := fmt.Sprintf("$%.3f/ч", o.DphUSD)
			dl := fmt.Sprintf("+$%.2f", o.DownloadUSD)
			if rep.Rate > 0 {
				price = fmt.Sprintf("%.1f ₽/ч", o.DphRUB)
				dl = fmt.Sprintf("+%.0f ₽", o.DownloadRUB)
			}
			fmt.Fprintf(stdout, "%-10s %-8d %-14s %5.1f ГБ %4.0f %-3s %5d %6s %5.0f М %4.0f Г %-10s %-10s %s · %s\n",
				o.ID, o.Machine, o.GPU, o.VRAMGiB, o.RAM, ramUnit, o.Threads, cuda, o.Inet, o.FreeDisk, price, dl, cmp.Or(o.Geo, "н/д"), o.CPU)
		}
		fmt.Fprintln(stdout)
	}

	if len(rep.Reasons) > 0 {
		fmt.Fprintln(stdout, "Причины отсева (топ):")
		for _, r := range rep.Reasons[:min(8, len(rep.Reasons))] {
			fmt.Fprintf(stdout, "  - %s: %d\n", r.Reason, r.Count)
		}
	}

	if includeRejected && len(rep.Rejected) > 0 {
		fmt.Fprintf(stdout, "\nОтсеянные предложения (показано %d):\n", len(rep.Rejected))
		for _, o := range rep.Rejected {
			cuda := fmt.Sprintf("%.1f", o.CUDA)
			if o.CUDA <= 0 {
				cuda = "0"
			}
			fmt.Fprintf(stdout, "  - ID %-9s хост %-7d %-14s VRAM=%.1fГБ RAM=%.0fГБ CPU=%d(%s) CUDA=%s сеть=%.0f диск=%.0f порты=%d -> %s\n",
				o.ID, o.Machine, o.GPU, o.VRAMGiB, o.RAM, o.Threads, o.CPU, cuda, o.Inet, o.FreeDisk, o.DirectPorts, o.Reason)
		}
	}
	return 0
}

func cmdUp(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	var opts app.UpOptions
	foreground := false
	asJSON := false

	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--additional":
			opts.Additional = true
		case args[i] == "--model":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --model требует ID модели")
				return 2
			}
			i++
			opts.Model = args[i]
			if opts.Model == "" {
				fmt.Fprintln(stderr, "ошибка: пустой ID модели")
				return 2
			}
		case strings.HasPrefix(args[i], "--model="):
			opts.Model = strings.TrimPrefix(args[i], "--model=")
			if opts.Model == "" {
				fmt.Fprintln(stderr, "ошибка: пустой ID модели")
				return 2
			}
		case args[i] == "--cheapest":
			opts.Cheapest = true
		case args[i] == "--wait":
			opts.Wait = true
		case args[i] == "--foreground":
			foreground = true
		case args[i] == "--dialog":
			opts.Dialog = true
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--gpu":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --gpu требует название видеокарты")
				return 2
			}
			opts.GPU = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--gpu="):
			opts.GPU = strings.TrimPrefix(args[i], "--gpu=")
		case strings.HasPrefix(args[i], "-"):
			fmt.Fprintf(stderr, "неизвестный флаг для up: %s\n", args[i])
			return 2
		default:
			if opts.OfferID != "" {
				fmt.Fprintf(stderr, "указано несколько ID предложений: %s и %s\n", opts.OfferID, args[i])
				return 2
			}
			opts.OfferID = args[i]
		}
	}

	// Check if there is already an active machine in state.json; if not, require explicit offer ID, --cheapest, or --dialog.
	core := app.NewPanel(dir, cloud)
	_, _ = core.EnsureLoaded()
	hasExisting := len(core.View().Machines) > 0
	if !hasExisting && !opts.Additional && opts.OfferID == "" && !opts.Cheapest && !opts.Dialog {
		if cc := app.ProbeControl(dir, cloud); cc != nil {
			if status, e := cc.Status(ctx); e == nil {
				hasExisting = len(status.Machines) > 0
			}
		} else if core.RefreshServers(ctx) == nil {
			hasExisting = slices.ContainsFunc(core.Servers(), func(r app.ServerInfo) bool { return r.ID != "" })
		}
	}
	if (!hasExisting || opts.Additional) && opts.OfferID == "" && !opts.Cheapest && !opts.Dialog {
		fmt.Fprintf(stderr, "ошибка: укажите ID предложения (%s-cli up <id>), --cheapest (%s-cli up --cheapest) или --dialog (%s-cli up --dialog), чтобы подтвердить платную аренду\n", string(cloud), string(cloud), string(cloud))
		return 2
	}

	cc := app.ProbeControl(dir, cloud)
	if cc == nil && !foreground {
		var guiArgs []string
		if !opts.Dialog {
			guiArgs = []string{"--tray"}
		}
		if _, err := app.LaunchGUI(dir, cloud, guiArgs...); err == nil {
			cc = app.ProbeControl(dir, cloud)
		}
	}

	if cc != nil {
		if opts.Additional {
			cmds, e := cc.Commands(ctx)
			if e != nil || !slices.ContainsFunc(cmds, func(v app.CommandInfo) bool { return v.ID == "servers.add" }) {
				fmt.Fprintln(stderr, "Для второго сервера нужен обновлённый GUI")
				return 1
			}
		}
		rep, e := cc.Up(ctx, opts)
		if e != nil {
			fmt.Fprintln(stderr, e)
			return 1
		}
		if asJSON {
			return writeJSONOut(stdout, rep)
		}
		printStatusHuman(stdout, rep)
		return 0
	}
	// Headless / foreground mode when GUI binary is not used.
	if !asJSON {
		core.OnLog = func(line string) {
			fmt.Fprintln(stdout, line)
		}
	}
	err := core.UpWith(ctx, opts)
	rep := core.StatusReport(ctx, false, os.Getpid())
	if err != nil {
		if asJSON {
			_ = writeJSONOut(stdout, map[string]any{"status": rep, "error": err.Error()})
		} else {
			fmt.Fprintf(stderr, "ошибка запуска: %v\n", err)
		}
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, rep)
	}
	printStatusHuman(stdout, rep)
	return 0
}

func cmdDown(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	reason := "CLI"
	asJSON := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--reason":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --reason требует текст причины")
				return 2
			}
			reason = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--reason="):
			reason = strings.TrimPrefix(args[i], "--reason=")
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для down: %s\n", args[i])
			return 2
		}
	}

	if cc := app.ProbeControl(dir, cloud); cc != nil {
		if e := requireServerCommands(ctx, cc); e != nil {
			fmt.Fprintln(stderr, e)
			return 1
		}
		rep, err := cc.Down(ctx, reason)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка удаления через GUI: %v\n", err)
			return 1
		}
		if asJSON {
			return writeJSONOut(stdout, rep)
		}
		fmt.Fprintf(stdout, "[%s] %s\n", rep.Phase, rep.Message)
		if rep.Phase == "error" {
			return 1
		}
		return 0
	}

	core := app.NewPanel(dir, cloud)
	if _, err := core.EnsureLoaded(); err != nil {
		fmt.Fprintf(stderr, "ошибка инициализации: %v\n", err)
		return 1
	}
	if !asJSON {
		core.OnLog = func(line string) {
			fmt.Fprintln(stdout, line)
		}
	}
	if err := core.RemoveServer(ctx, "", false); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	v := core.Selected().View()
	if asJSON {
		return writeJSONOut(stdout, core.StatusReport(ctx, false, 0))
	}
	if v.Phase == "error" {
		fmt.Fprintf(stderr, "[%s] %s\n", v.Phase, v.Message)
		return 1
	}
	return 0
}

func cmdOpen(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	inTray := false
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		case "--tray":
			inTray = true
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для open: %s\n", a)
			return 2
		}
	}
	if cc := app.ProbeControl(dir, cloud); cc != nil {
		if inTray {
			if err := cc.Hide(ctx); err != nil {
				fmt.Fprintf(stderr, "ошибка сворачивания окна: %v\n", err)
				return 1
			}
			if asJSON {
				return writeJSONOut(stdout, map[string]any{"ok": true, "hidden": true, "pid": cc.PID()})
			}
			fmt.Fprintf(stdout, "Окно %s свёрнуто в трей (PID %d).\n", cloud.Title(), cc.PID())
			return 0
		}
		if err := cc.Show(ctx); err != nil {
			fmt.Fprintf(stderr, "ошибка разворачивания окна: %v\n", err)
			return 1
		}
		if asJSON {
			return writeJSONOut(stdout, map[string]any{"ok": true, "shown": true, "pid": cc.PID()})
		}
		fmt.Fprintf(stdout, "Окно %s выведено на передний план (PID %d).\n", cloud.Title(), cc.PID())
		return 0
	}
	var launchArgs []string
	if inTray {
		launchArgs = []string{"--tray"}
	}
	pid, err := app.LaunchGUI(dir, cloud, launchArgs...)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка запуска %s.exe: %v\n", string(cloud), err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, map[string]any{"ok": true, "started": true, "pid": pid})
	}
	fmt.Fprintf(stdout, "Запущено окно %s (PID %d).\n", cloud.Title(), pid)
	return 0
}

func cmdHide(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для hide: %s\n", a)
			return 2
		}
	}
	cc := app.ProbeControl(dir, cloud)
	if cc == nil {
		fmt.Fprintf(stderr, "окно %s не запущено\n", cloud.Title())
		return 1
	}
	if err := cc.Hide(ctx); err != nil {
		fmt.Fprintf(stderr, "ошибка сворачивания окна: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, map[string]any{"ok": true, "hidden": true, "pid": cc.PID()})
	}
	fmt.Fprintf(stdout, "Окно %s свёрнуто в трей (PID %d).\n", cloud.Title(), cc.PID())
	return 0
}

func cmdQuit(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для quit: %s\n", a)
			return 2
		}
	}
	cc := app.ProbeControl(dir, cloud)
	if cc == nil {
		if asJSON {
			return writeJSONOut(stdout, map[string]any{"ok": true, "running": false})
		}
		fmt.Fprintf(stdout, "Окно %s уже закрыто.\n", cloud.Title())
		return 0
	}
	pid := cc.PID()
	if err := cc.Close(ctx); err != nil {
		fmt.Fprintf(stderr, "ошибка закрытия окна: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, map[string]any{"ok": true, "closing": true, "pid": pid})
	}
	fmt.Fprintf(stdout, "Запрос на выход отправлен в окно %s (PID %d).\n", cloud.Title(), pid)
	return 0
}

func cmdGrafana(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	urlOnly := false
	for _, a := range args {
		switch a {
		case "--json":
			asJSON = true
		case "--url-only":
			urlOnly = true
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для grafana: %s\n", a)
			return 2
		}
	}
	params := map[string]any{"open_browser": !urlOnly}
	res, err := execUnified(ctx, dir, cloud, "open.grafana", params)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка открытия Grafana: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, res)
	}
	m, _ := res.(map[string]any)
	url := fmt.Sprint(m["url"])
	if urlOnly {
		fmt.Fprintln(stdout, url)
	} else {
		fmt.Fprintf(stdout, "Открыт дашборд Grafana: %s\n", url)
	}
	return 0
}

func cmdOpenFolder(ctx context.Context, dir string, cloud app.Cloud, cmdID string, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент: %s\n", a)
			return 2
		}
	}
	res, err := execUnified(ctx, dir, cloud, cmdID, nil)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка открытия папки: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, res)
	}
	m, _ := res.(map[string]any)
	fmt.Fprintf(stdout, "Открыта папка: %v\n", m["path"])
	return 0
}

func cmdCopy(ctx context.Context, dir string, cloud app.Cloud, cmdID string, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент: %s\n", a)
			return 2
		}
	}
	res, err := execUnified(ctx, dir, cloud, cmdID, nil)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка копирования в буфер обмена: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, res)
	}
	m, _ := res.(map[string]any)
	fmt.Fprintf(stdout, "Скопировано в буфер обмена: %v\n", m["copied"])
	return 0
}

func cmdRate(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для rate: %s\n", a)
			return 2
		}
	}
	res, err := execUnified(ctx, dir, cloud, "rate.refresh", nil)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка получения курса ЦБ РФ: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, res)
	}
	m, _ := res.(map[string]any)
	fmt.Fprintf(stdout, "Курс ЦБ РФ: 1 $ = %v ₽ (от %v)\n", m["usd_rub"], cmp.Or(fmt.Sprint(m["usd_rub_date"]), "н/д"))
	return 0
}

func cmdTick(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для tick: %s\n", a)
			return 2
		}
	}
	res, err := execUnified(ctx, dir, cloud, "cloud.tick", nil)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка выполнения tick: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, res)
	}
	fmt.Fprintf(stdout, "Фоновая проверка %s выполнена.\n", cloud.Name())
	return 0
}

func cmdStartup(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для startup: %s\n", a)
			return 2
		}
	}
	res, err := execUnified(ctx, dir, cloud, "cloud.startup", nil)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка стартовой сверки: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, res)
	}
	fmt.Fprintf(stdout, "Стартовая сверка %s выполнена.\n", cloud.Name())
	return 0
}

func execUnified(ctx context.Context, dir string, cloud app.Cloud, cmdID string, params map[string]any) (any, error) {
	if cc := app.ProbeControl(dir, cloud); cc != nil {
		res, err := cc.Exec(ctx, cmdID, params)
		if err != nil {
			return res.Result, err
		}
		return res.Result, nil
	}
	core := app.NewPanel(dir, cloud)
	return core.ExecuteCommand(ctx, false, 0, cmdID, params)
}

func cmdCommands(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	var filter string
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--filter":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --filter требует текст")
				return 2
			}
			filter = args[i+1]
			i++
		case strings.HasPrefix(args[i], "--filter="):
			filter = strings.TrimPrefix(args[i], "--filter=")
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для commands: %s\n", args[i])
			return 2
		}
	}

	var cmds []app.CommandInfo
	if cc := app.ProbeControl(dir, cloud); cc != nil {
		var err error
		cmds, err = cc.Commands(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "ошибка получения списка команд у GUI: %v\n", err)
			return 1
		}
	} else {
		core := app.NewPanel(dir, cloud)
		cmds = core.Commands(false)
	}

	if filter != "" {
		f := strings.ToLower(strings.TrimSpace(filter))
		var matched []app.CommandInfo
		for _, c := range cmds {
			menuStr := strings.Join(c.Menu, " > ")
			if strings.Contains(strings.ToLower(c.ID), f) ||
				strings.Contains(strings.ToLower(c.Label), f) ||
				strings.Contains(strings.ToLower(menuStr), f) {
				matched = append(matched, c)
			}
		}
		cmds = matched
	}

	if asJSON {
		if cmds == nil {
			cmds = []app.CommandInfo{}
		}
		return writeJSONOut(stdout, cmds)
	}

	for _, c := range cmds {
		menuStr := strings.Join(c.Menu, " > ")
		state := "[доступно]"
		if !c.Enabled {
			reason := "недоступно"
			if c.DisabledReason != nil && *c.DisabledReason != "" {
				reason = *c.DisabledReason
			}
			state = "[" + reason + "]"
		}
		fmt.Fprintf(stdout, "%-22s %-36s %-18s %s\n", c.ID, c.Label, menuStr, state)
	}
	return 0
}

func cmdRun(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	var calls []app.CommandCall
	asJSON := false

	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--cmd":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --cmd требует ID команды")
				return 2
			}
			calls = append(calls, app.CommandCall{Command: args[i+1]})
			i++
		case strings.HasPrefix(args[i], "--cmd="):
			calls = append(calls, app.CommandCall{Command: strings.TrimPrefix(args[i], "--cmd=")})
		case args[i] == "--params":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --params требует JSON-объект")
				return 2
			}
			if len(calls) == 0 {
				fmt.Fprintln(stderr, "ошибка: --params должен идти после --cmd <id>")
				return 2
			}
			var p map[string]any
			if err := json.Unmarshal([]byte(args[i+1]), &p); err != nil {
				fmt.Fprintf(stderr, "ошибка парсинга JSON в --params: %v\n", err)
				return 2
			}
			calls[len(calls)-1].Params = p
			i++
		case strings.HasPrefix(args[i], "--params="):
			if len(calls) == 0 {
				fmt.Fprintln(stderr, "ошибка: --params должен идти после --cmd <id>")
				return 2
			}
			raw := strings.TrimPrefix(args[i], "--params=")
			var p map[string]any
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				fmt.Fprintf(stderr, "ошибка парсинга JSON в --params: %v\n", err)
				return 2
			}
			calls[len(calls)-1].Params = p
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для run: %s\n", args[i])
			return 2
		}
	}

	if len(calls) == 0 {
		fmt.Fprintf(stderr, "укажите хотя бы одну команду: %s-cli run --cmd <id> [--params '{...}']\n", string(cloud))
		return 2
	}

	cc := app.ProbeControl(dir, cloud)
	var core *app.Core
	if cc == nil {
		core = app.NewPanel(dir, cloud)
	}

	var results []app.CommandResult
	exitCode := 0
	for _, call := range calls {
		var res app.CommandResult
		if cc != nil {
			if call.Params["instance"] != nil || call.Params["additional"] != nil || call.Command == "down" || call.Command == "cloud.down" {
				if e := requireServerCommands(ctx, cc); e != nil {
					fmt.Fprintln(stderr, e)
					return 1
				}
			}
			r, err := cc.Exec(ctx, call.Command, call.Params)
			res = r
			if err != nil && res.Error == "" {
				res.Error = err.Error()
			}
		} else {
			val, err := core.ExecuteCommand(ctx, false, 0, call.Command, call.Params)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			res = app.CommandResult{
				Command: call.Command,
				OK:      err == nil,
				Result:  val,
				Error:   errStr,
			}
		}
		results = append(results, res)
		if !res.OK {
			exitCode = 1
			break
		}
	}

	if asJSON || len(results) > 1 {
		if len(results) == 1 {
			_ = writeJSONOut(stdout, results[0])
		} else {
			_ = writeJSONOut(stdout, results)
		}
		return exitCode
	}

	r := results[0]
	_ = writeJSONOut(stdout, r)
	return exitCode
}

func cmdSSH(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	var cmdParts []string
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			cmdParts = append(cmdParts, a)
		}
	}
	command := strings.TrimSpace(strings.Join(cmdParts, " "))
	if command == "" {
		fmt.Fprintf(stderr, "укажите команду для выполнения по SSH: %s-cli ssh \"<команда>\"\n", string(cloud))
		return 2
	}

	var out string
	var err error
	if cc := app.ProbeControl(dir, cloud); cc != nil {
		out, err = cc.ExecSSH(ctx, command)
	} else {
		core := app.NewPanel(dir, cloud)
		out, err = core.ExecSSH(ctx, command)
	}
	if asJSON {
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		_ = writeJSONOut(stdout, map[string]any{"command": command, "output": out, "error": errStr})
		if err != nil {
			return 1
		}
		return 0
	}
	if out != "" {
		fmt.Fprintln(stdout, out)
	}
	if err != nil {
		fmt.Fprintf(stderr, "ошибка SSH: %v\n", err)
		return 1
	}
	return 0
}

func cmdRemoteLogs(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	tail := 40
	asJSON := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--tail":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --tail требует число строк")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 1 {
				fmt.Fprintln(stderr, "ошибка: --tail должен быть положительным числом")
				return 2
			}
			tail = n
			i++
		case strings.HasPrefix(args[i], "--tail="):
			n, err := strconv.Atoi(strings.TrimPrefix(args[i], "--tail="))
			if err != nil || n < 1 {
				fmt.Fprintln(stderr, "ошибка: --tail должен быть положительным числом")
				return 2
			}
			tail = n
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для remote-logs: %s\n", args[i])
			return 2
		}
	}

	script := fmt.Sprintf(
		`echo "=== /opt/llm/state ==="; cat /opt/llm/state 2>/dev/null || echo "(нет файла)"; `+
			`echo ""; echo "=== GPU ==="; nvidia-smi --query-gpu=name,power.limit,memory.used,memory.total,utilization.gpu --format=csv,noheader 2>/dev/null || echo "(nvidia-smi недоступен)"; `+
			`for f in /var/log/llmd-boot.log /var/log/llm/llmd.log /var/log/llm/prepare.log /var/log/llm/strata.log /var/log/llm/engine.log; do `+
			`if [ -f "$f" ]; then echo ""; echo "=== $f (последние %d строк) ==="; tail -n %d "$f"; fi; done`,
		tail, tail,
	)

	var out string
	var err error
	if cc := app.ProbeControl(dir, cloud); cc != nil {
		out, err = cc.ExecSSH(ctx, script)
	} else {
		core := app.NewPanel(dir, cloud)
		out, err = core.ExecSSH(ctx, script)
	}
	if asJSON {
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		_ = writeJSONOut(stdout, map[string]any{"output": out, "error": errStr})
		if err != nil {
			return 1
		}
		return 0
	}
	if out != "" {
		fmt.Fprintln(stdout, out)
	}
	if err != nil {
		fmt.Fprintf(stderr, "ошибка получения логов контейнера: %v\n", err)
		return 1
	}
	return 0
}

func cmdLogs(dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	tail := 50
	asJSON := false
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--json":
			asJSON = true
		case args[i] == "--tail":
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "ошибка: --tail требует число строк")
				return 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil || n < 1 {
				fmt.Fprintln(stderr, "ошибка: --tail должен быть положительным числом")
				return 2
			}
			tail = n
			i++
		case strings.HasPrefix(args[i], "--tail="):
			n, err := strconv.Atoi(strings.TrimPrefix(args[i], "--tail="))
			if err != nil || n < 1 {
				fmt.Fprintln(stderr, "ошибка: --tail должен быть положительным числом")
				return 2
			}
			tail = n
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для logs: %s\n", args[i])
			return 2
		}
	}
	core := app.NewPanel(dir, cloud)
	path, lines, err := core.ReadLogs(tail)
	if err != nil {
		fmt.Fprintf(stderr, "ошибка чтения журнала: %v\n", err)
		return 1
	}
	if asJSON {
		return writeJSONOut(stdout, map[string]any{"path": path, "lines": lines})
	}
	if path == "" {
		fmt.Fprintln(stdout, "Файлы логов ещё не созданы.")
		return 0
	}
	fmt.Fprintf(stdout, "=== %s (последние %d строк) ===\n", path, len(lines))
	for _, l := range lines {
		fmt.Fprintln(stdout, l)
	}
	return 0
}

func cmdConfig(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	var pos []string
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			pos = append(pos, a)
		}
	}
	mode := "get"
	if len(pos) > 0 {
		mode = pos[0]
	}
	switch mode {
	case "get":
		if len(pos) > 1 {
			fmt.Fprintln(stderr, "использование: config [get] [--json]")
			return 2
		}
		var rep app.ConfigReport
		if cc := app.ProbeControl(dir, cloud); cc != nil {
			var err error
			rep, err = cc.GetConfig(ctx)
			if err != nil {
				fmt.Fprintf(stderr, "ошибка чтения конфига: %v\n", err)
				return 1
			}
		} else {
			core := app.NewPanel(dir, cloud)
			rep = core.ConfigReport()
		}
		if asJSON {
			return writeJSONOut(stdout, rep)
		}
		printConfigHuman(stdout, rep)
		return 0

	case "set":
		if len(pos) != 3 {
			fmt.Fprintln(stderr, "использование: config set <ключ> <значение> [--json]")
			return 2
		}
		key, val := pos[1], pos[2]
		var rep app.ConfigReport
		var err error
		if cc := app.ProbeControl(dir, cloud); cc != nil {
			rep, err = cc.SetConfig(ctx, key, val)
		} else {
			core := app.NewPanel(dir, cloud)
			rep, err = core.SetConfigField(key, val)
		}
		if err != nil {
			fmt.Fprintf(stderr, "ошибка сохранения настройки: %v\n", err)
			return 1
		}
		if asJSON {
			return writeJSONOut(stdout, rep)
		}
		printConfigHuman(stdout, rep)
		return 0

	default:
		fmt.Fprintf(stderr, "неизвестная подкоманда config %q (ожидается get или set)\n", mode)
		return 2
	}
}

func printConfigHuman(w io.Writer, rep app.ConfigReport) {
	fmt.Fprintf(w, "Файл:                   %s\n", rep.Path)
	fmt.Fprintf(w, "%-23s %s\n", rep.KeyName+":", rep.KeyStatus)
	if rep.Template != "" || rep.Cloud == "QuickPod" {
		fmt.Fprintf(w, "quickpod_template_uuid: %s\n", cmp.Or(rep.Template, "[не задан]"))
	}
	fmt.Fprintf(w, "local_port:             %d\n", rep.LocalPort)
	fmt.Fprintf(w, "grafana_port:           %d\n", rep.GrafanaPort)
	fmt.Fprintf(w, "usd_rub:                %.2f (от %s)\n", rep.UsdRub, cmp.Or(rep.RateDate, "н/д"))
	fmt.Fprintf(w, "autostart:              %v\n", rep.Autostart)
	fmt.Fprintf(w, "log_retention_days:     %d\n", rep.LogDays)
	fmt.Fprintf(w, "debug_log:              %v\n", rep.Debug)
}

func cmdUnblock(dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	var machineID int64
	asJSON := false
	for _, a := range args {
		switch {
		case a == "--json":
			asJSON = true
		case a == "--all":
			machineID = 0
		default:
			n, err := strconv.ParseInt(a, 10, 64)
			if err != nil || n <= 0 {
				fmt.Fprintf(stderr, "укажите ID хоста или --all: %s\n", a)
				return 2
			}
			machineID = n
		}
	}
	ctx := context.Background()
	var result any
	var err error
	params := map[string]any{"machine_id": machineID}
	if cc := app.ProbeControl(dir, cloud); cc != nil {
		r, e := cc.Exec(ctx, "hosts.unblock", params)
		err = e
		result = r.Result
		if err == nil && !r.OK {
			err = errors.New(r.Error)
		}
	} else {
		result, err = app.NewPanel(dir, cloud).ExecuteCommand(ctx, false, os.Getpid(), "hosts.unblock", params)
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	removed := result.(map[string]any)["removed"]
	if asJSON {
		return writeJSONOut(stdout, map[string]any{"removed": removed})
	}
	fmt.Fprintf(stdout, "Снято блокировок хостов: %v\n", removed)
	return 0
}

func cmdDoctor(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	asJSON := false
	for _, a := range args {
		if a == "--json" {
			asJSON = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для doctor: %s\n", a)
			return 2
		}
	}
	core := app.NewPanel(dir, cloud)
	rep := core.Doctor(ctx)
	if asJSON {
		code := 0
		if !rep.OK {
			code = 1
		}
		_ = writeJSONOut(stdout, rep)
		return code
	}
	fmt.Fprintf(stdout, "Диагностика профиля %s (%s):\n", rep.Cloud, dir)
	for _, ch := range rep.Checks {
		mark := "[OK]  "
		if !ch.OK {
			mark = "[FAIL]"
		}
		fmt.Fprintf(stdout, "  %s %-15s %s\n", mark, ch.Name+":", ch.Detail)
	}
	if !rep.OK {
		fmt.Fprintln(stderr, "\nРезультат: обнаружены проблемы (см. пункты [FAIL]).")
		return 1
	}
	fmt.Fprintln(stdout, "\nРезультат: все проверки пройдены успешно.")
	return 0
}

func cmdServe(ctx context.Context, dir string, cloud app.Cloud, args []string, stdout, stderr io.Writer) int {
	stdioMode := false
	for _, a := range args {
		if a == "--stdio" {
			stdioMode = true
		} else {
			fmt.Fprintf(stderr, "неизвестный аргумент для serve: %s\n", a)
			return 2
		}
	}

	if stdioMode {
		return serveStdio(ctx, dir, cloud, os.Stdin, stdout)
	}

	if cc := app.ProbeControl(dir, cloud); cc != nil {
		fmt.Fprintf(stderr, "процесс %s уже запущен в этой папке (PID %d)\n", cloud.Title(), cc.PID())
		return 1
	}
	core := app.NewPanel(dir, cloud)
	core.OnLog = func(line string) {
		fmt.Fprintln(stdout, line)
	}
	stopControl, err := core.StartControl()
	if err != nil {
		fmt.Fprintf(stderr, "ошибка запуска control-сервера: %v\n", err)
		return 1
	}
	defer stopControl()

	core.Go("startup", core.Startup)
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-ticker.C:
			core.Go("tick", core.Tick)
		}
	}
}

// serveStdio answers JSON-lines RPC requests ({"id":...,"method":...,"params":{...}}) on stdin/stdout,
// bridging to the running GUI control server when active or executing against a headless Core.
func serveStdio(ctx context.Context, dir string, cloud app.Cloud, in io.Reader, out io.Writer) int {
	core := app.NewPanel(dir, cloud)
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	enc := json.NewEncoder(out)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			_ = enc.Encode(map[string]any{"id": nil, "ok": false, "error": err.Error()})
			continue
		}
		method := cmp.Or(req.Method, "status.get")
		if cc := app.ProbeControl(dir, cloud); cc != nil {
			res, err := cc.Exec(ctx, method, req.Params)
			errStr := res.Error
			if err != nil && errStr == "" {
				errStr = err.Error()
			}
			_ = enc.Encode(map[string]any{
				"id":     req.ID,
				"method": method,
				"ok":     err == nil && res.OK,
				"result": res.Result,
				"error":  errStr,
			})
			continue
		}
		val, err := core.ExecuteCommand(ctx, false, 0, method, req.Params)
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		_ = enc.Encode(map[string]any{
			"id":     req.ID,
			"method": method,
			"ok":     err == nil,
			"result": val,
			"error":  errStr,
		})
	}
	return 0
}

func requireServerCommands(ctx context.Context, cc *app.ControlClient) error {
	cmds, err := cc.Commands(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(cmds, func(v app.CommandInfo) bool { return v.ID == "servers.select" }) {
		return errors.New("текущая версия GUI не поддерживает выбор сервера")
	}
	return nil
}

func serverCommand(ctx context.Context, dir string, cloud app.Cloud, sub string, args []string, out, errOut io.Writer) int {
	ids := map[string]string{"select": "servers.select", "refresh": "servers.refresh", "reconnect": "servers.reconnect", "down": "cloud.down", "logs": "logs.tail", "remote-logs": "remote.logs", "ssh": "remote.ssh", "grafana": "open.grafana", "copy-url": "clipboard.copyUrl", "copy-model": "clipboard.copyModel"}
	id, ok := ids[sub]
	if !ok {
		fmt.Fprintln(errOut, "команда не поддерживает --instance")
		return 2
	}
	p := map[string]any{}
	var rest []string
	for i := 0; i < len(args); i++ {
		k := args[i]
		switch k {
		case "--instance", "--tail", "--reason":
			if i+1 == len(args) {
				fmt.Fprintln(errOut, "нет значения", k)
				return 2
			}
			i++
			p[k[2:]] = args[i]
		case "--all":
			p["all"] = true
		case "--json":
		case "--url-only":
			p["open_browser"] = false
		default:
			rest = append(rest, k)
		}
	}
	if sub == "ssh" {
		p["command"] = strings.Join(rest, " ")
	} else if len(rest) > 0 {
		fmt.Fprintln(errOut, "неизвестный параметр", rest[0])
		return 2
	}
	if sub == "down" {
		if p["all"] == true {
			id = "servers.removeAll"
		} else {
			id = "servers.remove"
		}
	}
	var result any
	var err error
	cc := app.ProbeControl(dir, cloud)
	if cc == nil && sub == "reconnect" {
		if _, err = app.LaunchGUI(dir, cloud, "--tray"); err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		if cc = app.ProbeControl(dir, cloud); cc == nil {
			fmt.Fprintln(errOut, "панель не отвечает")
			return 1
		}
	}
	if cc != nil {
		if e := requireServerCommands(ctx, cc); e != nil {
			fmt.Fprintln(errOut, e)
			return 1
		}

		var r app.CommandResult
		r, err = cc.Exec(ctx, id, p)
		if err == nil && !r.OK {
			err = errors.New(r.Error)
		}
		result = r.Result
	} else {
		c := app.NewPanel(dir, cloud)
		result, err = c.ExecuteCommand(ctx, false, os.Getpid(), id, p)
	}
	if err != nil {
		fmt.Fprintln(errOut, err)
		return 1
	}
	if !slices.Contains(args, "--json") {
		if m, ok := result.(map[string]any); ok {
			for _, key := range []string{"output", "url", "copied"} {
				if v, ok := m[key].(string); ok {
					fmt.Fprintln(out, v)
					return 0
				}
			}
			if lines, ok := m["lines"]; ok {
				switch ls := lines.(type) {
				case []string:
					for _, l := range ls {
						fmt.Fprintln(out, l)
					}
					return 0
				case []any:
					for _, l := range ls {
						fmt.Fprintln(out, l)
					}
					return 0
				}
			}
		}
	}
	return writeJSONOut(out, result)
}
