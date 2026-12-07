# api/schemas

JSON-схемы данных, которыми обмениваются компоненты.

- `event.v1.json` – событие журнала аудита (раздел 9 `docs/contracts.md`). Схема проверяется тестами `internal/contracts` на совпадение со структурой `contracts.Event`.

Проверка: `go test ./internal/contracts/ -run TestEventSchema`.
