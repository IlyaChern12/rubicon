# internal/ops

Общая обвязка бинарников: JSON-логгер на `log/slog`, HTTP-сервер `/healthz`, `/readyz`, `/metrics`, корректное завершение по SIGTERM/SIGINT и проверка здоровья `--healthcheck` для образа без оболочки.

Проверка: `go test -race ./internal/ops/`.
