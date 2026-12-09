# internal/lockproto

Распознавание захвата, продления и освобождения блокировок redsync и Redisson в потоке команд Redis (FR-01). Пакет ядра.

`Recognizer.Classify(args)` возвращает операцию (`Op`): вид, библиотеку, ключи, токены владельца, запрошенный срок и позицию аргумента срока, чтобы прокси мог его увеличить.

| Команда | Операция |
|---|---|
| `SET K token NX PX ms` / `EX s` (опции в любом порядке) | захват redsync |
| скрипт redsync `GET == token, DEL` | освобождение |
| скрипт redsync `GET == token, PEXPIRE` | продление |
| скрипт redsync с `SetNXOnExtend` | продление или повторный захват |
| `RLock.tryLockInnerAsync` Redisson | захват с повторным входом |
| продление watchdog, в том числе пакетное (3.36 и новее) | продление |
| `RLock.unlockInnerAsync`, с ключом-защёлкой и без | освобождение |

`SET NX` без срока, `XX`, `GET`, `KEEPTTL` и повторённые опции захватом не считаются. Скрипты распознаются по нормализованному тексту и запоминаются по SHA1; `EVALSHA` неизвестного скрипта помечается `UnknownSHA`, и прокси отвечает `NOSCRIPT` (ADR 0011). Тексты поддерживаемых версий – `testdata/scripts`, трафик redsync и Redisson, записанный через `MONITOR`, – `testdata/traffic` с golden-файлом классификации.

Проверка:

```
go test -race ./internal/lockproto/
go test -run '^$' -fuzz FuzzClassify -fuzztime 5m ./internal/lockproto/
```

Обновить golden-файл после проверки изменений: `go test ./internal/lockproto/ -run TestFR01_RecordedTraffic -args -update`. Записать трафик заново: `record_test.go` (тег `record`).
