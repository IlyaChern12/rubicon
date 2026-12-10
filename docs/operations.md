# Эксплуатация шлюза

Как запустить `rubicon`, чем он настраивается, в каких топологиях работает и что происходит при отказах. Устройство – в `docs/architecture.md`, контракты – в `docs/contracts.md`.

## Демонстрация

```
make demo                                           # целевой сценарий: срок 41 с, пауза 60 с
make demo DEMO_ARGS="-ttl 5s -pause 8s"             # то же быстрее
make demo DEMO_ARGS="-mode observe"                 # режим observe: запись проходит, нарушение в журнале
make demo DEMO_ARGS="-down"                         # убрать стенд после прогона
```

Нужны Docker с Compose v2 и Go. Первый запуск собирает образы, дальше стенд поднимается меньше чем за минуту. Сценарий выполняется дважды – без шлюза и со шлюзом, на одних и тех же образах. Итог выглядит так:

```
Without Rubicon (redsync, direct to Redis and PostgreSQL)
  B's write:        accepted (HTTP 200)
  A's late write:   accepted (HTTP 200)
  checker:          2 violations (serial_reservations=1, stock_conservation=1)

With Rubicon (protect mode, sidecar gateway)
  B's write:        accepted (HTTP 200)
  A's late write:   rejected (HTTP 409): rubicon: write rejected (missing_epoch) for lock key lock:sku:sku-1
  checker:          0 violations
```

Перед прогоном без шлюза `make demo` снимает триггеры с таблиц демо, перед прогоном со шлюзом публикует соответствия и ставит триггеры. После демо таблицы остаются под защитой, поэтому `make demo-violation` на том же стенде получит отказ `missing_via` – сначала уберите стенд: `docker compose -f deploy/compose/compose.yaml --profile "*" down -v`.

## Запуск

```
rubicon --config /etc/rubicon/rubicon.yaml
rubicon --version
rubicon --healthcheck --ops-addr 127.0.0.1:9090     # для healthcheck контейнера
rubicon --scram-verifier < password.txt             # строка для списка клиентов
```

До запуска шлюза в базе должна быть схема `fence` (`sql/migrations`).

1. Первым открывается ops-адрес: `/healthz`, `/readyz`, `/metrics`.
2. Шлюз ждёт Redis, поколение мастера и PgBouncer; раз в 5 секунд пишет в лог, чего не хватает.
3. Открываются слушатели RESP и PostgreSQL, `/healthz` и `/readyz` отвечают 200.

| Адрес | 200 | 503 |
|---|---|---|
| `/healthz` | оба слушателя принимают соединения | слушатели ещё не открыты или закрыты |
| `/readyz` | Redis и PgBouncer доступны, поколение известно | `redis unavailable`, `no generation`, `pgbouncer unavailable`, `starting`, `draining` |

Балансировщику нужен `/healthz`, а не `/readyz`: при отказе Redis шлюз должен остаться в пуле и отклонять записи с понятной причиной, а чтение – пропускать.

По SIGTERM и SIGINT шлюз переводит `/readyz` в 503, ждёт `RUBICON_DRAIN_DELAY`, даёт транзакциям PostgreSQL завершиться в пределах `limits.shutdown_timeout` и только потом рвёт соединения с Redis – проверка перед COMMIT должна успеть выполниться.

## Конфигурация

Основные параметры – `rubicon.yaml` (образец `configs/rubicon.example.yaml`), любой переопределяется переменной `RUBICON_*`. Сверх этого шлюз читает из окружения:

| Переменная | Значение | По умолчанию |
|---|---|---|
| `RUBICON_POSTGRES_CLIENT_USERLIST` | файл с SCRAM-верификаторами, с которыми сервисы входят в шлюз | – |
| `RUBICON_POSTGRES_CLIENT_PASSWORD_<РОЛЬ>` | то же паролем, для стенда | – |
| `RUBICON_POSTGRES_BACKEND_CREDENTIALS` | файл с паролями, с которыми шлюз входит в PgBouncer | – |
| `RUBICON_POSTGRES_BACKEND_PASSWORD_<РОЛЬ>` | то же переменной | – |
| `RUBICON_REDIS_CLIENT_USERNAME`, `RUBICON_REDIS_CLIENT_PASSWORD` | что сервис предъявляет шлюзу в AUTH | без проверки |
| `RUBICON_VIA_SECRET` | ключ подписи `fence.via` | случайный на процесс |
| `RUBICON_POLICY_REFRESH_INTERVAL` | период чтения защищаемых таблиц | `5s` |
| `RUBICON_TTL_REFRESH_INTERVAL` | период чтения `fence.ttl_recommendation` | `30s` |
| `RUBICON_DRAIN_DELAY` | пауза между 503 на `/readyz` и закрытием слушателей | `0s` |
| `RUBICON_RELEASE_REPLAY_WINDOW` | сколько помнить освобождения, чтобы повторить потерянные после смены мастера (ADR 0015); `0s` выключает, на стенде `30s` | `0s` |
| `RUBICON_REDIS_ADDR_MAP` | замена адресов мастера, которые называет Sentinel: `host:port=host:port,...` | – |

