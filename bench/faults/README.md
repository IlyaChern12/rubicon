# bench/faults

Скрипты внесения сбоев на стенде `deploy/compose` (NFR-06, NFR-10). Работают с хоста, нужен только Docker; стенд выбирается переменными `COMPOSE_FILE` и `COMPOSE_PROJECT_NAME` (по умолчанию тот же, что у `make compose-up`). Их используют хаос-сценарии `bench/chaos` и эксперименты.

| Скрипт | Сбой |
|---|---|
| `pause.sh SERVICE SECONDS` | `docker pause` – все процессы контейнера заморожены, соединения открыты, ответов нет; похоже на долгую паузу GC |
| `sigstop.sh SERVICE SECONDS` | SIGSTOP основному процессу, затем SIGCONT; останавливает и watchdog Redisson |
| `toxic.sh latency PROXY MS [JITTER]` | задержка ответов через Toxiproxy |
| `toxic.sh timeout PROXY MS` | соединение перестаёт передавать данные; `0` – до снятия токсина |
| `toxic.sh reset PROXY [MS]` | разрыв соединений с RST (`reset_peer`) |
| `toxic.sh down PROXY`, `up PROXY` | прокси выключен или включён – отказ хранилища целиком |
| `toxic.sh clear [PROXY]`, `list` | снять токсины, показать состояние |
| `sentinel-failover.sh [TIMEOUT]` | `SENTINEL FAILOVER`, ожидание, пока все три Sentinel назовут нового мастера |
| `pg-promote.sh` | остановка ведущего PostgreSQL, `pg_promote()` на реплике, PgBouncer переключается на неё |

`PROXY` – `redis` или `postgres`. Скрипты `pause.sh` и `sigstop.sh` возвращают процесс в работу и при прерывании (Ctrl-C).

Ограничения стенда:

- в профиле `base` сервисы ходят в Redis через Toxiproxy, который всегда смотрит на `redis-master`; после `sentinel-failover.sh` за переключением следуют только клиенты Sentinel (шлюз). Повторный запуск возвращает мастер обратно;
- после `pg-promote.sh` прежний ведущий остаётся остановленным, а `checker`, `scenario` и `fence-migrate` по-прежнему обращаются к `postgres-primary`; исходная топология восстанавливается пересозданием стенда (`make compose-down`).

Пример: настоящая заморозка владельца дольше срока блокировки вместо программной паузы.

```
curl -s -X POST 'http://127.0.0.1:8081/reserve?sku=sku-1&pause=5s' &
sleep 1; bench/faults/pause.sh inventory-a 40
```
