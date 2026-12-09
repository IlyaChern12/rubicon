# internal/proxyproto

Разбор заголовка PROXY protocol v2 (и v1) от HAProxy перед пулом шлюзов; источник `ClientID` в режиме пула (контракт, раздел 5).

- `Read` – разбор одного заголовка из `bufio.Reader`: v2 (TCP4, TCP6; LOCAL, UNSPEC и UNIX – без адреса клиента), v1 (`TCP4`, `TCP6`, `UNKNOWN`). Лимиты: v2 – не больше 4096 байт адресов и TLV, v1 – 107 байт.
- `Config.Accept` – принимает заголовок только от доверенных сетей (`Trusted`), с таймаутом (5 с по умолчанию); возвращает соединение, у которого `RemoteAddr` – адрес клиента из заголовка.

Прокси PostgreSQL включает разбор через `pgproxy.Config.ProxyProtocol`, а `pgproxy.SourceIPClientID` берёт из адреса только IP: порт у каждого соединения клиента свой.

Проверка:

```
go test -race ./internal/proxyproto/
go test -run '^$' -fuzz FuzzRead -fuzztime 5m ./internal/proxyproto/
```
