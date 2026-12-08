# test/fuzz

Общие корпуса и вспомогательные данные для fuzz-тестов разборщиков протоколов. Сами fuzz-тесты живут рядом с пакетами (`internal/resp`, `internal/proxyproto` и др.), корпуса – в их `testdata/fuzz`.

Запуск: `make fuzz FUZZTIME=30s`.

Статус: каталог зарезервирован.
