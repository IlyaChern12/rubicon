# deploy/observability

Наблюдаемость стенда (FR-10, NFR-11): Prometheus с правилами и алертами, Alertmanager, OpenTelemetry Collector, Jaeger для трасс, Grafana с четырьмя дашбордами, телеметрия пауз демо-сервисов.

## Запуск

Файл `compose.yaml` дополняет `deploy/compose/compose.yaml` и используется только вместе с ним (`-f` двух файлов). Сервисы наблюдаемости – в профиле `observability`.

```
make -C deploy/observability up                                   # base + observability
make -C deploy/observability up PROFILES="--profile gateway --profile base --profile observability"
make -C deploy/observability down                                 # остановить и удалить тома
```

То же вручную:

```
docker compose -f deploy/compose/compose.yaml -f deploy/observability/compose.yaml \
  --profile base --profile observability up -d --build --wait
```

Скрипты `bench/faults` и `make -C demo` работают с тем же стендом, если задать оба файла: `export COMPOSE_FILE=deploy/compose/compose.yaml:deploy/observability/compose.yaml`.

| Сервис | Адрес на хосте | Назначение |
|---|---|---|
| Grafana | http://127.0.0.1:3000 | дашборды в папке Rubicon, вход без пароля только на чтение; администратор `admin` / `GRAFANA_ADMIN_PASSWORD` (по умолчанию `admin-dev`) |
| Prometheus | http://127.0.0.1:9090 | сбор метрик раз в 5 с, правила, приём remote write (k6) |
| Alertmanager | http://127.0.0.1:9093 | алерты; приёмник-заглушка ничего никуда не отправляет |
| Jaeger | http://127.0.0.1:16686 | трассы шлюза |
| `otel-collector` | – | OTLP/gRPC `:4317`, HTTP `:4318`, собственные метрики `:8888` |

Порты переопределяются переменными `GRAFANA_PORT`, `PROMETHEUS_PORT`, `ALERTMANAGER_PORT`, `JAEGER_UI_PORT`.

Что меняется у существующих сервисов при подключении файла:

- `gateway-1`, `gateway-2` получают `RUBICON_TELEMETRY_OTLP_ENDPOINT=otel-collector:4317`;
- Go-сервисы (`inventory-*`, `manual-*`) – `PAUSES_METRICS_ADDR=:9101`;
- `billing-*` запускают ту же JVM под `pauses-tap` с `-Xlog:gc,safepoint:stdout`; сам бинарник в общий том кладёт `billing-pauses-init`;
- `grafana-db-init` создаёт роль `grafana_reader` (только `SELECT` на `fence.ttl_recommendation`, `hold_histogram`, `fence_violation`, `outbox_event`, `config_version`, `meta`, транзакции только на чтение) для источника данных `fence` в Grafana. Схема `fence` появляется после `fence-migrate` (профиль `gateway`); если стенд поднят без него, позже выполните `make -C deploy/observability db-reader`.

## Телеметрия пауз демо-сервисов

Код сервисов не меняется. Сервисы уже пишут JSON-лог с записями `pause`, `reserved`/`debited`, `reservation failed`/`debit failed` с кодом, `lock lost before release`; пакет `demo/internal/pauses` превращает их в метрики, не задерживая вывод лога.

- Go: файл `pauses.go` в `inventory-redsync` и `manual-fencing` – функция `init`, которая при заданной `PAUSES_METRICS_ADDR` подменяет `os.Stderr` трубой, копирует лог в настоящий stderr и разбирает его, а также отдаёт паузы GC из `runtime/metrics` (`go_sched_pauses_total_gc_seconds`). Без переменной ничего не происходит.
- Java: JVM не загрузит Go-код, поэтому `pauses-tap` (образ `demo/billing-redisson/pauses.Dockerfile`) запускает её дочерним процессом, пересылает сигналы и разбирает stdout и stderr, включая строки unified logging `[gc]` (паузы по видам) и `[safepoint]` (время остановки и время до safepoint).

Для NFR-01 сравниваются образы и переменные окружения прогонов без этого файла: в них `PAUSES_METRICS_ADDR` не задана, `pauses.go` ничего не делает, а у Java-сервиса остаются исходные точка входа и `JAVA_TOOL_OPTIONS`.

Время критической секции сервисы в лог не пишут, поэтому оно берётся у шлюза – `rubicon_lock_hold_seconds` (от захвата до освобождения). В профиле `base` без шлюза эта панель пуста.

## Метрики

Метрики шлюза – из контракта (`docs/contracts.md`, раздел 10), имена фиксированы в `internal/contracts/metrics.go`.

