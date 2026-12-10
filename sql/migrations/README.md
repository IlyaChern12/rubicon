# sql/migrations

Миграции служебной схемы `fence` в формате goose (`NNNN_name.sql`, разделы `-- +goose Up` и `-- +goose Down`). Встроены в Go через `embed` (пакет `migrations`), применяются `fenceschema.Migrate`; таблица версий – `public.rubicon_schema_version`.

| Файл | Содержание |
|---|---|
| `0001_fence_schema.sql` | роли, схемы `fence` и `fence_protect`, таблицы, права |
| `0002_generation.sql` | `fence.next_generation`, `fence.compact`, запись событий |
| `0003_enter.sql` | `fence.enter` и правило А13, печать настроек, `fence.log_violation` |
| `0004_protect.sql` | проверки триггеров защиты: `fence.check_write`, `fence.precommit_check` |
| `0005_hold_histogram.sql` | `fence.hold_histogram` с секциями по дням, `fence.ttl_recommendation` |
| `0006_outbox_export.sql` | столбец `outbox_event.batch` для выгрузки пачками, `fence.append_events` для журнала шлюза, чтение соответствий аудитором |

Каждая миграция создаёт объекты под `SET LOCAL ROLE rubicon_owner` и в конце делает `RESET ROLE`, чтобы таблица версий goose осталась за тем, кто запускал миграцию. Роли кластерные, поэтому `Down` их не удаляет. Модель данных и правила – в `sql/README.md`.
