# internal/telemetry

Наблюдаемость шлюза (FR-10, NFR-11): агрегирование времени удержания блокировок для модели срока, трассы OpenTelemetry и связь логов с трассами.

## API

| Символ | Назначение |
|---|---|
| `NewHoldAggregator(cfg, deps)` | реализация `redisproxy.HoldObserver`: гистограмма удержаний на шаблон ключа, метрика `rubicon_lock_hold_seconds{pattern}`, сброс в `fence.hold_histogram` |
| `HoldAggregator.Run(ctx)`, `Flush(ctx)` | сброс раз в `Interval` (10 с) и последний сброс при остановке |
| `HoldAggregator.Patterns().SetMappings(ms)` | шаблоны из соответствий; вызывать при применении новой версии конфигурации |
| `Layout`, `DefaultLayout`, `Histogram`, `DecodeHistogram` | раскладка корзин и формат значения `histogram` (ADR 0014), общий с `models/lease-ttl` |
| `InsertHoldHistograms` | запрос записи окон, параметры – массивы столбцов |
| `SetupTracing(ctx, cfg.Telemetry, Resource)` | провайдер трасс: OTLP/gRPC, ресурс с `service.name`, `service.version`, `service.instance.id` и `rubicon.gateway_id`, семплирование `trace_sample_ratio` от родителя; ставится глобальным, откуда берут трассировщик прокси |
| `NewLogger(cfg.Telemetry, w)`, `NewTraceHandler` | `slog` в JSON или текст; в запись из контекста со спаном добавляются `trace_id` и `span_id` |
| `TraceID(ctx)` | идентификатор трассы для поля `trace_id` событий журнала |

Подключение в шлюзе:

```go
metrics, _ := contracts.NewMetrics(reg)
agg, err := telemetry.NewHoldAggregator(
    telemetry.AggregatorConfig{GatewayID: cfg.GatewayID},
    telemetry.AggregatorDeps{Store: servicePool, Metric: metrics.LockHold, Logger: log})
cache := redisproxy.NewMemoryCache(nil, redisproxy.HoldOnExpire(agg)) // только sidecar
deps := redisproxy.Deps{Hold: agg, Cache: cache /* ... */}
go agg.Run(ctx)
```

`servicePool` – соединение под `rubicon_gateway` (право `INSERT` на `fence.hold_histogram` выдают миграции).

## Как устроен сброс

- Окно – промежуток между двумя сбросами; `bucket_start` – его фактическое начало с точностью до микросекунды, `window_ms` – длина. Пустые окна не пишутся.
- Шаблон ключа – `lock_key_pattern` первого подходящего соответствия (`{id}` совпадает с одним и более символами). Ключи без соответствия обобщаются до первого сегмента (`lock:sku:7` – `lock:*`, без `:` – `*`), не больше 32 значений, дальше – `other`.
- Ошибка записи не теряет окна: они ждут следующего сброса, до 4096 строк. Повтор идемпотентен (`ON CONFLICT DO NOTHING` по ключу `pattern, gateway_id, bucket_start`).
- Секции таблицы создаёт `fence.maintain_hold_histogram` (роль `rubicon_control`); у шлюза этого права нет.

Чтение в SQL:

```sql
SELECT pattern, bucket_start, sample_count, max_hold_ms,
       convert_from(histogram, 'UTF8')::jsonb -> 'counts' AS counts
  FROM fence.hold_histogram
 WHERE bucket_start > now() - interval '1 hour';
```

## Проверка

```sh
go test -race ./internal/telemetry/                              # модульные тесты
go test -race -tags integration -run FR10 ./internal/telemetry/  # Redis и PostgreSQL в testcontainers
```

Модульные тесты сверяют границы корзин с `models/lease-ttl/vectors/layout.json` и разбирают гистограммы всех векторов модели. Интеграционный `TestFR10_HoldHistogramsReachPostgres` прогоняет захваты redsync через `redisproxy` с агрегатором, проверяет строки `fence.hold_histogram` под `rubicon_control`, идемпотентность повтора и `/metrics`. Образы переопределяются `RUBICON_TEST_POSTGRES_IMAGE` и `RUBICON_TEST_REDIS_IMAGE`.
