# internal/fenceschema

Go-сторона служебной схемы `fence`: миграции, генератор триггеров защиты по соответствиям, разбор нарушений (FR-04, FR-07, FR-13, NFR-08). Модель данных и правило А13 – в `sql/README.md`.

## API

| Символ | Назначение |
|---|---|
| `Migrate(ctx, pool)`, `MigrateDown(ctx, pool, v)`, `DBVersion(ctx, pool)`, `Version()` | миграции goose из `sql/migrations` под сеансовой advisory-блокировкой |
| `ParseKeyExpr`, `KeyExpr.Render`, `KeyExpr.Columns` | проверка выражения ключа по белому списку и подстановка `NEW`/`OLD` |
| `Plan`, `ProtectSQL`, `DropSQL` | проверка соответствий и идемпотентный SQL триггеров (шаблоны в `sql/templates`) |
| `ApplyProtection`, `DropProtection` | выполнить этот SQL |
| `PublishMappings(ctx, db, author, comment, mappings)` | новая активная версия соответствий, строки `lock_mapping` и триггеры одной транзакцией |
| `GrantApplicationRole(ctx, ex, role)` | права прикладной роли: только `fence.enter` |
| `Violation`, `ParseViolation`, `ViolationFromError`, `LogViolationQuery` | JSON из `DETAIL` отклонения и запрос, которым шлюз его сохраняет |

Пакет `fencetest` поднимает PostgreSQL 17 в testcontainers с уже применёнными миграциями и годится для интеграционных тестов любого пакета:

```go
srv, err := fencetest.Start(ctx)            // один раз в TestMain
srv.SetLogin(ctx, "app_billing", "secret")   // роли из миграций по умолчанию NOLOGIN
db := srv.NewDatabase(t)                     // своя база на тест, копия шаблона
pool := db.Connect(t, "app_billing", "secret")
fencetest.Enter(ctx, tx, "pod-a", map[string]string{"lock:account:1": "1:5"}, "gw-1")
```

Образ переопределяется переменной `RUBICON_TEST_POSTGRES_IMAGE`.

## Проверка

```sh
make test                                   # модульные тесты, golden-файлы генератора
go test -run '^$' -fuzz FuzzParseKeyExpr ./internal/fenceschema/
go test ./internal/fenceschema/ -run Golden -update   # обновить testdata/golden
make test-integration                       # test/sql на настоящем PostgreSQL
```
