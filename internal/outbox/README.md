# internal/outbox

Выгрузка журнала аудита из `fence.outbox_event` в S3 (MinIO) без потерь и дублей (FR-09). Решение и его обоснование – ADR 0013.

## Экспортёр

`Exporter` работает в два шага, оба под ролью `rubicon_exporter`:

1. `Claim`: `SELECT id … WHERE exported_at IS NULL AND batch IS NULL ORDER BY id LIMIT n FOR UPDATE SKIP LOCKED`, в выбранные строки записывается имя пачки – ключ объекта `events/ГГГГ/ММ/ДД/ЧЧ/<первый id>_<последний id>.jsonl.zst`, транзакция фиксируется.
2. `Finish`: advisory-блокировка по имени пачки, чтение её строк, PUT с `If-None-Match: *`, `UPDATE … SET exported_at` и фиксация в той же транзакции.

Если экспортёр упал после шага 1, пачку доделывает `Recover` любой реплики (при запуске и раз в `RecoverInterval`): строки и ключ те же, объект совпадает байт в байт. Ответ 412 на PUT значит, что объект записала прошлая попытка; экспортёр читает его и сравнивает распакованное содержимое (`s3store.PutOnce`).

Формат объекта – JSON Lines по схеме `api/schemas/event.v1.json`, сжатие zstd. У записи `write_accepted` в `details.before_image` – ключ слепка строки (пакет `internal/snapshot`).

`RunLoop` повторяет шаги: сразу, пока есть работа; через `PollInterval`, когда очередь пуста; с экспоненциальной задержкой и джиттером после ошибки. Ограничение скорости – `rate.Limiter` по числу событий. Шаг, начатый до сигнала остановки, доводится до конца (в пределах `StepTimeout`), чтобы записанный объект успел получить отметку.

Пакеты:

- `s3store` – клиент S3 (minio-go): `PutIfAbsent` в режимах `header` (`If-None-Match: *`), `stat` (HEAD перед PUT) и `auto` (проба при запуске), `Get`, `List`, сжатие zstd;
- `s3test` – MinIO в testcontainers с образом из `deploy/compose/compose.yaml`.

## Журнал шлюза

`Sink` – реализация `journal.Sink` для шлюза. Она пишет события, которые шлюз видит вне транзакций PostgreSQL (`lock_acquired`, `lock_extended`, `lock_released`, `generation_changed`, `fail_closed`, `config_applied`), в `fence.outbox_event` через `fence.append_events(jsonb)` под ролью `rubicon_gateway`. События записей (`txn_entered`, `write_*`, `precommit_rollback`) пишет сам PostgreSQL, `Sink` их пропускает, чтобы они не появлялись дважды; функция их тоже не примет.

```go
sink, err := outbox.NewSink(gatewayPool, outbox.SinkConfig{}, logger, registry)
go sink.Run(ctx) // при отмене ctx дописывает очередь в пределах WriteTimeout
// sink передаётся в redisproxy и pgproxy как journal.Sink
```

`Emit` не ждёт базу: событие кладётся в ограниченную очередь (`QueueSize`, по умолчанию 8192), `Run` пишет пачками до `BatchSize` (256) или раз в `FlushInterval` (200 мс), каждая пачка – до `Attempts` (3) попыток. Если очередь полна или все попытки не удались, события отбрасываются: это не путь корректности, но потери считаются в `rubicon_journal_events_dropped_total{reason="queue_full"|"write_failed"}`, записанные – в `rubicon_journal_events_written_total`. Id события (UUIDv7) задаёт шлюз, поэтому повтор после потерянного ответа не создаёт дубль (`ON CONFLICT (id) DO NOTHING`).

```yaml
- alert: RubiconJournalDropped
  expr: increase(rubicon_journal_events_dropped_total[10m]) > 0
  labels: {severity: info}
```

## Чтение журнала

- `ReadEvents` – события из `fence.outbox_event` по фильтру (время, тип, ключ, продолжение после id), выгруженные и нет; на нём построен `rubiconctl audit tail`.
- `ExportRange` – события интервала из объектов S3 в JSON Lines; читаются только объекты часов интервала и `lookback` до него. На нём построен `rubiconctl audit export`.

## Метрики и алерты

| Метрика | Тип | Смысл |
|---|---|---|
| `rubicon_outbox_lag_seconds` | gauge | возраст старейшего невыгруженного события (контракт) |
| `rubicon_outbox_batch_events` | histogram | событий в одном объекте |
| `rubicon_outbox_exported_total{kind}` | counter | выгружено строк, `kind` = `events` или `before_images` |
| `rubicon_outbox_s3_errors_total{op}` | counter | ошибки S3, `op` = `put` или `get` |

Правила для Prometheus (передаются в `deploy/observability`):

```yaml
- alert: RubiconOutboxLag
  expr: rubicon_outbox_lag_seconds > 300
  for: 5m
  labels: {severity: warning}
  annotations:
    summary: Журнал аудита не выгружается в S3 больше 5 минут
- alert: RubiconOutboxS3Errors
  expr: increase(rubicon_outbox_s3_errors_total[10m]) > 0 and on() rubicon_outbox_lag_seconds > 60
  labels: {severity: warning}
```

## Замеры

Интеграционные тесты `cmd/rubicon-exporter` (Apple M-серия, Docker Desktop, PostgreSQL 17.12 и MinIO в контейнерах, бинарник с `-race`), 10 000 событий в outbox до запуска:

| Пачка | Время, включая запуск процесса | Событий в секунду | Объектов | Байт на событие (zstd) |
|---|---|---|---|---|
| 100 | 1,9 с | ≈ 5 300 | 100 | 32 |
| 500 | 1,0 с | ≈ 10 300 | 20 | 30 |

Задержка от вставки до выгрузки при потоке 500 событий в секунду: при `-poll-interval 1s` p50 0,52 с, p99 1,03 с; при `100ms` p50 0,06 с, p99 0,12 с. При SIGKILL экспортёров в случайные моменты (15 убийств за прогон, 9 пачек доделал `Recover`) все 10 000 событий оказались ровно в одном объекте.

## Проверка

```
go test -race ./internal/outbox/...
go test -race -tags integration ./internal/outbox/... ./cmd/rubicon-exporter/   # Docker: PostgreSQL 17, MinIO
```

Интеграционные тесты: `TestJournalSinkToOutbox`, `TestAppendEventsGuards`, `TestFR09_ExportedOnce` (убийства процессов), `TestFR09_GracefulShutdown`, `TestFR09_TwoReplicasExportOnce`, `TestFR09_CrashBetweenPutAndCommit`, `TestFR09_RecoverAfterCrash`, `TestFR09_S3Unavailable`, `TestFR09_BeforeImageLinked`, `TestConditionalWriteSupported`. Если Docker Hub отвечает 429, задайте `DOCKER_HUB_REGISTRY=mirror.gcr.io`.
