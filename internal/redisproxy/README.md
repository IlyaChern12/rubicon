# internal/redisproxy

Прокси Redis в шлюзе: принимает соединения сервисов, пересылает команды в мастер Redis и переписывает захват блокировки в Lua-скрипт с эпохой (FR-01, FR-02), продлевает `PX` только в большую сторону (FR-08) и отвечает клиенту в формате исходной команды.

Устройство:

- одно соединение с Redis на каждое клиентское, без мультиплексирования; сторона команд и сторона ответов связаны очередью, поэтому порядок ответов в конвейере сохраняется, даже когда шлюз переписал команду или ответил сам;
- при установке соединения шлюз выполняет `AUTH` пользователем `rubicon_gateway`, `INFO replication` (проверка `role:master` и `master_replid`), `SCRIPT LOAD` своих скриптов и получает поколение для `master_replid`;
- захват выполняется только на соединении с проверенным мастером, известным `master_replid` и полученным поколением, совпадающими с текущими у `GenerationSource`; иначе клиент получает `-TRYAGAIN` (docs/contracts.md, раздел 3). После `READONLY` мастер проверяется снова; соединение со сменившимся мастером закрывается, и клиент переподключается через Sentinel (`SentinelDialer`);
- скрипт дополнительно сравнивает поколение с записанным в `fence:{T}:holder` и отказывает, если другая реплика шлюза уже видела более новое;
- `AUTH` и `HELLO ... AUTH` проверяются на шлюзе по `ClientAuth` и в Redis не пересылаются; `RESET` пересылается, после него шлюз снова аутентифицирует соединение с Redis;
- `MULTI`/`EXEC`: захват внутри транзакции отправляется как `EVAL`, результат переписывается в ответе `EXEC`; отказанная команда портит транзакцию (`EXECABORT`);
- `SUBSCRIBE`, `PSUBSCRIBE`, `SSUBSCRIBE`, `MONITOR` переводят сеанс в дословное копирование до конца; захват в этом режиме заменяется заведомо неверной командой, и клиент получает ошибку вместо захвата без эпохи;
- `EpochCache` (`MemoryCache`) хранит эпохи клиента до истечения срока; в sidecar его читает прокси PostgreSQL, в пуле – только как подсказку ключей (docs/contracts.md, раздел 6);
- журнал: `lock_acquired`, `lock_extended`, `lock_released`; метрики `rubicon_redis_commands_total`, `rubicon_lock_ops_total`, `rubicon_proxy_added_latency_seconds`; время удержания – `HoldObserver`;
- `ReleaseLog` помнит недавние освобождения и после смены поколения завершает на новом мастере те, что потерялись при переключении (ADR 0015); без него такая блокировка ждёт конца срока;
- недоступность Redis сообщается в `HealthState`; клиент в этот момент видит обрыв соединения, как при недоступном Redis.

Ограничения: push-сообщения RESP3 на обычном соединении (например, `CLIENT TRACKING`) доставляются вместе со следующим ответом; продление и освобождение внутри `MULTI` не отражаются в кэше эпох (запись истекает по сроку). Нераспознанные скрипты считаются только в `rubicon_redis_commands_total{cmd="EVAL"|"EVALSHA"}`.

Проверка:

```
go test -race ./internal/redisproxy/
go test -race -tags integration -run 'FR|NFR|Refused|ReleaseReplay' ./internal/redisproxy/   # Docker: Redis 7, Sentinel, Toxiproxy
go test -run '^$' -bench BenchmarkGetSet ./internal/redisproxy/
```

Интеграционные тесты: `TestFR01_ProxyMatchesDirect` (redsync и скрипты Redisson через прокси и напрямую дают одинаковые ответы), `TestFR02_ThousandAcquiresThroughRestartingProxies`, `TestFR08_PXOnlyIncreases`, `TestFR11_SentinelFailoverUnderLoad`, `TestReleaseReplay*`, `TestNFR06_RedisCutByToxiproxy`, `TestFR13_GatewayCredentials`.
