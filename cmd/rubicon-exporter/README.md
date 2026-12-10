# cmd/rubicon-exporter

Экспортёр журнала аудита: выгружает `fence.outbox_event` и `fence.before_image` в S3 (MinIO) пачками с идемпотентными ключами (FR-09, ADR 0013). Реплик может быть несколько: пачки не пересекаются, брошенные пачки доделывает любая реплика.

## Запуск

```
RUBICON_PG_DSN='postgres://rubicon_exporter:...@pgbouncer:6432/app' \
RUBICON_S3_ENDPOINT=minio:9000 RUBICON_S3_ACCESS_KEY=... RUBICON_S3_SECRET_KEY=... \
rubicon-exporter
```

Каждый флаг задаётся и переменной `RUBICON_<ФЛАГ>` (дефисы – подчёркивания), флаг командной строки главнее. Ключи S3 лучше передавать только через окружение.

| Флаг | По умолчанию | Назначение |
|---|---|---|
| `-pg-dsn` | – | строка подключения роли `rubicon_exporter` |
| `-s3-endpoint`, `-s3-bucket` | –, `rubicon-audit` | S3 как `host:port` и бакет |
| `-s3-access-key`, `-s3-secret-key`, `-s3-region`, `-s3-secure` | | доступ к S3 |
| `-s3-conditional` | `auto` | `header` (`If-None-Match: *`), `stat` (HEAD перед PUT) или проба при запуске |
| `-events-prefix`, `-before-image-prefix` | `events/`, `before-images/` | префиксы ключей |
| `-batch-size`, `-image-batch-size` | 500, 100 | размер пачки событий и слепков |
| `-poll-interval` | 1s | пауза, когда выгружать нечего |
| `-recover-interval` | 30s | как часто доделываются брошенные пачки |
| `-lag-interval` | 5s | как часто обновляется `rubicon_outbox_lag_seconds` |
| `-max-backoff` | 30s | предел задержки между повторами после ошибок |
| `-max-events-per-second` | 0 | ограничение скорости, 0 – без ограничения |
| `-ops-addr` | `:9092` | `/healthz`, `/readyz`, `/metrics` |

`/readyz` отвечает 200 после того, как PostgreSQL и бакет доступны; до этого экспортёр повторяет подключение. По SIGTERM он перестаёт брать новые пачки, доводит начатую (в пределах `-shutdown-timeout`) и выходит с кодом 0.

## Проверка

```
go test -race ./cmd/rubicon-exporter/
go test -race -tags integration ./cmd/rubicon-exporter/   # Docker: PostgreSQL 17, MinIO
```

`TestFR09_ExportedOnce` запускает экспортёр отдельными процессами, по одному и по два, и убивает их SIGKILL в случайные моменты, пока outbox не опустеет; затем проверяет, что каждое из 10 000 событий ровно в одном объекте.
