# internal/gateway

Сборка процесса шлюза `rubicon` из компонентов: прокси RESP (`redisproxy`), прокси PostgreSQL (`pgproxy`), трекер поколения (`generation`), определение `ClientID` (`clientid`), журнал (`journal`), метрики (`contracts.Metrics`).

| Файл | Что делает |
|---|---|
| `gateway.go` | `New`: служебный пул PostgreSQL (`rubicon_gateway`, режим `QueryExecModeExec` из-за PgBouncer), клиенты Redis и Sentinel, кэш эпох, источник эпох (кэш в sidecar, `fence:{T}:holder` в пуле), прокси |
| `run.go` | жизненный цикл: ops-сервер сразу, слушатели – после готовности зависимостей, `/healthz`, `/readyz`, остановка с дренажом |
| `health.go` | `HealthState` для `pgproxy`: доступность Redis и известное поколение; метрика `rubicon_fail_closed` |
| `policy.go` | защищаемые таблицы и их режим из активной `fence.config_version`; рекомендации TTL из `fence.ttl_recommendation` |
| `stores.go` | `ViolationStore` (`fence.log_violation`), чтение `holder` для пула, адаптеры кэша, заглушка `HoldObserver` |
| `settings.go` | переменные окружения сверх `rubicon.yaml`: учётные данные клиентов и бэкенда, периоды обновления, карта адресов Redis |

Точки расширения:

- журнал аудита – `Options.Journal`; по умолчанию запись в slog, outbox подключается через `journal.Multi` без изменения шлюза;
- наблюдение за удержанием блокировок – `Options.Hold` (`redisproxy.HoldObserver`), по умолчанию `NoHold`.

Тесты: модульные (`go test ./internal/gateway/`) и интеграционные с настоящими миграциями `fence` и Redis (`go test -tags integration ./internal/gateway/`).
