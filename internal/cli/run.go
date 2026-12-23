// Package cli implements llms-cli.exe: unified multi-cloud control through the running
// llmsd web daemon (daemon.go) plus direct offline single-cloud commands (run.go).
package cli

import (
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

// Run executes an offline single-cloud CLI command when llmsd is not running.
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

	if sub == "select" || sub == "reconnect" || sub == "refresh" || slices.Contains(subArgs, "--instance") || (sub == "down" && slices.Contains(subArgs, "--all")) {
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
	case "version", "--version", "-v":
		fmt.Fprintf(stdout, "llms-cli %s\n", version)
		return 0
	default:
		fmt.Fprintf(stderr, "неизвестная команда %q. Запустите llms-cli --help для справки.\n", sub)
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
		if cwd, err := os.Getwd(); err == nil {
			for _, candidate := range []string{cwd, filepath.Join(cwd, string(cloud)), filepath.Dir(cwd)} {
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
	fmt.Fprintf(w, `llms-cli %s — автономный режим для облака %s

ИСПОЛЬЗОВАНИЕ:
  llms-cli --cloud %s status [--json]
  llms-cli --cloud %s offers [--gpu <модель>] [--model <id>] [--limit <N>] [--rejected] [--json]
  llms-cli --cloud %s up (<id_предложения> | --cheapest) [--gpu <модель>] [--model <id>] [--additional] [--wait] [--json]
      Модели: %s
  llms-cli --cloud %s down [--instance <id> | --all] [--reason <причина>] [--json]
  llms-cli --cloud %s ssh "<команда>" [--instance <id>] [--json]
  llms-cli --cloud %s remote-logs [--instance <id>] [--tail <N>] [--json]
  llms-cli --cloud %s logs [--tail <N>] [--json]
  llms-cli --cloud %s config [get | set <ключ> <значение>] [--json]
  llms-cli --cloud %s unblock [<id_хоста> | --all] [--json]
  llms-cli --cloud %s doctor [--json]
  llms-cli --cloud %s commands [--filter <текст>] [--json]
  llms-cli --cloud %s run --cmd <id> [--params <json>] [--json]
`, version, cloud.Title(),
		string(cloud),
		string(cloud),
		string(cloud), strings.Join(profiles.IDs(), ", "),
		string(cloud),
		string(cloud),
		string(cloud),
		string(cloud),
		string(cloud),
		string(cloud),
		string(cloud),
		string(cloud),
		string(cloud))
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
	core := app.NewPanel(dir, cloud)
	rep := core.StatusReport(ctx, false, 0)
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
	fmt.Fprintf(w, "Облако:      %s (%s)\n", rep.Cloud, rep.Profile)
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
			diskCol := fmt.Sprintf("%4.0f Г", o.FreeDisk)
			if o.DiskBW > 0 {
				diskCol = fmt.Sprintf("%4.0f Г/%.0f", o.FreeDisk, o.DiskBW)
			}
			fmt.Fprintf(stdout, "%-10s %-8d %-14s %5.1f ГБ %4.0f %-3s %5d %6s %5.0f М %-11s %-10s %-10s %s · %s\n",
				o.ID, o.Machine, o.GPU, o.VRAMGiB, o.RAM, ramUnit, o.Threads, cuda, o.Inet, diskCol, price, dl, cmp.Or(o.Geo, "н/д"), o.CPU)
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

	core := app.NewPanel(dir, cloud)
	_, _ = core.EnsureLoaded()
	hasExisting := len(core.View().Machines) > 0
	if !hasExisting && !opts.Additional && opts.OfferID == "" && !opts.Cheapest {
		if core.RefreshServers(ctx) == nil {
			hasExisting = slices.ContainsFunc(core.Servers(), func(r app.ServerInfo) bool { return r.ID != "" })
		}
	}
	if (!hasExisting || opts.Additional) && opts.OfferID == "" && !opts.Cheapest {
		fmt.Fprintf(stderr, "ошибка: укажите ID предложения (llms-cli up --cloud %s <id>) или --cheapest, чтобы подтвердить платную аренду\n", string(cloud))
		return 2
	}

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
			i++
		case strings.HasPrefix(args[i], "--reason="):
		default:
			fmt.Fprintf(stderr, "неизвестный аргумент для down: %s\n", args[i])
			return 2
		}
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

	core := app.NewPanel(dir, cloud)
	cmds := core.Commands(false)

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
		fmt.Fprintf(stderr, "укажите хотя бы одну команду: llms-cli run --cloud %s --cmd <id> [--params '{...}']\n", string(cloud))
		return 2
	}

	core := app.NewPanel(dir, cloud)
	var results []app.CommandResult
	exitCode := 0
	for _, call := range calls {
		val, err := core.ExecuteCommand(ctx, false, 0, call.Command, call.Params)
		errStr := ""
		if err != nil {
			errStr = err.Error()
		}
		res := app.CommandResult{
			Command: call.Command,
			OK:      err == nil,
			Result:  val,
			Error:   errStr,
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

	_ = writeJSONOut(stdout, results[0])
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
		fmt.Fprintf(stderr, "укажите команду для выполнения по SSH: llms-cli ssh --cloud %s \"<команда>\"\n", string(cloud))
		return 2
	}

	core := app.NewPanel(dir, cloud)
	out, err := core.ExecSSH(ctx, command)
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

	core := app.NewPanel(dir, cloud)
	out, err := core.ExecSSH(ctx, script)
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
	core := app.NewPanel(dir, cloud)
	switch mode {
	case "get":
		if len(pos) > 1 {
			fmt.Fprintln(stderr, "использование: config [get] [--json]")
			return 2
		}
		rep := core.ConfigReport()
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
		rep, err := core.SetConfigField(pos[1], pos[2])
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
	params := map[string]any{"machine_id": machineID}
	result, err := app.NewPanel(dir, cloud).ExecuteCommand(context.Background(), false, os.Getpid(), "hosts.unblock", params)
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

func serverCommand(ctx context.Context, dir string, cloud app.Cloud, sub string, args []string, out, errOut io.Writer) int {
	ids := map[string]string{
		"select":      "servers.select",
		"refresh":     "servers.refresh",
		"reconnect":   "servers.reconnect",
		"down":        "cloud.down",
		"logs":        "logs.tail",
		"remote-logs": "remote.logs",
		"ssh":         "remote.ssh",
		"grafana":     "open.grafana",
		"copy-url":    "clipboard.copyUrl",
		"copy-model":  "clipboard.copyModel",
	}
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
	c := app.NewPanel(dir, cloud)
	result, err := c.ExecuteCommand(ctx, false, os.Getpid(), id, p)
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
