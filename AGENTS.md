# LLMS — правила для агентов

> **ВАЖНО: ЭТО ПУБЛИЧНЫЙ РЕПОЗИТОРИЙ (`Public` на GitHub)!**
> Репозиторий `https://github.com/TsuranKirill/llms` сделан публичным для бесплатных безлимитных сборок GitHub Actions (`image.yml` и `test.yml`). Всё, что попадает в Git (код, конфиги, тесты, бенчмарки, документация, сообщения коммитов), **видно всему интернету**.
>
> **Категорически запрещено коммитить, пушить или писать в файлах репозитория и коммитах:**
> - любые API-ключи, токены, куки, пароли, приватные SSH-ключи и файлы состояния (`vast\`, `quickpod\`, `*.config.json`, `*.state.json`, `*.ssh_key.pem`, `llms.control.json`, `llms.router.key`, `logs\`);
> - UUID личных шаблонов, приватные IP/адреса, личные email/логины и локальные пути с именем пользователя (`C:\Users\<user>\...`);
> - любые секретные значения из переменных окружения, переписки или вывода команд.
>
> **Перед каждым `git commit` и `git push` обязательно** проверить `git status --short` и `git diff --cached`, чтобы ни один секрет, ключ или личный файл не попал в публичную историю.

Единый Go-проект (`https://github.com/TsuranKirill/llms`) для аренды GPU в облаках **Vast.ai** и **QuickPod**, запуска выбранной модели на официальном движке **Strata v0.2.47 (`0.1.99`)** с мониторингом (Prometheus/Loki/Alloy/Grafana) и пробросом OpenAI-совместимого API для ZCode.

Управление идёт через два лёгких Go-бинарника без Win32 GUI (`lxn/walk` удалён):
- **`llmsd.exe`** (`cmd/llmsd`) — фоновый демон со встроенной через `go:embed` светлой веб-панелью на порту **`http://127.0.0.1:18010`** (SSE-стриминг, CSRF/Origin/Host защита, автозапуск через Планировщик Windows) и встроенным лёгким OpenAI-роутером для ZCode на порту **`http://127.0.0.1:18011/v1`** (`internal/router`, маршрутизация по полю `model`, least-inflight балансировка и KV-кэш липкость).
- **`llms-cli.exe`** (`cmd/llms-cli`) — единая консольная утилита для агентов и терминала с 1:1 паритетом команд и автоматическим подключением к `llmsd.exe` через `llms.control.json`.

## Структура

```
LLMS\                         единый ПУБЛИЧНЫЙ репозиторий github.com/TsuranKirill/llms (Public — без секретов!)
  AGENTS.md, CLAUDE.md        правила (держать байт-в-байт синхронными)
  README.md                   документация
  go.mod, go.sum              module github.com/TsuranKirill/llms (только x/crypto и x/sys)
  cmd\
    llmsd\                    фоновый веб-демон (http://127.0.0.1:18010)
    llms-cli\                 единый консольный CLI (Vast + QuickPod)
    llmd\                     управляющий демон внутри GPU-контейнера
  internal\
    app\                      ядро: CloudSpec, Provider (vast.go, quickpod.go), Fleet, Hub, прогресс запуска, SSH-туннели, ZCode sync, команды, doctor
    router\                   встроенный OpenAI-роутер (127.0.0.1:18011/v1) с маршрутизацией по model, least-inflight и KV-кэш липкостью
    web\                      HTTP/SSE API, CSRF-защита и встроенный светлый SPA (static/*)
    cli\                      единый CLI (daemon.go + run.go)
    profiles\                 каталог моделей
  image\                      multi-stage Dockerfile (Niko1221/Strata v0.2.47), qwen4-gsq-dflash2.json, mistral5-nano-ultra.json, muse-glimmer-1.5-30b.json, deepseek-v4.1-flash-1214.json, monitoring\
  scripts\                    start-llms.bat/.ps1, stop-llms.bat/.ps1, status-llms.bat/.ps1, start-hidden.vbs, install-autostart.ps1
  benchmarks\                 зафиксированные замеры GPU
  llmsd.exe, llms-cli.exe     собранные локальные бинарники (в .gitignore)
  vast\                       секретный профиль Vast (в .gitignore): vast.config.json, vast.state.json, vast.ssh_key.pem, logs\
  quickpod\                   секретный профиль QuickPod (в .gitignore): quickpod.config.json, quickpod.state.json, quickpod.ssh_key.pem, logs\
```

Старые репозитории `TsuranKirill/vast-llm` и `TsuranKirill/quickpod-llm` оставлены как legacy/deprecated.

## Где что лежит

| Что | Где |
|---|---|
| Веб-панель (localhost only) | `http://127.0.0.1:18010` (`llmsd.exe`, автозапуск `LLMSWebPanel`, также `http://localhost/llm`) |
| Единый OpenAI-роутер ZCode | `http://127.0.0.1:18011/v1` (`internal\router\router.go`, ключ в `llms.router.key` в `.gitignore`) |
| Настройки и ключ Vast | `vast\vast.config.json` (секрет, в `.gitignore`) |
| Настройки, ключ QuickPod и UUID шаблона | `quickpod\quickpod.config.json` (секрет, в `.gitignore`) |
| Шаблон QuickPod | console.quickpod.io -> Templates; образ `ghcr.io/tsurankirill/llms:latest`, mode docker, `-p 22:22` |
| Образ контейнера | `ghcr.io/tsurankirill/llms:latest`, собирается из `main` workflow `image.yml` (multi-stage `ubuntu:24.04`, официальный `Niko1221/Strata v0.2.47`) |
| Профили моделей и пороги железа | `internal\profiles\profiles.go`, `image\qwen4-gsq-dflash2.json`, `image\mistral5-nano-ultra.json`, `image\muse-glimmer-1.5-30b.json`, `image\deepseek-v4.1-flash-1214.json` (`Qwen4` и `Muse Glimmer 1.5`: ≥30 ГБ RAM / ≥90 ГБ диск Vast; `Mistral 5 Nano`: ≥60 ГБ RAM / ≥100 ГБ диск Vast; `DeepSeek-V4.1-Flash-1214`: ≥120 ГБ RAM / ≥280 ГБ диск / ≥1000 Мбит/с сеть / ≥1500 МБ/с NVMe на Vast) |
| Движок и сборка образа | `image\Dockerfile`, `cmd\llmd\main.go` |
| Мониторинг (Prometheus/Loki/Alloy/Grafana) | `cmd\llmd\exporter.go`, `cmd\llmd\dashboards.go`, `cmd\llmd\testdata\strata-metrics*.json`, `image\monitoring\` |
| Декларация облаков и провайдеров | `internal\app\cloud.go` (`CloudSpec`), `internal\app\provider.go` (`Provider`), `internal\app\hub.go` (`Hub`) |
| Веб-сервер и встроенный SPA | `internal\web\server.go`, `internal\web\static\*` |
| Единый реестр команд (Web <-> CLI) | `internal\app\commands.go` (`Commands`, `ExecuteCommand`) |
| Мост Daemon <-> CLI | `llms.control.json` (`internal\app\hub.go`) и `internal\cli\daemon.go` |
| Настройки ZCode | `%USERPROFILE%\.zcode\v2\provider_config.json` (копии: `provider_config.before-*.json`) |
| Порты (Web UI / Роутер / внутренние слоты) | Web UI `18010`; Роутер ZCode `18011` (единый провайдер `llms`); внутренние туннели Vast `8080/8082+`, QuickPod `8081/8083+`; Grafana `3001/3003+` и `3002/3004+` |
| Основные модели в ZCode | `qwen4-gsq-rco-iq3xxs-uncensored`, `mistral5-nano-95b-ultra`, `muse-glimmer-1.5-30b-uncensored`, `deepseek-v4.1-flash-1214-uncensored` (все без цензуры, с `supportsImage: true`, контекст `262144`, максимальное размышление зафиксировано в `strata.json` без ползунка в ZCode) |

## Работа с CLI (`llms-cli.exe`)

Если запущен `llmsd.exe`, CLI и любые локальные клиенты общаются с ним по `http://127.0.0.1:18010/api/v1/*` напрямую без авторизации на loopback (с защитой от кросс-сайтовых запросов по `Host`/`Origin`/`Sec-Fetch-Site`), поэтому веб-панель, SSH-туннели, API и CLI всегда синхронны.

- `.\llms-cli.exe start [--open]` / `stop [--force]` / `open` / `health [--json]` — управление веб-демоном.
- `.\llms-cli.exe status [--cloud vast|quickpod|all] [--json]` — сводка по облакам, машинам, роутеру, балансам и курсу ЦБ.
- `.\llms-cli.exe router [--json]` — статус единого роутера `127.0.0.1:18011/v1`, активные модели, `inflight` и счётчики запросов по машинам.
- `.\llms-cli.exe zcode sync [--json]` — синхронизация единого провайдера `llms` в ZCode (при закрытом ZCode, с резервной копией).
- `.\llms-cli.exe offers [--cloud all|vast|quickpod] [--model <id>] [--gpu "RTX 3090"] [--rejected] [--json]` — живые GPU-предложения в ₽/ч.
- `.\llms-cli.exe doctor [--cloud all|vast|quickpod] [--json]` — read-only проверка ключей, ЦБ, балансов, GHCR `:latest`, портов и ZCode.
- `.\llms-cli.exe logs [--cloud all|vast|quickpod] [--tail 80]` — чтение локального журнала.
- `.\llms-cli.exe remote-logs --cloud <vast|quickpod> [--instance <id>] [--tail 80]` и `.\llms-cli.exe ssh --cloud <vast|quickpod> "<команда>"` — диагностика внутри контейнера.
- `.\llms-cli.exe config --cloud <vast|quickpod> [get | set <ключ> <значение>]` и `unblock --cloud <vast|quickpod> [<id> | --all]` — настройки и снятие блокировок.
- `.\llms-cli.exe up --cloud <vast|quickpod> (<offer_id> | --cheapest) [--model <id>] [--gpu <модель>] [--wait]` — платная аренда (только с разрешения пользователя!).
- `.\llms-cli.exe down --cloud <vast|quickpod> [--instance <id> | --all]` — удаление машин с проверкой остановки оплаты через API.
- `.\llms-cli.exe commands [--cloud all|vast|quickpod] [--json]` и `run --cloud <vast|quickpod> --cmd <id> [--params <json>]` — единый реестр команд.

## Обязательный чек-лист при любых доработках

1. **Мониторинг (`cmd/llmd/exporter.go`, `cmd/llmd/dashboards.go`, `image/monitoring/*`)**: сверять `GET /metrics` и `engine.log` целевой версии Strata, обновлять фикстуры `strata-metrics-*.json` и проверять `TestDashboardMetricsContract`.
2. **Обратная совместимость**: не ломать действующие профили (`qwen4-gsq-rco-iq3xxs-uncensored`, `mistral5-nano-95b-ultra`, `muse-glimmer-1.5-30b-uncensored`, `deepseek-v4.1-flash-1214-uncensored`), формат `*.config.json` / `*.state.json`, тег образа `ghcr.io/tsurankirill/llms:latest` и шаблон QuickPod.
3. **Покрытие тестами**: перед коммитом обязательно прогонять `gofmt -l .`, `go vet ./...`, `GOOS=linux go vet ./cmd/llmd` и `go test -count=1 ./...` (включая `internal/web`, `internal/app`, `internal/cli`, `cmd/llmd`).
4. **Паритет Web <-> CLI и пересборка бинарников**: каждое действие в веб-панели имеет соответствие в `/api/v1/*` и `llms-cli.exe`; при пересборке обновлять оба бинарника (`llmsd.exe`, `llms-cli.exe`) при остановленном демоне и нуле арендованных машин.
5. **Синхронизация документации**: держать `AGENTS.md` и `CLAUDE.md` байт-в-байт синхронными.

## Правила безопасности и эксплуатации

- Все изменения фиксируются через `git-workflow`. Push, PR, merge, релиз — только с разрешения пользователя.
- `vast\`, `quickpod\`, `*.config.json`, `*.state.json`, `*.ssh_key.pem`, `llms.control.json`, `llms.router.key` — данные пользователя: не удалять, не перезаписывать, не коммитить; ключи никогда не выводить в логи, API, чат или коммиты.
- Перед заменой `llmsd.exe` / `llms-cli.exe`: остановить `llmsd.exe` и убедиться, что арендованных машин нет.
- Аренда машины — это деньги. Тестовые аренды — только по явной просьбе пользователя, после теста удалить машины и проверить через API, что ничего не осталось.
- Настройки ZCode — правка только с резервной копией рядом и при закрытом ZCode.
- Цены пользователю — в рублях по курсу ЦБ.
