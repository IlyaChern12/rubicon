# deploy/compose

Стенд Rubicon для `docker compose`: Redis (ведущий, реплика, три Sentinel), PostgreSQL 17 (ведущий и потоковая реплика), PgBouncer в режиме транзакций, MinIO, Toxiproxy, HAProxy для пула шлюзов и демо-сервисы. Без шлюза стенд воспроизводит нарушение целостности при распределённой блокировке – это базовая линия, с которой сравнивается Rubicon.

## Требования

- Docker Desktop или Docker Engine с плагином compose v2.24 и новее;
- 4 ГБ памяти для Docker и 4 ядра; базовый профиль занимает около 1,5 ГБ, из них около 1 ГБ – два экземпляра Java-сервиса;
- около 3 ГБ на диске под образы;
- локальные JDK, Maven и Go не нужны: всё собирается в Docker.

## Быстрый старт (NFR-07)

Из корня репозитория:

```
docker compose -f deploy/compose/compose.yaml --profile base up -d --build --wait
make demo-violation          # нарушение воспроизводится, violations > 0
make demo-manual-fencing     # тот же сценарий с ручным fencing-токеном, violations = 0
make compose-down            # остановить стенд и удалить тома
```

С нуля первая сборка занимает 5–8 минут (большая часть – загрузка образов и зависимостей Maven), повторный подъём – меньше минуты. `make demo-violation` сам поднимает профиль `base`, поэтому первая команда необязательна.

Если Docker Hub ограничивает анонимные загрузки (ошибка `toomanyrequests`), образы можно брать через зеркало с теми же digest:

```
export DOCKER_HUB_REGISTRY=mirror.gcr.io
```

Пароли и порты переопределяются в `deploy/compose/.env` (образец – `.env.example`). Пароли читаются только при первом запуске, после их смены нужен `make compose-down`.

## Профили

| Профиль | Что добавляет |
|---|---|
| без профиля | инфраструктура: Redis, Sentinel, PostgreSQL, PgBouncer, MinIO, Toxiproxy; поднимается с любым профилем и с `make compose-up` |
| `base` | демо-сервисы без шлюза: `inventory-a`, `inventory-b` (redsync), `manual-a`, `manual-b` (ручной fencing), `billing-a`, `billing-b` (Redisson) |
| `tools` | `scenario` и `checker` для `docker compose run` |
| `gateway` | `fence-migrate` (миграции схемы `fence` из `sql/migrations`) и экземпляры шлюза `gateway-1`, `gateway-2` с конфигурацией `gateway/rubicon.yaml` |
| `pool` | всё из `gateway` и HAProxy с PROXY protocol v2 перед шлюзами |
| `observability` | зарезервирован под Prometheus, Grafana, Tempo |
| `chaos` | зарезервирован под вспомогательные сервисы хаос-сценариев |

В базовом профиле сервисы ходят в Redis и PgBouncer через Toxiproxy (`toxiproxy:6379`, `toxiproxy:5432`), поэтому сбои сети можно внести в любой момент. Код сервисов не знает ни о шлюзе, ни о Toxiproxy: все адреса задаются переменными `REDIS_ADDR` и `DATABASE_URL` (NFR-01).

Экземпляры шлюза пока запускаются в топологии пула (идентификация по PROXY v2) и не ждут зависимостей: блок `depends_on` у них закомментирован и включается вместе со сборкой шлюза.

## Сервисы и порты

На хост публикуются только порты, нужные человеку, и только на `127.0.0.1`.

