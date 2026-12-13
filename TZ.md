# Техническое задание (ТЗ): LLMS (`vast.exe`, `quickpod.exe`, `llmd`, образ `:3` и обновление Strata)

Документ описывает архитектуру программ `vast.exe` и `quickpod.exe`, требования к отбору машин и безопасности аренды, регламент Git и выпуска релизов (п. 3), структуру файлов и переход профилей (п. 4), систему автоматического тестирования облачных API без платной аренды (п. 5), план обновления движка Strata до `v0.2.2` (`0.1.47`) (п. 6) и результаты замеров скорости (п. 7).

---

## 1. Назначение и архитектура

Система поднимает в облаке языковую модель **SC117** (`SC117/Qwen3.8-Flash-Next-GSQ-RCO-abliterated-GGUF`, квантование `IQ3_XXS` + `PLE` + черновой слой `MTP Q2_0`, контекст `262144`) на движке [Strata](https://github.com/Niko1221/Strata) со стеком мониторинга (`Prometheus`, `node_exporter`, `Loki`, `Alloy`, `Grafana`) и пробрасывает на локальный ПК OpenAI-совместимый API и веб-интерфейс Grafana через защищённый SSH-туннель.

На каждое облако собираются два нативных бинарника Windows (без `cgo`) — GUI-программа (`<облако>.exe`) и консольный CLI (`<облако>-cli.exe`):

| Облако | Папка | Бинарники (GUI + CLI) | Файлы профиля | Локальный API | Локальная Grafana | Метка машин в облаке | Автозапуск (`HKCU\...\Run`) |
|---|---|---|---|---|---|---|---|
| **Vast.ai** | `C:\Users\tsuran\Desktop\LLMS\vast\` | `vast.exe` (`cmd/vast`), `vast-cli.exe` (`cmd/vast-cli`) | `vast.config.json`, `vast.state.json`, `vast.ssh_key.pem`, `logs\vast-*.log` | `127.0.0.1:8080` | `127.0.0.1:3000` | `llms-vast` | `LLMS-vast` |
| **QuickPod** | `C:\Users\tsuran\Desktop\LLMS\quickpod\` | `quickpod.exe` (`cmd/quickpod`), `quickpod-cli.exe` (`cmd/quickpod-cli`) | `quickpod.config.json`, `quickpod.state.json`, `quickpod.ssh_key.pem`, `logs\quickpod-*.log` | `127.0.0.1:8081` | `127.0.0.1:3001` | `vast-llm` / `vast-llm-<nonce>` | `LLMS-quickpod` |

Обе программы могут работать одновременно, не конфликтуя по портам, файлам состояния, SSH-ключам, иконкам в трее и записям автозапуска.

### Состав контейнера `ghcr.io/tsurankirill/vast-llm:3`
* **Базовый образ**: `nvidia/cuda:13.0.0-devel-ubuntu24.04`.
* **Движок Strata (`/opt/strata`)**: собирается в `image/Dockerfile` под архитектуры CUDA `86;89;120` (RTX 30 / A-series, RTX 40 / Ada, RTX 50 / Blackwell) с флагом `-DSTRATA_PORTABLE=ON` (набор инструкций AVX2, чтобы образ, собранный на раннере с AVX-512, не падал с `Illegal instruction` на хостах с AVX2).
* **Управляющий демон `/usr/local/bin/llmd` (`cmd/llmd`)**:
  1. Поднимает `sshd` с ключом из переменной окружения `PUBKEY_B64`.
  2. Проверяет характеристики контейнера и хоста (`cgroup v1/v2` лимит памяти `>= 58 GiB`, наличие флага `avx2` в `/proc/cpuinfo`).
  3. Скачивает файлы модели из Hugging Face по закреплённому коммиту `image/model.json` (`eec4e10a2c29b440a2ae85591fa11569ce752963`, ~77 ГБ) с докачкой по HTTP `Range` и обязательной проверкой `SHA256`.
  4. Готовит runtime-файлы движка (`terminal/tools/mtp_rt.py` -> `model.mtp`, `terminal/tools/iq_pack.py` -> `model.pack` с `terminal/data/draft_vocab_cyrillic.bin` и `terminal/data/expert-profile.bin`).
  5. Генерирует `/opt/llm/strata.json` и запускает `python -m serve.server --engine strata --config /opt/llm/strata.json --port 8080` из `/opt/strata/terminal` на `127.0.0.1`.
  6. Запускает стек мониторинга (`Prometheus`, `node_exporter`, `Loki`, `Alloy`, `Grafana` на `127.0.0.1:3000`) и отдаёт метрики движка/GPU/контейнера (`/metrics` на `127.0.0.1:9101`) и статус готовности (`/opt/llm/status.json`).
  7. При 5 падениях движка за 10 минут (`crashLoop`) переводит статус в `failed` с последней строкой лога Strata, чтобы десктопная программа сразу удалила проблемную машину и остановила оплату.

---

## 2. Требования к отбору машин, безопасности аренды и ценам

### 2.1. Жёсткие аппаратные фильтры (`internal/app/offers.go`)
Предложение допускается к выбору только при одновременном выполнении всех условий:
* **Количество GPU**: ровно `1` (`GPUs == 1`), предложение свободно (`Occupied == false`).
* **Архитектура GPU**: `sm_86`, `sm_87`, `sm_89` или `sm_120` (серии RTX 30, RTX 40, RTX 50, RTX A4000/A5000/A6000, A10/A10G/A16/A40, L4/L40/L40S, Ada).
* **Видеопамять (VRAM)**: не менее `24576 МиБ` (для номинальных 24-ГБ карт RTX 3090 / 3090 Ti / 4090 / RTX A5000 / A10 / A10G допускается порог `24512 МиБ`, допуск 64 МиБ).
* **Оперативная память (RAM)**: не менее `64 ГБ` для Vast и не менее `62 ГиБ` для QuickPod (для пиннинга ~40 ГиБ экспертов в RAM без ухода на медленный SSD).
* **Процессор (CPU)**: не менее `16` потоков (`Threads >= 16`), непустое имя процессора, наличие инструкций **AVX2** (процессоры без AVX2 - Xeon E3/E5/E7 v1/v2, Core 2-3-го поколения и HEDT i7-48xx/49xx, AMD FX/Opteron/Phenom, Pentium/Celeron - отсекаются до аренды функцией `lacksAVX2`).
* **Версия драйвера CUDA**: `>= 13.0`.
* **Скорость сети**: `>= 300 Мбит/с`.
* **Надёжность хоста**: `>= 90%`.
* **Свободный диск**: `>= 150 ГБ`.
* **Прямой SSH**: `DirectPorts >= 1`.
* **Отсутствие в чёрном списке**: `machine_id` не заблокирован в `<облако>.state.json`.
* Если любое из обязательных полей в ответе API отсутствует, равно `0` или `NaN`/`Inf`, машина отсеивается с явной причиной (`нет данных: ...`).

### 2.2. Сортировка и ручной выбор (`internal/app/selection.go`)
* Никакой автоматической аренды, гонки двух хостов или фонового ожидания «быстрой» машины нет.
* Подходящие предложения сортируются по возрастанию цены в час (`Dph`), при равенстве - по убыванию пропускной способности видеопамяти (`MemoryBW`), затем по `ID`.
* В окне выбора отображается фильтр по модели GPU (`Все GPU` или конкретная модель) и до **5 самых дешёвых** подходящих машин, а также отдельные блоки:
  * баланс аккаунта в рублях и расчётное время работы после вычета стоимости скачивания модели (`78 ГБ`);
  * сводка причин отсева (`Не прошли требования: X из Y предложений` и топ-5 причин на русском языке);
  * курс доллара ЦБ РФ, дата опубликованного курса и время последней проверки.

### 2.3. Курс ЦБ РФ и цены в рублях (`internal/app/core.go`)
* Источник курса: официальный XML API ЦБ РФ (`https://www.cbr.ru/scripts/XML_daily.asp`, запись `CharCode == "USD"`).
* Запрос выполняется при старте программы, при каждом открытии и обновлении окна выбора машины, а также раз в час в фоне.
* Фиксированного («зашитого») начального курса нет. Если ЦБ недоступен, а в `<облако>.config.json` есть ранее полученный курс (`usd_rub > 0`), используется сохранённый курс с явной пометкой в интерфейсе и логе. Если курс ещё ни разу не был получен, аренда блокируется до получения курса, чтобы цены не выглядели нулевыми.

### 2.4. Безопасность платных операций и удаления (`Up` / `Down`)
* Запрос на создание машины (`PUT /v0/asks/<id>/` в Vast, `POST /update/api/createpod` в QuickPod) отправляется **строго один раз** и никогда не повторяется автоматически при сетевом обрыве, `5xx` или `429`.
* Если ответ на запрос аренды был потерян, программа ищет созданную машину в полном списке инстансов облака по своей метке (`llms-vast` или `vast-llm-<nonce>`) и записывает её ID в `<облако>.state.json`.
* Нажатие **Down** удаляет все машины с меткой программы (включая остановленные облаком при нулевом балансе, за чей диск продолжает списываться оплата), обходя все страницы API (`next_token` в Vast). Сообщение `оплата остановлена` выводится только после того, как повторный запрос к API подтвердил пустой список машин программы. Посторонние машины в аккаунте никогда не затрагиваются.

---

## 3. Порядок работы с Git, PR, сборкой образа `:3` и релизами

1. **Два рабочих клона одного репозитория**:
   * `C:\Users\tsuran\Desktop\LLMS\vast\code` - основной рабочий клон, в котором ведутся правки, запускаются тесты и создаются коммиты.
   * `C:\Users\tsuran\Desktop\LLMS\quickpod\code` - второй клон того же репозитория; обновляется **только** через `git pull --ff-only` после слияния изменений в `main`.
2. **Оформление коммитов и PR (`git-workflow`)**:
   * Все коммиты и описания PR оформляются на русском языке от третьего лица в двухблочной структуре (`Задача/проблема` + `Что было сделано и зачем`) без упоминаний ИИ и лишних маркеров.
   * Перед любым коммитом выполняются проверки:
     ```powershell
     Set-Location C:\Users\tsuran\Desktop\LLMS\vast\code
     gofmt -l .
     go vet ./...
     go test -count=1 ./...
     ```
3. **Разрешение пользователя**:
   * `git push`, создание PR, merge в `main` и публикация тега релиза (`v*`) выполняются **только после явного подтверждения пользователя**.
4. **Автоматическая сборка в GitHub Actions**:
   * При открытии PR и push в `main` workflow `.github/workflows/test.yml` проверяет `gofmt`, `go vet` и `go test ./...`.
   * После merge в `main` (при изменениях в `image/**`, `cmd/llmd/**`, `go.mod`, `go.sum` или `.github/workflows/image.yml`) автоматически запускается `.github/workflows/image.yml`, который собирает и публикует образ `ghcr.io/tsurankirill/vast-llm:3` и `ghcr.io/tsurankirill/vast-llm:<sha>`.
   * По пушу тега `v*` (например, `v4.0.0`) workflow `.github/workflows/release.yml` прогоняет тесты и собирает оба бинарника (`vast.exe` и `quickpod.exe`) в GitHub Release.
5. **Замена локальных `*.exe`**:
   * Перед заменой `vast.exe` или `quickpod.exe` необходимо убедиться, что в соответствующем облаке нет арендованных машин (`*.state.json` пуст, в логе `[off] машин нет`), и закрыть запущенный процесс программы.

---

## 4. Структура файлов и переход профилей

В рабочих папках `vast\` и `quickpod\` используются только профильные имена файлов:

| Файл | Назначение | Правило безопасности |
|---|---|---|
| `<облако>.config.json` | Секретный API-ключ (`vast_api_key` или `quickpod_api_key`), `quickpod_template_uuid`, порты, курс ЦБ, настройки логов | Не удалять, не перезаписывать вручную, не коммитить, ключи не выводить в консоль/логи/чат |
| `<облако>.state.json` | Активные и ожидающие машины (`pod_uuid`, `machine_id`), временные и постоянные блокировки хостов | Пишется программой атомарно |
| `<облако>.ssh_key.pem` | Приватный ECDSA P-256 SSH-ключ программы | Секрет пользователя, создаётся один раз |
| `logs\<облако>-ГГГГ-ММ-ДД.log` | Посуточный журнал работы программы | Ротация по `log_retention_days` (по умолчанию 30 дней) |

Настройки провайдеров в ZCode (`C:\Users\tsuran\.zcode\v2\provider_config.json`):
* Провайдер `llms-vast` (`SC117 · Vast`) -> `http://127.0.0.1:8080/v1`, модель `sc117-abliterated-iq3_xxs`, контекст `262144`.
* Провайдер `llms-quickpod` (`SC117 · QuickPod`) -> `http://127.0.0.1:8081/v1`, модель `sc117-abliterated-iq3_xxs`, контекст `262144`.
* Любая правка `provider_config.json` выполняется только при закрытом ZCode с предварительным сохранением резервной копии `provider_config.before-<что>-<дата>.json`.

---

## 5. Автоматическое тестирование API и облаков (без платной аренды)

Чтобы в любой момент одной командой проверить, что ни один внешний сервис, контракт API или конфигурация не сломались, в тестовый контур (`internal/app/cloud_test.go` и `cmd/llmd/llmd_test.go`) включены два уровня проверок:

### 5.1. Изолированные контрактные тесты (выполняются всегда, включая CI)
* **`TestAPIErrorRedactsSecretKeys`**: проверяет, что при любой HTTP-ошибке от Vast или QuickPod секретный API-ключ вырезается из текста ошибки и заменяется на `[скрыто]`.
* **`TestReadOnlyOperationsNeverCallRentOrDestroy`**: гарантирует, что `Startup()`, `Tick()`, `RefreshRate()` и `selection()` (открытие и обновление окна выбора машин) в обоих облаках вызывают исключительно read-only эндпоинты и никогда не обращаются к платным методам (`PUT /v0/asks/`, `DELETE /v0/instances/`, `POST /update/api/createpod`, `GET /update/api/destroypod`).
* **`TestDockerfileAndModelContract`**: проверяет согласованность `image/Dockerfile` и `image/model.json` (валидность `SHA256` и размеров всех 3 файлов весов, контекст `262144`, флаги портативной сборки `-DSTRATA_PORTABLE=ON` и архитектур `86;89;120`).

### 5.2. Живые read-only тесты облаков и апстримов (выполняются локально при `go test ./...`)
Автоматически запускаются на локальном ПК (в CI пропускаются, если не задан `LLMS_LIVE_TEST=1`) и **гарантированно ничего не арендуют**:
* **`TestLiveCloudAPIsReadOnly/CBR_Rate`**: проверяет реальный ответ XML API ЦБ РФ (`https://www.cbr.ru/scripts/XML_daily.asp`), парсинг курса USD и даты.
* **`TestLiveCloudAPIsReadOnly/QuickPod_PublicAndAccountReadOnly`**:
  * запрашивает реальный список `GET https://api.quickpod.org/rentable`, прогоняет все предложения через `FilterOffers` и проверяет корректность причин отсева;
  * читает ключ из локального `quickpod.config.json`, проверяет наличие `quickpod_template_uuid`, запрашивает баланс (`GET /update/api/me`) и список активных подов (`GET /update/api/gpu_pods`), а также проверяет отсутствие утечки ключа в debug-логах.
* **`TestLiveCloudAPIsReadOnly/Vast_AccountAndOffersReadOnly`**:
  * читает ключ из локального `vast.config.json`, запрашивает реальный баланс (`GET /v0/users/current/`), список инстансов (`GET /v1/instances/`) и список подходящих бандлов (`POST /v0/bundles/`);
  * проверяет, что `FilterOffers` находит подходящие машины, корректно формирует строки таблицы `OfferCells` с ценами в рублях и не оставляет ключ в логах.
* **`TestLiveUpstreamsReadOnly/HuggingFace_ModelFilesMetadata`**: отправляет 1-байтовый запрос `Range: bytes=0-0` к Hugging Face для всех 3 файлов из `image/model.json` (`weights`, `ple`, `mtp`) и за ~2 секунды (без скачивания 78 ГБ) подтверждает код `206 Partial Content` и побайтовое совпадение размера файлов на сервере.
* **`TestLiveUpstreamsReadOnly/GHCR_ImageManifest`**: получает анонимный токен `ghcr.io` и проверяет `HEAD https://ghcr.io/v2/tsurankirill/vast-llm/manifests/3` (`200 OK`, наличие актуального дайджеста образа `:3`).
* **`TestLiveUpstreamsReadOnly/Strata_TargetV022PathsExist`**: проверяет доступность всех сборочных и runtime-файлов целевого коммита Strata `v0.2.2` (`011c9e600a93bbc9fd451c563501b5831c32bbca`) на GitHub (`CMakeLists.txt`, `requirements.txt`, `requirements-build.txt`, `setup.py`, `serve/server.py`, `tools/mtp_rt.py`, `tools/iq_pack.py`, `data/draft_vocab_cyrillic.bin`, `data/expert-profile.bin`).

Запуск полной проверки вручную:
```powershell
Set-Location C:\Users\tsuran\Desktop\LLMS\vast\code
go test -v -count=1 ./internal/app -run "TestAPIErrorRedactsSecretKeys|TestReadOnlyOperationsNeverCallRentOrDestroy|TestLiveCloudAPIsReadOnly"
go test -v -count=1 ./cmd/llmd -run "TestDockerfileAndModelContract|TestLiveUpstreamsReadOnly"
```

---

## 6. План обновления движка Strata (`v0.1.42` -> `v0.2.2` / `0.1.47`) и всей автоматизации

### 6.1. Анализ изменений в Strata `v0.2.2` (`011c9e600a93bbc9fd451c563501b5831c32bbca`)
1. **Сборка в `image/Dockerfile`**:
   * В `v0.2.2` сборочные пакеты `cmake==4.4.3` и `ninja==1.13.2` вынесены из `requirements.txt` в отдельный файл `requirements-build.txt`. В `image/Dockerfile` необходимо явно устанавливать оба файла:
     ```dockerfile
     .venv/bin/pip install --no-cache-dir -r requirements.txt -r requirements-build.txt
     ```
   * В `CMakeLists.txt` (`v0.2.2`) вместе с бинарником `strata` собирается библиотека `libstrata_kq.so` (`setup.KQ_LIB`), которую `setup.py` копирует в `engine/` при наличии (`if (bdir / KQ_LIB).exists(): shutil.copy2(bdir / KQ_LIB, eng / KQ_LIB)`). В блок сборки `image/Dockerfile` нужно добавить это копирование после `shutil.copy2(setup.ROOT / "build" / setup.EXE, ...)`.
   * Обновить `ARG STRATA_COMMIT=011c9e600a93bbc9fd451c563501b5831c32bbca`.
2. **Совместимость `cmd/llmd` и мониторинга**:
   * Скрипты `tools/mtp_rt.py` и `tools/iq_pack.py`, профили `data/draft_vocab_cyrillic.bin` и `data/expert-profile.bin` не меняли аргументов и формата (`SPK2`).
   * Все 15 аргументов запуска движка в `engineConfig` (`cmd/llmd/main.go`) и JSON-ответ `GET /metrics` в `serve/server.py` (`cmd/llmd/exporter.go`) полностью совместимы с `v0.2.2`.
   * Поскольку `host` в `/opt/llm/strata.json` равен `127.0.0.1` (loopback), обязательный `API_KEY` для внешних интерфейсов из `v0.2.2` не задействуется.
3. **Проверка известных GitHub Issues (`Niko1221/Strata`)**:
   * **Issues `#3683`, `#3666`** (таймаут `test-start` в `readiness.py` при `strata update` и при `--layer-split` на 2 GPU) - **не влияют**: мы запускаем `serve.server` напрямую из `llmd` и используем строго 1 GPU.
   * **Issues `#3693`, `#3702`** (авто-резерв VRAM под Windows WDDM) - **не влияют**: у нас Linux-контейнер и явно заданный `--vram-reserve-mib 700`.
   * **Issue `#3659`** (`nv_defaults.cpp` включает 9 быстрых CUDA decode-ключей по умолчанию на `sm_86`, но пока не включает их на `sm_89` Ada): на RTX 3090 / 3090 Ti / A5000 / A6000 / A40 ускорение +10..13% работает сразу из коробки; для RTX 4090 (`sm_89`) при необходимости можно включить `STRATA_SM86_PERF=1` после контрольного замера.

### 6.2. Пошаговый порядок выполнения обновления
1. **Шаг 1 (локально в `vast\code` и `quickpod\code`)**:
   * Обновлён `image/Dockerfile` до коммита `011c9e600a93bbc9fd451c563501b5831c32bbca` (`v0.2.2`), добавлены `-r requirements-build.txt` и копирование `setup.KQ_LIB` в `engine/`.
   * Репозиторий и образ переведены на `github.com/TsuranKirill/vast-llm` и `ghcr.io/tsurankirill/vast-llm:3`.
   * Прогнаны `gofmt -l .`, `go vet ./...`, `go test -v -count=1 ./...`.
   * Пересобраны локальные бинарники `vast\vast.exe` и `quickpod\quickpod.exe` с новым адресом образа `ghcr.io/tsurankirill/vast-llm:3`.
2. **Шаг 2 (отправка в приватный `TsuranKirill/vast-llm` и сборка образа `ghcr.io/tsurankirill/vast-llm:3`)**:
   * Запушить `main` и ветку в `https://github.com/TsuranKirill/vast-llm.git`.
   * После завершения `.github/workflows/image.yml` (~15-20 минут) переключить видимость пакета `ghcr.io/tsurankirill/vast-llm` на `Public` в GitHub Packages и указать образ `ghcr.io/tsurankirill/vast-llm:3` в шаблоне QuickPod (`console.quickpod.io -> Templates`).

---

## 7. Замеры скорости и ожидаемый прирост

Все замеры проводятся на модели `sc117-abliterated-iq3_xxs` (`IQ3_XXS` + `PLE` + `MTP Q2_0`, `--spec 4 --spec-min-p 0.5`, `draft_vocab_cyrillic.bin`, `--kv int8 --kv-resident 32768`, `--vram-reserve-mib 700`, 1 активный слот):

| Версия движка | GPU | CPU / RAM | Русский ответ (tok/s) | Английский ответ (tok/s) | После промпта 26K токенов (tok/s) | Примечание |
|---|---|---|---|---|---|---|
| Strata `0.1.39` (`6f32ec0`) | RTX 3090 (24 ГБ) | Ryzen 9 5900X, 125 ГБ | ~75-83 | ~75-80 | - | 3 параллельных слота, базовый словарь MTP, резерв 2048 МиБ |
| Strata `0.1.41` (`fb58e0d`) | RTX 3090 (24 ГБ) | Ryzen 9 5900X, 125 ГБ | 108-112 | 99-102 | 88-89 | 1 слот, `draft_vocab_cyrillic.bin`, резерв 700 МиБ, физические ядра |
| Strata `0.1.42` (`61b3fb5`) | RTX 3090 (24 ГБ) | Ryzen 9 5900X, 125 ГБ | **117-119** | **105-108** | **103** | Автоподбор доли PCIe по скорости CPU-пула (QuickPod, 11.10.2026) |
| Strata `0.1.42` (`61b3fb5`) | RTX 3090 Ti (24 ГБ) | 16+ потоков, 64+ ГБ | **~125** | - | - | Замер на RTX 3090 Ti (справочное значение в `Benchmark(o)`) |
| **Strata `0.2.2` (`011c9e6`, движок `0.1.47`)** | **RTX 3090 / 3090 Ti / A5000 / A40 (`sm_86`)** | **1-сокетный CPU (Ryzen / Core / 1x EPYC)** | **Ожидание: +10..13% decode** (~128-133 tok/s на RTX 3090) | **+10..13% decode** | **+10..13% decode** | Включены по умолчанию 9 CUDA-оптимизаций `STRATA_SM86_PERF` в `nv_defaults.cpp` |
| **Strata `0.2.2` (`011c9e6`, движок `0.1.47`)** | **Любая поддерживаемая GPU (`sm_86/89/120`)** | **2-сокетный сервер (2x Xeon / 2x EPYC, 2 NUMA-узла)** | **Ожидание: +16..25% к пулу экспертов** | **+16..25%** | **+16..25%** | Автоматический `STRATA_NUMA_POOL` (`pool.cpp`): локальная привязка памяти и потоков экспертов к обоим сокетам |
| **Strata `0.2.10` (`ffa80d7`, движок `0.1.56`)** | **Любая поддерживаемая GPU (`sm_86/89/120`)** | **Любой поддерживаемый CPU** | **+6..12% decode (DFlash2 / MTP)** | **+6..12%** | **+6..12%** | Драфтер DFlash2 по умолчанию, разогрев chunked pass, фиксы agent tool-calls, all-cards split |
| **Strata `0.2.15` (`c775728`, движок `0.1.60/0.1.61`)** | **Любая поддерживаемая GPU (`sm_86/89/120`)** | **Любой поддерживаемый CPU** | **decode без изменений с MTP; prefill +6.5..10% (RTX 4090/5090)** | **prefill +6.5..10%** | **равная нарезка чанков (до 32768)** | Собственные CUDA-ядра prefill (`STRATA_MMQ=OFF`), динамический CPU/PCIe баланс (до 0.95), встроенные `strata-ggml`/`strata-gguf-py`, фиксы tool calls (`#5979`, `#5040`) |
| **Strata `0.2.24` (`70ac2f2`, движок `0.1.72`)** | **RTX 3090 / 4090 / 5090 (`sm_86/89/120`)** | **Любой поддерживаемый CPU** | **Оценка (точный режим): RTX 3090 ~115-140, RTX 4090 ~130-160, RTX 5090 ~170-220+** | **Оценка prefill: +12..26% (3090), +39% (4090), +76% (5090)** | **фикс 24K-45K NaN (`#6431`), CUDA VM KV (`#6770`)** | Структура `engine/` + `terminal/` (`0.2.16+`), точный роутинг `STRATA_ROUTE_TAIL_SKIP=0` и фикс Docker cgroup RAM (`0.2.17`), оптимизации ядер Qwen (`0.2.19`), ускорение CPU SIMD холодных экспертов (`0.2.20`), keep-alive 10 с для tool calls (`#7132`) |
