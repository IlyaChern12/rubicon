# demo

Демо-сервисы, на которых проверяется Rubicon, и инструменты сценария «пауза – истечение – захват другим – запоздалая запись» (FR-04).

| Каталог | Что это |
|---|---|
| `inventory-redsync` | Go, redsync: `POST /reserve?sku=<sku>` – блокировка `lock:sku:<sku>`, чтение `qty`, пауза, запись `qty-1`, освобождение |
| `billing-redisson` | Java 21, Spring Boot 3, Redisson: `POST /debit?account=<id>&amount=<n>` – блокировка `lock:account:<id>`, списание с баланса |
| `manual-fencing` | Go, эталон: тот же сценарий, что `inventory-redsync`, но блокировка выдаёт fencing-токен, а запись условная (`WHERE version < token`) |
| `checker` | сверка инвариантов, печатает число нарушений в JSON |
| `scenario` | драйвер сценария: два экземпляра одного сервиса, A засыпает дольше срока блокировки, B захватывает и пишет |
| `internal` | общий код: распределения пауз, чтение окружения, HTTP, логика резервирования, инварианты |

Go-сервисы – отдельный модуль (`demo/go.mod`), чтобы зависимости демо не попадали в модуль шлюза. Java-сервис собирается Maven внутри многоэтапного `Dockerfile`, локальная JDK не нужна.

## Чем сервисы не отличаются от настоящих

Сервисы ничего не знают о шлюзе: адреса Redis и PostgreSQL – только из `REDIS_ADDR` и `DATABASE_URL`, учётные данные – из `REDIS_USERNAME`, `REDIS_PASSWORD` и URL базы (NFR-01). Чтение выполняется отдельно от транзакции записи: сервис полагается на блокировку, а не на базу, как и типичный код с распределённой блокировкой.

## Паузы

Между чтением и записью сервис может остановиться. Параметры одинаковы для Go и Java:

| Переменная | Значение |
|---|---|
| `PAUSE_DIST` | `none`, `fixed`, `exponential`, `lognormal`, `pareto` |
| `PAUSE_PROBABILITY` | вероятность паузы для одной операции |
| `PAUSE_FIXED` | пауза `fixed` |
| `PAUSE_MEAN` | среднее `exponential` |
| `PAUSE_MEDIAN`, `PAUSE_SIGMA` | медиана и σ `lognormal` |
| `PAUSE_SCALE`, `PAUSE_ALPHA` | x_m и α `pareto` |
| `PAUSE_MAX` | верхняя граница одной паузы |
| `PAUSE_SEED` | seed генератора; без него берётся из часов и пишется в лог при старте |

Параметр запроса `pause=<duration>` заменяет выбранную паузу для одного запроса – так драйвер сценария останавливает только экземпляр A. Каждая пауза пишется в лог JSON-записью `pause` с полями `lock_key`, `source`, `planned_ms`, `duration_ms`.

Другие переменные: `LOCK_TTL` (срок блокировки, по умолчанию 30 с), `LOCK_WAIT` (сколько ждать занятую блокировку), `LOCK_RETRY_DELAY`, `INSTANCE_ID`, `HTTP_ADDR`; у Java-сервиса `REDISSON_WATCHDOG=true` включает watchdog (блокировка без срока продлевается, пока жива JVM: программная пауза её не теряет, остановка процесса через `bench/faults/sigstop.sh` теряет).

## Инварианты checker

| Инвариант | Что значит нарушение |
|---|---|
| `stock_conservation` | начальный остаток минус число резервирований в журнале не равен конечному – потерянное обновление |
| `serial_reservations` | два резервирования одного SKU начались с одного и того же `qty` – критические секции пересеклись |
| `non_negative_stock` | остаток ушёл ниже нуля |
| `balance_conservation` | начальный баланс минус сумма заказов не равен конечному |
| `non_negative_balance` | баланс ушёл ниже нуля |

`violations` – сумма по всем инвариантам, поэтому одно потерянное обновление в сценарии redsync даёт 2 (разрыв и пересечение), в сценарии Redisson – 1.

## Запуск

```
make demo-violation              # из корня: redsync без защиты, violations > 0
make demo-manual-fencing         # ручной fencing, violations = 0
make demo-billing-violation      # Redisson без защиты
make -C demo violation RUNS=3    # несколько прогонов подряд
make -C demo violation PAUSE=45s
```

Вручную, на поднятом стенде:

```
docker compose -f deploy/compose/compose.yaml --profile base run --rm scenario \
  -kind inventory -a http://inventory-a:8080 -b http://inventory-b:8080 -pause 60s -expect violations
docker compose -f deploy/compose/compose.yaml run --rm checker reset -inventory sku-1=10 -accounts 42=1000
docker compose -f deploy/compose/compose.yaml run --rm checker verify
```

## Проверка

```
make demo-lint demo-test                     # из корня: линтер и модульные тесты модуля demo
make -C demo test-integration                # store и checker на PostgreSQL с init-скриптами стенда
docker build demo/billing-redisson           # сборка Java-сервиса вместе с тестами JUnit
```