| Метрика | Что значит |
|---|---|
| `rubicon_redis_commands_total{cmd,result}` | команды Redis через шлюз; `result=rejected` – отказ шлюза (например, `-TRYAGAIN` до получения поколения) |
| `rubicon_lock_ops_total{lib,op,result}` | распознанные захваты, продления, освобождения; `acquire` с `fail` – блокировка занята (конфликт) |
| `rubicon_pg_txn_total{result}` | транзакции PostgreSQL; `rejected` – ответ 40001 (запоздалая запись или fail-closed) |
| `rubicon_fence_violations_total{mode,reason}` | нарушения `fence.enter` и триггеров; `protect` – запись отклонена, `observe` – пропущена и записана |
| `rubicon_proxy_added_latency_seconds{protocol}` | задержка, добавленная шлюзом; корзины плотные до 5 мс (NFR-03) |
| `rubicon_generation` | текущее поколение эпох, растёт при смене мастера Redis |
| `rubicon_fail_closed` | 1, пока шлюз отклоняет записи из-за недоступности Redis |
| `rubicon_lock_hold_seconds{pattern}` | удержание блокировки по шаблону соответствия (агрегатор `internal/telemetry`) |
| `rubicon_outbox_lag_seconds` | возраст старейшего невыгруженного события журнала |
| `rubicon_config_version` | версия применённой конфигурации соответствий |

Кроме контракта алерты читают две локальные метрики журнала: `rubicon_outbox_s3_errors_total{op}` (ошибки S3 у экспортёра) и `rubicon_journal_events_dropped_total{reason}` (события, потерянные шлюзом до outbox). Пока журнал их не экспортирует, эти алерты молчат.

Метрики демо-сервисов (порт `9101`, job `demo`, метки `service` и `lib` из целей):

| Метрика | Что значит |
|---|---|
| `demo_pause_injected_seconds{source}` | фактическая длительность внесённой паузы; `request` – из запроса сценария, `sampled` – из распределения `PAUSE_*` |
| `demo_operations_total{result}` | операции под блокировкой: `ok`, `lock_timeout` (конфликт, блокировку не дождались), `write_rejected`, `stale_token` и др. |
| `demo_lock_lost_total` | блокировка истекла до освобождения – пауза длиннее срока |
| `go_sched_pauses_total_gc_seconds` | паузы stop-the-world сборщика Go |
| `demo_jvm_gc_pause_seconds{kind}` | паузы GC JVM: `young`, `full`, `remark`, `cleanup`, `mixed`, `other` |
| `demo_jvm_safepoint_seconds`, `demo_jvm_time_to_safepoint_seconds` | остановка потоков в safepoint и время до неё |

Правила записи (`prometheus/rules/recording.yml`) считают RED по протоколам, p50 и p99 добавленной задержки, долю 40001 и ошибок, долю неудачных захватов, квантили удержаний (окно 15 мин) и долю преждевременных истечений `service:demo_lock_lost:ratio15m` (истекшие до освобождения среди завершённых операций).

## Дашборды

| Дашборд | Что на нём |
|---|---|
| Rubicon – обзор шлюза | состояние (шлюзы, fail-closed, поколение, версия конфигурации, доля 40001), RED по протоколам, добавленная задержка p50 и p99 с линиями порогов NFR-03, нарушения по режимам и причинам, поколение по шлюзам, активные алерты |
| Rubicon – блокировки и TTL | тепловая карта удержаний, квантили по шаблону, неудачные захваты, рекомендованный срок (`fence.ttl_recommendation`), запрошенный и применённый срок (события `lock_acquired`), доля преждевременных истечений против ε |
| Rubicon – паузы процессов | паузы GC Go и JVM, safepoint, внесённые паузы, время критических секций, операции по результату, истечения до освобождения |
| Rubicon – журнал | отставание outbox, события по типу, невыгруженные события, последние нарушения из `fence.fence_violation` |

Тема светлая. Панели из PostgreSQL берут данные из источника `fence` (роль `grafana_reader`).

## Алерты и хаос-сценарии (NFR-11)

У каждого алерта метка `scenario` – сценарий отказа из NFR-10 и `bench/faults`, который должен его вызвать. Тесты `prometheus/tests/alerts.test.yml` воспроизводят каждый сценарий рядами метрик и проверяют, что алерт срабатывает, а соседние – нет (например, перезапуск шлюза не считается сменой поколения, сервис без sidecar не считается упавшим шлюзом).

