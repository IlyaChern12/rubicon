# internal/outbox

Реализация `journal.Sink` поверх таблицы `fence.outbox_event` и чтение пачек через `SKIP LOCKED` для экспортёра (FR-09).

Пока только `doc.go`.
