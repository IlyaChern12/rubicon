# internal/contracts

Общие контракты Rubicon: эпоха (`Epoch`, `ParseEpoch`), `ClientID`, `LockKey`, правило хэш-тега `HashTag` и служебные ключи Redis, имена GUC, сигнатуры `fence.enter` и `fence.next_generation`, SQLSTATE и причины нарушений, роли PostgreSQL, тип соответствия `Mapping`, события журнала `Event` и метрики `NewMetrics`.

Описание – `docs/contracts.md`. Тесты проверяют, что документ и схема `api/schemas/event.v1.json` совпадают с кодом.

Проверка:

```
go test -race ./internal/contracts/
go test -run '^$' -fuzz FuzzHashTag -fuzztime 30s ./internal/contracts/
```