| Алерт | Важность | Сценарий | Как вызвать | Условие |
|---|---|---|---|---|
| `RubiconGatewayDown` | critical | `gateway-killed` | `docker compose kill gateway-1` | цель шлюза не отвечает 10 с, хотя была доступна в последний час |
| `RubiconAllGatewaysDown` | critical | `all-gateways-down` | `docker compose kill gateway-1 gateway-2` | ни одна цель пула не отвечает |
| `RubiconFailClosed` | critical | `redis-down` | `bench/faults/toxic.sh down redis` (если шлюз ходит через Toxiproxy) или остановка Redis | `rubicon_fail_closed == 1` |
| `RubiconRejectedWritesHigh` | warning | `redis-down` | тот же сценарий под нагрузкой | доля 40001 выше 5 % минуту |
| `RubiconGenerationChanged` | warning | `sentinel-failover` | `bench/faults/sentinel-failover.sh` | максимум `rubicon_generation` по шлюзам вырос за 2 мин |
| `RubiconPostgresErrors` | warning | `pg-promote` | `bench/faults/pg-promote.sh` | доля транзакций с ошибкой выше 5 % |
| `RubiconAddedLatencyHigh` | warning | `toxic-latency` | `bench/faults/toxic.sh latency redis 20` | p99 добавленной задержки выше 5 мс 5 мин |
| `RubiconStaleWriteRejected` | warning | `owner-paused` | `bench/faults/pause.sh` или `sigstop.sh` владельца дольше срока, `make demo` | нарушение в режиме `protect` за 2 мин |
| `RubiconViolationObserved` | warning | `owner-paused` | то же в режиме `observe` | нарушение в режиме `observe` за 2 мин |
| `RubiconOutboxLag` | warning | `s3-down` | остановка `minio` дольше 10 мин | отставание журнала больше 300 с в течение 5 мин |
| `RubiconOutboxS3Errors` | warning | `s3-down` | остановка `minio` | за 10 мин были ошибки S3, и отставание больше 60 с |
| `RubiconJournalEventsDropped` | warning | `pg-promote` | `bench/faults/pg-promote.sh` под нагрузкой | за 10 мин шлюз потерял события журнала |
| `DemoLockLostBeforeRelease` | info | `owner-paused` | то же, видно и без шлюза (`make demo-violation`) | сервис отпустил уже истекшую блокировку |
| `DemoPrematureExpiryAboveEpsilon` | warning | `pause-distribution` | `PAUSE_DIST=pareto` с тяжёлым хвостом под нагрузкой | доля преждевременных истечений выше 10⁻² 15 мин (NFR-05) |

Alertmanager подавляет `RubiconGatewayDown` экземпляров пула при `RubiconAllGatewaysDown` и `RubiconRejectedWritesHigh` при `RubiconFailClosed`.

## Трассы и логи

Шлюз отправляет спаны по OTLP/gRPC в коллектор, тот – в Jaeger (хранение в памяти, до перезапуска контейнера). Трассы смотрятся в интерфейсе Jaeger: версия 2.23 отдаёт только API v3, который источник данных Jaeger в Grafana не читает, поэтому источника трасс в Grafana нет, а экземпляры (exemplars) с `trace_id` на графиках Prometheus открывают трассу в Jaeger по ссылке. Ресурс трасс содержит `service.name`, `service.version`, `service.instance.id` и `rubicon.gateway_id`. Логи шлюза в JSON содержат `trace_id` и `span_id` того же спана (`internal/telemetry`), а события журнала – поле `trace_id`, поэтому трассу из Jaeger можно найти в логах (`docker compose logs gateway-1 | grep <trace_id>`) и в `fence.outbox_event`.

## Проверка

```
make -C deploy/observability check         # всё ниже
make -C deploy/observability check-rules   # promtool check rules и тесты алертов
make -C deploy/observability check-config  # promtool check config, amtool, otelcol validate, docker compose config
make -C deploy/observability check-dashboards
go test ./deploy/observability/            # входит в make test
```

`check-dashboards` запускает Go-тест (JSON, уникальные uid, сетка без наложений, источники данных совпадают с provisioning, каждая метрика в запросах есть в контракте или среди метрик демо и правил записи) и прогоняет все PromQL-запросы панелей через `promtool check rules`. Инструменты берутся из закреплённых образов, локально нужны только Docker и `jq`.

## Ограничения

- Метрики Redis, PostgreSQL и PgBouncer не собираются: отдельные экспортёры на стенде не нужны для проверки метода.
- Трассы хранятся в памяти Jaeger, метрики – 3 дня в томе `prometheus-data`.
- Шлюзы в топологии sidecar ищутся по именам сервисов (`targets/gateways.yml`, порт ops `9090`); при другой раскладке стенда цели правятся там же, без изменения правил.
- Алерты проверены тестами правил на синтетических рядах; проверка на живом стенде требует собранного шлюза.

## Ограничения

- `RubiconViolationObserved` пока не срабатывает: в режиме `observe` нарушение записывает сам PostgreSQL, шлюз его не видит. Нарушения видны в `fence.fence_violation` и в журнале.
- Экспорт трасс настроен, но прокси ещё не создают спаны, поэтому Jaeger пуст.
