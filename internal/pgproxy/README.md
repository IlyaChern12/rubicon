# internal/pgproxy

Слушатель протокола PostgreSQL в шлюзе. Клиент подключается к шлюзу вместо PgBouncer, шлюз аутентифицирует его по своим учётным данным, сам подключается к PgBouncer под той же ролью с паролем, известным только шлюзу (FR-13), и прозрачно пересылает простой и расширенный протокол. В начале каждой транзакции он вызывает `fence.enter` в том же пакете, что и первый оператор (FR-03), перед фиксацией проверяет блокировки в Redis (FR-05), а без доверенного сервиса блокировок отклоняет записи в защищаемые таблицы режима `protect` (NFR-06). Решения и проверенные допущения протокола – ADR 0010.

## Потоки сообщений

```
клиент ──Startup/SCRAM──▶ шлюз ──pgconn (пароль шлюза)──▶ PgBouncer ──▶ PostgreSQL
клиент ◀─ParameterStatus, BackendKeyData шлюза, ReadyForQuery─ шлюз
```

После входа сеанс – две горутины: клиентская читает сообщения клиента, решает, куда поставить вызов, и пишет в upstream; upstream-горутина читает ответы, вырезает ответы на сообщения шлюза и пишет клиенту. Между ними – очередь ожидаемых ответов (слоты). Вывод сбрасывается, когда во входном буфере больше ничего нет, поэтому конвейер клиента уходит одним пакетом.

### Простой протокол

```
клиент:   Query "BEGIN; UPDATE accounts ...; COMMIT"
upstream: Query "BEGIN;SELECT fence.enter('pod-a','{"lock:account:1":"1:2"}'::jsonb,'gw|nonce|hmac'); UPDATE accounts ...; COMMIT"
ответы:   C BEGIN, [T D C – вырезаются], C UPDATE 1, C COMMIT, Z
```

Вызов ставится перед первым оператором каждой транзакции строки (после `COMMIT` в середине строки начинается новая неявная транзакция). Перед `VACUUM` и подобными, а также перед первым `LOCK` или `DECLARE` вне блока вызов не ставится.

### Расширенный протокол

```
клиент:   Parse "" Bind "" Describe Execute "" Sync
upstream: Parse "" Bind "" Describe
          Parse rubicon_s_N "SELECT fence.enter($1, $2::jsonb, $3)"
          Bind rubicon_p_N  Close S rubicon_s_N  Execute rubicon_p_N  Close P rubicon_p_N
          Execute "" Sync
```

Вызов вставляется перед первым `Execute` транзакции, кроме `BEGIN`, управления транзакцией и операторов, запрещённых в блоке. Именованные оператор и портал шлюза не трогают безымянные клиента; оператор закрывается сразу после `Bind`.

## Источник эпох

`EpochSource` вызывается один раз на транзакцию, результат в прокси не кэшируется. В режиме пула нужен `HolderEpochSource`: эпоха берётся из `fence:{T}:holder`, только если поле `client` равно `ClientID` (контракт, раздел 6); кэш шлюза лишь подсказывает ключи (`KeyHinter`). В режиме sidecar источником может быть кэш эпох прокси Redis. Чтение хэша и PTTL – интерфейс `HolderReader`, его реализацию на Redis подключает сборка шлюза; на нём же построен `HolderLockChecker` для проверки перед фиксацией.

## Отказы

| Ситуация | protect | observe |
|---|---|---|
| `fence.enter` или триггер вернул 40001 | ошибка клиенту как есть; нарушение из `DETAIL` уходит в `ViolationRecorder` (асинхронно, ограниченная очередь, счётчик потерь `Dropped`) | – (нарушение пишет СУБД) |
| Redis недоступен или поколение не получено (`HealthState`), ошибка источника эпох | запись в защищаемую таблицу – `40001 rubicon: lock_service_unavailable`, событие `fail_closed` | запись проходит, событие `fail_closed` |
| Проверка перед фиксацией не прошла (`LockChecker`) | `COMMIT` заменяется на `ROLLBACK`, клиенту `40001 rubicon: precommit_lock_lost`, событие `precommit_rollback` | фиксация проходит, событие с `enforced=false` |

