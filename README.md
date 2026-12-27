# LLMS

Единая веб-панель (`llmsd.exe`), CLI (`llms-cli.exe`) и компактный multi-stage GPU-контейнер (`ghcr.io/tsurankirill/llms:latest`) на Go для аренды GPU в **Vast.ai** и **QuickPod** с официальным движком **Strata v0.2.44 (`0.1.96`)**, стеком мониторинга (Prometheus/Loki/Alloy/Grafana) и автосинхронизацией ZCode.

## Быстрый старт

- **Веб-интерфейс (только localhost):** `http://127.0.0.1:18010` (также доступен через локальный хаб `http://localhost/llm`)
- **Единый OpenAI-роутер для ZCode:** `http://127.0.0.1:18011/v1` (автомаршрутизация по полю `model`, балансировка и KV-кэш липкость)
- **Запуск в фоне:** `scripts\start-llms.bat`
- **Статус / роутер:** `.\llms-cli.exe status`, `.\llms-cli.exe router`, `.\llms-cli.exe zcode sync`
- **Остановка:** `scripts\stop-llms.bat`
- **Автозапуск при входе в Windows:** `powershell -ExecutionPolicy Bypass -File scripts\install-autostart.ps1`

## Поддерживаемые модели (контекст 262 144, без цензуры, максимальное размышление)

1. `qwen4-gsq-rco-iq3xxs-uncensored` - Qwen4-35B-A3B GSQ-RCO IQ3_XXS + DFlash 2 + CPU Vision + uncensored control vector + `xhigh` (~28.2 ГБ; от 30 ГБ RAM, от 90 ГБ диска на Vast / 150 ГБ на QuickPod).
2. `mistral5-nano-95b-ultra` - Mistral 5 Nano Ultra 95B-A7B (`Kujirachan CHiPS-Abliterated Ultra.strata` 4.26 bpw + lossless `DMTP-5` на `T=1.0` + CPU Vision + conversation/prefix cache + `max`; ~53.6 ГБ; от 60 ГБ RAM, от 100 ГБ диска на Vast / 150 ГБ на QuickPod).
3. `muse-glimmer-1.5-30b-uncensored` - Muse Glimmer 1.5 30B (`AtomicChat Q4_K_M` + DFlash 2 `Q4_K` + 256K `q8_0` KV + CPU Vision + `xhigh`; ~20.7 ГБ; от 30 ГБ RAM, от 90 ГБ диска на Vast / 150 ГБ на QuickPod).
4. `deepseek-v4.1-flash-1214-uncensored` - DeepSeek-V4.1-Flash-1214 763B (`AtomicChat GSQ-RCO IQ1_M` 1.75 bpw со встроенным `Engram IQ4_NL` + DSpark-3 + 256K FP4 KV + CPU Vision + `max`; ~240.5 ГБ; жёсткий фильтр: от 120 ГБ RAM, от 280 ГБ диска, от 1000 Мбит/с сеть, от 1500 МБ/с NVMe на Vast).

## Локальные порты

- Веб-панель и API управления: `127.0.0.1:18010`
- Единый OpenAI-роутер для ZCode (провайдер `LLMS`): `127.0.0.1:18011/v1`
- Внутренние SSH-туннели слотов (используются роутером): Vast `8080/8082+`, QuickPod `8081/8083+`; Grafana `3001/3003+` и `3002/3004+`

## Сборка и проверка

```powershell
gofmt -l .
go vet ./...
go test -count=1 ./...
$env:CGO_ENABLED="0"
go build -trimpath -ldflags "-H windowsgui -s -w" -o llmsd.exe ./cmd/llmsd
go build -trimpath -ldflags "-s -w" -o llms-cli.exe ./cmd/llms-cli
```
