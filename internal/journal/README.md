# internal/journal

Интерфейс журнала аудита `Sink` (`Emit(ctx, contracts.Event)`), реализация `SlogSink` для разработки и тестов, `Discard` и `Multi`. Надёжная реализация через outbox – пакет `internal/outbox`.

Проверка: `go test -race ./internal/journal/`.