`<РОЛЬ>` – имя роли прописными буквами: `APP_INVENTORY` для `app_inventory`. Роль с учётными данными клиента без пароля бэкенда – ошибка запуска.

Пароли клиента и бэкенда разные: сервис знает только пароль шлюза и не может подключиться к хранилищу напрямую (FR-13).

## Топологии

**Sidecar** – основная. Шлюз стоит в одном сетевом пространстве с экземпляром сервиса, сервис ходит на `127.0.0.1:6380` и `127.0.0.1:6433`. `ClientID` – `RUBICON_CLIENT_ID`, уникальный для экземпляра. Эпохи берутся из кэша процесса.

**Пул** – резервная. Реплики за HAProxy с PROXY protocol v2:

```yaml
client_identity:
  mode: proxy-protocol
  trusted_proxies: [10.0.0.0/8]
listeners:
  redis:
    proxy_protocol: true
  postgres:
    proxy_protocol: true
```

`ClientID` – адрес источника, эпохи читаются из `fence:{T}:holder`, потому что захватить блокировку клиент мог через другую реплику. В `trusted_proxies` должны быть только балансировщики. HAProxy распределяет по адресу источника: оба соединения клиента попадают на одну реплику, и ключи для чтения `holder` она знает сама.

Переход с sidecar на пул меняет `ClientID`, и блокировка, взятая через sidecar, через пул не подтвердится: записи под ней отклоняются, сервис захватывает её заново по истечении срока. У соединения с Redis второго адреса нет, поэтому второй хост в DSN сохраняет сервису чтение, а записи под блокировкой ждут возврата sidecar.

## Режимы

Режим задаётся для соответствия, а не для шлюза.

- `observe` – нарушение записывается в `fence.fence_violation`, запись проходит.
- `protect` – запись отклоняется с `40001`, сообщение начинается с `rubicon:`, в `DETAIL` – JSON с причиной, ключом и эпохами. Сервису достаточно обработать ошибку сериализации.

```sql
SELECT violation_id, lock_key, reason, stage, mode, client_id
FROM fence.fence_violation ORDER BY violation_id DESC LIMIT 20;
```

## Отказы

| Отказ | Поведение | Восстановление | Проверка |
|---|---|---|---|
| Экземпляр сервиса остановился дольше срока блокировки | `protect` – запоздалая запись отклонена, `observe` – записана в журнал | не требуется | `TestE2E_TargetScenario`, `TestE2E_ObserveMode` |
| Redis недоступен | `protect` – `lock_service_unavailable`, `observe` – запись проходит с событием `fail_closed`; чтение работает | само после возврата Redis | `TestE2E_RedisDown` |
| Смена мастера Redis | новое поколение из PostgreSQL, эпохи старше прежних; кэш эпох очищается | само; освобождения, потерянные при переключении, шлюз повторяет на новом мастере, если задано `RUBICON_RELEASE_REPLAY_WINDOW`, иначе такая блокировка занята до конца срока | `TestE2E_SentinelFailover`, `TestE2E_MasterKilled` |
| Отказ реплики пула | транзакция откатывается, HAProxy переводит соединения на другую реплику | до 10 с | `TestE2E_GatewayKilled` |
| Отказ sidecar и пула | сервис не может ни захватить блокировку, ни записать; запоздалые записи не проходят | после возврата шлюза | `TestE2E_AllGatewaysDown` |
| Обход шлюза | пароль сервиса не подходит к хранилищу; с утёкшим паролем роли запись отклоняет триггер (`missing_via`) | – | `TestE2E_Bypass` |
| PgBouncer или PostgreSQL недоступен | `/readyz` – 503, новые сеансы PostgreSQL получают ошибку, обход защиты невозможен | само | не проверяется сквозным тестом |

## Наблюдение

- `rubicon_fail_closed` = 1 дольше нескольких секунд – шлюз отклоняет записи, смотрите доступность Redis и `/readyz`;
- рост `fence_violation` с `missing_via` – кто-то пишет мимо шлюза;
- сообщение `waiting for storages` в логе – чего шлюзу не хватает для запуска.

События аудита пока пишутся в лог (`event_type`).
