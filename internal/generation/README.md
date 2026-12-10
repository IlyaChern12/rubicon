# internal/generation

Поколения эпох (FR-11, ADR 0003).

- `Tracker` выдаёт поколение для `master_replid` через `Store` (`fence.next_generation`) и публикует текущее (`Current`); текущее только растёт: старый `master_replid` получает своё старое поколение и текущим не становится. Смена поколения – метрика `rubicon_generation`, событие `generation_changed` и обработчики `OnChange` (шлюз очищает кэш эпох).
- `PGStore` – `SELECT fence.next_generation($1)` под ролью `rubicon_gateway`.
- `Watcher` читает `INFO replication` мастера раз в `generation_poll_interval` и сразу после события Sentinel `+switch-master`. Он только ускоряет обнаружение: каждое соединение прокси само проверяет мастер перед захватом.

Связывание с прокси: `Tracker` реализует `redisproxy.GenerationSource`.

Проверка:

```
go test -race ./internal/generation/
go test -race -tags integration ./internal/generation/   # PostgreSQL в Docker, заглушка функции в testdata
```
