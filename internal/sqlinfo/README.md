# internal/sqlinfo

Анализ SQL-текста на парсере PostgreSQL 17 (pg_query_go, libpg_query): вид оператора (чтение, запись, DDL, управление транзакцией, служебный), список таблиц записи (включая записывающие CTE, `COPY FROM`, `TRUNCATE`), границы операторов в строке в байтах, признаки `NoTxnBlock` (`VACUUM`, `CREATE INDEX CONCURRENTLY`) и `NeedsBlock` (`LOCK`, `DECLARE` без `WITH HOLD`).

Используется прокси PostgreSQL: где поставить `fence.enter`, где фиксация, пишет ли транзакция в защищаемую таблицу (FR-05, NFR-06). `Analyzer` кэширует результат по тексту (LRU, по умолчанию 4096 записей, тексты длиннее 16 КиБ не кэшируются), ошибки разбора кэшируются тоже.

Ограничения: тело `EXECUTE`, `CALL`, `DO` и функций не видно – такие операторы помечены `Opaque`; имена таблиц возвращаются так, как написаны (без раскрытия `search_path`).

Сборка требует cgo (libpg_query компилируется из C, первая сборка около минуты).

Проверка:

```
go test -race ./internal/sqlinfo/
go test -run '^$' -fuzz FuzzParse -fuzztime 5m ./internal/sqlinfo/
```