| Сервис | Адрес в сети стенда | Порт на хосте |
|---|---|---|
| `redis-master`, `redis-replica` | `:6379` | – |
| `sentinel-1..3` | `:26379`, мастер `mymaster` | – |
| `postgres-primary`, `postgres-replica` | `:5432`, БД `demo` | – |
| `pgbouncer` | `:6432`, `pool_mode=transaction`, `max_prepared_statements=200`, `auth_query` | – |
| `toxiproxy` | прокси `redis` `:6379`, `postgres` `:5432`, API `:8474` | 8474 |
| `minio` | S3 `:9000`, бакет `rubicon-audit` с версионированием | консоль 9001 |
| `inventory-a`, `inventory-b` | `:8080` | 8081, 8082 |
| `manual-a`, `manual-b` | `:8080` | 8083, 8084 |
| `billing-a`, `billing-b` | `:8080` | 8085, 8086 |
| `gateway-1`, `gateway-2` | RESP `:6380`, PostgreSQL `:6433`, ops `:9090` | – |
| `haproxy` | `:6379`, `:5432`, статус `:8404` | – |

Доступ к хранилищам – через `docker compose exec`, например:

```
docker compose -f deploy/compose/compose.yaml exec postgres-primary psql -U postgres -d demo
docker compose -f deploy/compose/compose.yaml exec sentinel-1 redis-cli -p 26379 sentinel masters
```

## Учётные записи

Redis (ACL, пользователь `default` выключен): `rubicon_gateway` – все команды и ключи, для шлюза; `app` – прикладной пользователь только для базовой линии (без `@admin` и `@dangerous`), через шлюз сервис его не использует; `replica` и `sentinel` – служебные; `probe` – `PING` и `INFO` для healthcheck. `maxmemory-policy noeviction`, `appendonly yes`.

PostgreSQL (создаются init-скриптами в `postgres/initdb`):

- роли из `docs/contracts.md`: `rubicon_owner` (с правом `CREATE` на БД `demo` – для схемы `fence`), `rubicon_gateway`, `rubicon_control` (`SELECT` и `TRIGGER` на таблицах демо), `rubicon_exporter`, `rubicon_auditor`;
- прикладные роли `app_inventory`, `app_billing` и `app_manual` (эталон с ручным fencing вынесен в отдельную роль, чтобы правила защиты `app_inventory` его не касались);
- `demo_admin` – владелец таблиц демо, от него работает `checker`;
- `pgbouncer_auth` – чтение паролей через `pgbouncer.get_auth` (`auth_query`); суперпользователи и `replicator` через PgBouncer не проходят.

Таблицы: `accounts(id, balance)`, `inventory(sku, qty, version)`, `orders(id, account_id, amount, created_at)`, журнал резервирований `reservations` и `checker_baseline`. Столбец `inventory.version` нужен только ручному fencing.

## Схема fence

Init-скрипты схему `fence` не создают. Её создают миграции из `sql/migrations` (формат goose): в профилях `gateway` и `pool` сервис `fence-migrate` до запуска шлюза применяет разделы `-- +goose Up` всех файлов по порядку от имени суперпользователя (миграции сами создают роли и переключаются на `rubicon_owner`), каждый в своей транзакции, и записывает применённые версии в `stand.migrations`. Миграции без транзакции (`-- +goose NO TRANSACTION`) этот способ не поддерживает.

## Сценарии сбоев

Скрипты в `bench/faults` (подробно – в его README):

| Сценарий | Команда |
|---|---|
| заморозка контейнера | `bench/faults/pause.sh inventory-a 40` |
| SIGSTOP основного процесса | `bench/faults/sigstop.sh billing-a 40` |
| задержка, зависание, сброс соединений | `bench/faults/toxic.sh latency redis 500`, `timeout postgres 0`, `reset redis`, `clear` |
| переключение Redis | `bench/faults/sentinel-failover.sh` |
| переключение PostgreSQL на реплику | `bench/faults/pg-promote.sh` |

## Как проверить

```
make -C demo violation RUNS=3        # три прогона подряд: violations > 0
make demo-manual-fencing             # violations = 0
make demo-billing-violation          # то же для Redisson
go test -tags integration -run TestBaselineStaleWrite ./test/e2e/
```

Интеграционный тест поднимает стенд под отдельным именем проекта со свободными портами и коротким сроком блокировки (5 с, пауза 10 с), прогоняет три сценария и удаляет стенд вместе с томами.
