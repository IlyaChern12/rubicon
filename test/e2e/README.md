# test/e2e

Сквозные тесты на стенде `deploy/compose`. Нужен Docker с Compose v2.

- `baseline_test.go` (тег `integration`) – базовая линия без шлюза: сценарий запоздалой записи для redsync и Redisson даёт нарушения, эталон с ручным fencing – нет.
- `*_e2e_test.go` (тег `e2e`) – шлюз в топологиях sidecar и пула.
- `stand` – обвязка стенда: `docker compose` под своим именем проекта, публикация соответствий, запуск `scenario` и `checker`, Toxiproxy, переключение Sentinel.
- `demo` – `make demo`.

| Тест | Что проверяет |
|---|---|
| `TestE2E_TargetScenario` | FR-04, NFR-02: A засыпает дольше срока, B захватывает и пишет, запоздалая запись A отклонена (409, `rubicon:`), `checker` – 0 нарушений, в `fence_violation` запись `missing_epoch`; redsync и Redisson |
| `TestE2E_ObserveMode` | FR-07: в режиме `observe` обе записи проходят, нарушение журналируется |
| `TestE2E_Bypass` | FR-13: учётные данные сервиса не открывают PostgreSQL, PgBouncer и Redis; запись в обход шлюза отклоняется (`missing_via`) |
| `TestE2E_NoCodeChange` | NFR-01: сервисы за шлюзом – те же образы, что в базовой линии, отличаются только адреса и пароли |
| `TestE2E_RedisDown` | NFR-06: Redis недоступен – в `protect` запись отклоняется (`lock_service_unavailable`), в `observe` проходит, в журнале шлюза `fail_closed` |
| `TestE2E_SentinelFailover` | FR-11, NFR-10: переключение под нагрузкой, поколение растёт, эпохи после переключения новее, данные согласованы, ключ под нагрузкой доступен не позже чем через 30 с |
| `TestE2E_MasterKilled` | NFR-10: SIGKILL мастеру Redis под нагрузкой, ключ доступен не позже чем через 30 с |
| `TestE2E_GatewayKilled` | NFR-10: реплика пула убита посреди транзакции – откат, сервисы восстанавливаются через HAProxy за 10 с |
| `TestE2E_AllGatewaysDown` | без шлюзов запоздалая запись не проходит вообще |

Запуск:

```
make test-e2e                                        # полные длительности: TTL 41 с, пауза 60 с
E2E_LOCK_TTL=5s E2E_PAUSE=8s make test-e2e           # быстрый прогон
E2E_KEEP=1 E2E_PROJECT=rubicon-e2e make test-e2e     # оставить стенд и переиспользовать его
```

Проект по умолчанию – `rubicon-e2e-gw`, порты на хосте выбираются свободные, после прогона стенд удаляется с томами (`down -v`). `E2E_VERBOSE=1` печатает команды docker.