В автокоммите проверка перед фиксацией делается перед пересылкой записи (простой протокол – перед строкой, расширенный – перед `Execute`).

## Изоляция и ресурсы

`recover` на границе сеанса и каждой горутины; лимит сообщения (64 МиБ по умолчанию), лимит сеансов (отказ `53300`), таймауты входа и простоя. `Shutdown` перестаёт принимать соединения, закрывает простаивающие сеансы и ждёт, пока занятые дойдут до `ReadyForQuery 'I'`; по истечении контекста закрывает остальные. `CancelRequest` проксируется по таблице ключей: клиент получает `BackendKeyData` шлюза.

## Ограничения

- TLS к клиенту и к PgBouncer поддержан (`Config.TLS`, `PGConnector.TLS`), на стенде выключен.
- SCRAM channel binding (`SCRAM-SHA-256-PLUS`) через шлюз невозможен; пароли без SASLprep (только ASCII).
- Протокол 3.0; более новые версии понижаются через `NegotiateProtocolVersion`; репликационные соединения отклоняются.
- `ClientID`, эпохи и via передаются только печатным ASCII.
- Fast-path `FunctionCall` пересылается без вызова `fence.enter`.
- Таблицы без схемы в тексте ищутся в политике как `public.<имя>`.

## Метрики и трассы

`rubicon_pg_txn_total{result}` (на каждый `ReadyForQuery 'I'` после активной транзакции), `rubicon_proxy_added_latency_seconds{protocol="postgres"}` (время обработки сообщения клиента в шлюзе, включая обращения к Redis, без ожидания upstream), `rubicon_fence_violations_total{mode,reason}` (в `ViolationRecorder`). Спаны: `pgproxy.session`, дочерние `pgproxy.transaction` и `pgproxy.precommit_check`; `trace_id` транзакции попадает в события.

## Проверка

```
go test -race ./internal/pgproxy/                                  # модульные, без Docker
go test -race -tags integration ./internal/pgproxy/                # PostgreSQL 17 и PgBouncer 1.26 в testcontainers
RUBICON_PGBENCH=1 go test -tags integration -run Pgbench -v ./internal/pgproxy/
go test -run '^$' -fuzz FuzzSessionMessages -fuzztime 5m ./internal/pgproxy/
go test -run TestSessionGolden -update ./internal/pgproxy/         # перезаписать golden-файлы
```

Модульные тесты идут через настоящий pgconn против сценарного бэкенда (`fakepg_test.go`) и сверяют то, что получил upstream, с golden-файлами в `testdata/golden`. Интеграционные тесты используют заглушку схемы `testdata/fence_stub.sql` (правило А13, триггер с проверкой `fence.via`) до слияния настоящих миграций. Образ PostgreSQL – `postgres:17.12-alpine`, переопределяется `RUBICON_TEST_PG_IMAGE`; PgBouncer ставится из репозитория Alpine внутри того же образа.

## pgbench

Один прогон на ноутбуке (Docker Desktop, macOS), `pgbench -s 10 -c 8 -j 4 -T 15`, PostgreSQL 17 в контейнере, шлюз в процессе теста, без PgBouncer, таблицы pgbench не отображены (вызов `fence.enter` с пустыми эпохами в каждой транзакции). pgbench в контейнере ходит к обоим через `host.docker.internal`, поэтому шум сети Docker Desktop больше разницы; это проверка, что шлюз выдерживает нагрузку, а не измерение NFR-03 (оно – на стенде).

| Нагрузка | Напрямую, tps / мс | Через шлюз, tps / мс |
|---|---|---|
| select-only, simple | 1092 / 7,3 | 2108 / 3,8 |
| select-only, extended | 1186 / 6,7 | 945 / 8,5 |
| tpcb-like, simple | 146 / 54,8 | 129 / 62,0 |
| tpcb-like, extended | 119 / 67,4 | 76 / 105,8 |
