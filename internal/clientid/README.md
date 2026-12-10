# internal/clientid

Определение `ClientID` соединения для обоих слушателей шлюза.

- `sidecar` – `ClientID` равен `RUBICON_CLIENT_ID` (имя пода) для любого соединения.
- `proxy-protocol` – соединение начинается с заголовка PROXY v2 от доверенного адреса (`client_identity.trusted_proxies`), `ClientID` – IP источника в каноническом виде (без порта и зоны, IPv4-mapped IPv6 приводится к IPv4). Заголовок `LOCAL` и соединения не от доверенных адресов отклоняются.

`Resolver.ClientID` реализует `pgproxy.ClientIDResolver`, `Resolver.Identify` – `redisproxy.ClientIdentifier`; для одного источника оба дают одно значение, на этом держится правило равной эпохи (ADR 0004, 0006).
