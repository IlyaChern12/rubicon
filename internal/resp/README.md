# internal/resp

Потоковый разбор и сериализация протокола Redis: RESP2 и RESP3 со всеми типами (в том числе push, attribute, verbatim, big number, map, set). Основа прокси Redis. Пакет ядра: покрытие не ниже 80 %, fuzz-тесты.

- `Reader.ReadCommand` – запрос клиента (multibulk или inline) в переиспользуемую `Command`: аргументы указывают в один буфер, без аллокаций на горячем пути.
- `Reader.ReadRaw` – ответ целиком, как пришёл, для пересылки без разбора; attribute возвращается вместе со значением, к которому относится.
- `Reader.ReadValue` – разбор в дерево `Value`, когда ответ нужно прочитать (скрипты захвата, `INFO`, `EXEC`).
- `Writer` и `AppendValue` – кодирование; `NullFor` возвращает null в виде протокола сеанса (`$-1` или `_`).
- `Limits` ограничивают размер bulk, число элементов, глубину вложенности и длину строки. Любая ошибка разбора оборачивает `ErrProtocol`: позиция в потоке потеряна, сеанс нужно закрыть.

Потоковые агрегаты RESP3 (`$?`, `*?`) не поддерживаются: Redis их не отправляет, клиенты тоже.

Проверка:

```
go test -race ./internal/resp/
go test -run '^$' -fuzz FuzzReadValue -fuzztime 5m ./internal/resp/
go test -run '^$' -fuzz FuzzReadCommand -fuzztime 5m ./internal/resp/
go test -run '^$' -bench . ./internal/resp/
```

Fuzz-тест `FuzzReadValue` проверяет отсутствие паник, что `ReadRaw` отдаёт ровно байты кадра, и `decode(encode(x)) == x`; `FuzzReadCommand` – что `Raw` – каноническое кодирование аргументов.
