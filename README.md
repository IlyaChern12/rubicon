# Rubicon

[![ci](https://github.com/IlyaChern12/rubicon/actions/workflows/ci.yml/badge.svg)](https://github.com/IlyaChern12/rubicon/actions/workflows/ci.yml)

Прозрачный шлюз защиты целостности данных при распределённых блокировках.

**Abstract.** Rubicon is a transparent gateway that protects data integrity when services coordinate through expiring distributed locks. Services built on redsync (Go) or Redisson (Java) connect to Redis and PostgreSQL through the gateway, changing only connection addresses. The gateway turns every lock acquisition into a Lua script that atomically sets the key and increments an ownership epoch (generation, counter), opens every owner transaction with `fence.enter`, and PostgreSQL triggers reject writes from a client that has lost its lock with SQLSTATE 40001. Correctness relies on the storages only; the gateway is stateless. Lock leases are sized by a probabilistic model so that the probability of premature expiry stays below ε. This is the prototype of a bachelor thesis at ITMO University.

## Назначение

Блокировка с истекающим сроком не гарантирует взаимного исключения: процесс, который остановился дольше срока блокировки (пауза GC, задержка сети), продолжает писать, когда блокировка уже у другого. Rubicon не даёт таким запоздалым записям примениться и при этом не требует менять код сервисов – меняются только адреса Redis и PostgreSQL.

## Архитектура в пяти строках

1. Шлюз `rubicon` проксирует RESP и протокол PostgreSQL; захват блокировки переписывается в Lua-скрипт, который атомарно ставит ключ и увеличивает эпоху `поколение:счётчик`.
2. Каждая транзакция владельца начинается вызовом `fence.enter`, который регистрирует эпоху в `fence_state` по правилу равной эпохи.
3. Триггеры защищаемых таблиц отклоняют запись с устаревшей эпохой кодом `40001`; режим `observe` только журналирует нарушение.
4. Поколение растёт при смене мастера Redis и берётся из последовательности PostgreSQL, а захват идёт только по соединению с проверенным мастером, поэтому откат счётчика после failover не опасен.
5. Сервис управления `rubicon-control` меняет соответствия и рассчитывает сроки, экспортёр `rubicon-exporter` выгружает журнал аудита в S3; оба вне критического пути.

Подробнее – `docs/architecture.md`.

## Быстрый старт

Нужны Docker с Compose v2 и GNU Make.

```
git clone https://github.com/IlyaChern12/rubicon.git
cd rubicon
make compose-up        # стенд: шлюз, Redis + Sentinel, PostgreSQL, PgBouncer, MinIO, наблюдаемость
make demo-violation    # сценарий «пауза – истечение – захват другим – запоздалая запись»
make compose-down
```

Стенд (`deploy/compose`) и демо (`demo`) пока в разработке; цели сообщат, если нужных файлов ещё нет.

Сборка и проверки без Docker (Go – версия из `go.mod`, golangci-lint v2):

```
make build             # bin/rubicon, bin/rubiconctl, bin/rubicon-control, bin/rubicon-exporter
make lint test
make cover             # покрытие с порогами по пакетам
make fuzz FUZZTIME=30s
./bin/rubiconctl version -o json
```

Пример конфигурации шлюза – `configs/rubicon.example.yaml`; любой параметр переопределяется переменной `RUBICON_*`.

## Структура репозитория

| Каталог | Содержимое |
|---|---|
| `cmd/` | бинарники: `rubicon` (шлюз), `rubiconctl` (CLI), `rubicon-control` (сервис управления), `rubicon-exporter` (экспортёр журнала) |
| `internal/contracts` | общие контракты: эпоха, ключи Redis, `fence.enter`, события, метрики |
| `internal/config` | загрузка и проверка `rubicon.yaml` |
| `internal/journal` | интерфейс журнала аудита |
| `internal/ops` | логгер, `/healthz`, `/readyz`, `/metrics`, корректное завершение |
| `internal/…` | `resp`, `lockproto`, `redisproxy`, `generation`, `pgproxy`, `sqlinfo`, `proxyproto`, `gateway`, `clientid`, `epoch`, `fenceschema`, `outbox`, `snapshot`, `control`, `ttl`, `mapping`, `telemetry` – см. README в каждом каталоге |
| `api/` | OpenAPI Admin API и JSON-схемы (`api/schemas/event.v1.json`) |
| `sql/migrations` | миграции служебной схемы `fence` |
| `deploy/` | `docker` (Dockerfile), `compose` (стенд), `observability` (Prometheus, Grafana, алерты) |
| `demo/` | демо-сервисы на redsync и Redisson |
| `bench/` | нагрузка k6, внедрение сбоев, хаос-сценарии |
| `experiments/` | обработка результатов экспериментов (Python, uv) |
| `models/` | `tla` – модель TLA+ и проверка TLC; `lease-ttl` – модель срока блокировки |
| `llm/` | экспериментальный вывод соответствий |
| `test/` | сквозные, SQL- и fuzz-тесты |
| `docs/` | архитектура, требования, контракты, ADR, рисунки |

## Статус

Каркас: структура, контракты, конфигурация, CLI, CI и образы. Компоненты шлюза в разработке. Готовность по требованиям отслеживается в `docs/requirements.md`.

## Документация

- `docs/architecture.md` – компоненты и потоки
- `docs/requirements.md` – требования FR-01..FR-13, NFR-01..NFR-12
- `docs/contracts.md` – контракты между компонентами
- `docs/adr/` – архитектурные решения, список – в `docs/architecture.md`

## Разработка

Нужны Go (версия из `go.mod`), golangci-lint v2.12 и govulncheck в `PATH` (`$(go env GOPATH)/bin`); для интеграционных тестов и стенда – Docker, для `models/lease-ttl` и `experiments` – uv, для `make tla` – Java 21. Перед отправкой изменений: `make fmt lint test vuln`, при изменении интеграционных сценариев – `make test-integration`.

- Ошибки оборачиваются с контекстом (`fmt.Errorf("...: %w", err)`), `context.Context` – первый аргумент блокирующих вызовов, паника не пересекает границу сеанса клиента.
- Глобального изменяемого состояния нет, зависимости передаются явно.
- Логи – `log/slog` со структурированными полями; секреты имеют тип `config.Secret` и в логи не попадают.
- Метрики – только с именами из `internal/contracts/metrics.go`, без меток высокой кардинальности.
- Тесты табличные; интеграционные – testcontainers-go с тегом `integration`; разборщики протоколов – с fuzz-тестами и корпусом в `testdata/fuzz`. Тест, закрывающий требование, содержит его ID: `TestFR04_StaleWriteRejected`.
- Покрытие (`make cover`): пакеты ядра (`resp`, `lockproto`, `pgproxy`, `epoch`, `fenceschema`) – не ниже 80 %, остальные – не ниже 60 %.
- Комментарии в коде – на английском, документация и README каталогов – на русском.
- `internal/contracts`, `docs/contracts.md` и `api/schemas/event.v1.json` меняются вместе, отдельным коммитом; решение, меняющее устройство системы, оформляется ADR по шаблону `docs/adr/0000-template.md`.
- Коммиты – Conventional Commits, один коммит – одно цельное изменение, которое собирается и проходит тесты.

## Лицензия

Proprietary, all rights reserved.
