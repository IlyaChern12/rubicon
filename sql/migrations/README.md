# sql/migrations

Миграции служебной схемы `fence` в формате goose (`NNNN_name.sql` с разделами `-- +goose Up` и `-- +goose Down`): таблицы `fence_state`, `fence_violation`, `meta`, `lock_mapping`, `config_version`, `outbox_event`, последовательность `generation_seq`, функции `fence.enter` и `fence.next_generation`, роли.

Статус: каталог зарезервирован, миграции появятся вместе с `internal/fenceschema`.
