# Контракты Rubicon

Общие договорённости между компонентами. Код контрактов – пакет `internal/contracts`; тест `TestContractsDocInSync` проверяет, что все имена из пакета упомянуты в этом документе, а тесты `TestEventSchema*` – что схема `api/schemas/event.v1.json` совпадает со структурой `Event`. Изменение контракта – отдельный коммит, который меняет код, документ и схему одновременно.

## 1. Эпоха

`Epoch{Generation int64, Counter int64}` – эпоха владения блокировкой: поколение растёт при смене мастера Redis, счётчик – при каждом захвате внутри поколения.

- Сравнение лексикографическое: сначала поколение, затем счётчик (`Epoch.Compare` возвращает -1, 0, 1).
- Текстовый вид `g:c`, например `3:7` (`Epoch.String`, `ParseEpoch`). Обе части – неотрицательные десятичные числа без знака.
- В JSON эпоха – строка `"3:7"` (`MarshalJSON`, `UnmarshalJSON`, также `MarshalText`, `UnmarshalText`).
- Нулевая эпоха `0:0` означает «нет эпохи» (`Epoch.IsZero`).
- `EpochSet` – набор «ключ – эпоха», JSON-вид аргумента `p_epochs`: `{"lock:account:42":"3:8"}`.

## 2. Ключи Redis

Ключ блокировки `K` (`LockKey`) задаёт приложение. Тег `T` (`HashTag`, `LockKey.Tag`) – содержимое первой пары `{…}` в `K`, если она есть и непуста, иначе весь `K`. Это правило хэш-тегов Redis Cluster: для ключа с тегом служебные ключи попадают в тот же слот, что и `K`.

| Ключ | Go | Тип | Содержимое |
|---|---|---|---|
| `fence:{T}:epoch` | `LockKey.EpochKey` | строка | счётчик эпохи, `INCR` |
| `fence:{T}:holder` | `LockKey.HolderKey` | хэш | поля `client`, `token` (значение блокировки), `gen`, `cnt`, `acquired_ms`, `ttl_ms` |

Константы полей хэша: `HolderFieldClient`, `HolderFieldToken`, `HolderFieldGeneration`, `HolderFieldCounter`, `HolderFieldAcquiredMS`, `HolderFieldTTLMS`.

Служебные ключи создаются без TTL; Redis работает с `maxmemory-policy noeviction`.

Ограничение: если в `K` нет непустой пары `{…}`, но есть символ `}`, ключ `fence:{K}:epoch` в Redis Cluster хэшируется не так, как `K`. Стенд использует Redis с Sentinel без шардирования, поэтому на корректность это не влияет; для Cluster такие ключи надо отклонять.

## 3. Lua-захват

Атомарно в одном скрипте:

1. `SET K token NX PX ttl`;
2. при успехе – `INCR fence:{T}:epoch` и `HSET fence:{T}:holder client … token … gen … cnt … acquired_ms … ttl_ms …`;
3. результат `{1, gen, cnt}` при успехе или `{0, pttl}` при занятой блокировке.

Поколение `gen` передаёт шлюз в `ARGV`. Ответ клиенту формируется в том виде, который вернула бы исходная команда: для `SET NX PX` – `+OK` или nil, для скриптов Redisson – nil или PTTL. Срок `PX` шлюз может только увеличить.

Скрипт отправляется только по соединению с проверенным мастером: шлюз убедился, что узел отвечает `role:master`, прочитал его текущий `master_replid` и получил для этого `master_replid` поколение (раздел 4). Если хотя бы одно из условий не выполнено, клиент получает ошибку `-TRYAGAIN` (константа `RedisErrorTryAgain`), а скрипт не выполняется; redsync и Redisson считают это неудачной попыткой и повторяют её. Без этого условия захват на новом мастере может уйти со старым поколением, и TLC находит нарушение (`models/tla`, конфигурация `FencingLateDetect`).

## 4. Поколение

Источник поколений – последовательность `fence.generation_seq` в PostgreSQL. Шлюз проверяет мастер (`role:master` и `master_replid` из `INFO replication`) при каждом новом соединении с Redis и повторно после разрыва соединения или ответа `READONLY` – до следующей команды по этому соединению. Периодический опрос (по умолчанию раз в 1 с, `upstream.redis.generation_poll_interval`) и события Sentinel `+switch-master` только ускоряют обнаружение переключения на уже открытых соединениях и сами по себе условия раздела 3 не обеспечивают. При новом `master_replid` шлюз вызывает:

```
fence.next_generation(replid text) returns bigint
```

Запрос шлюза: `SELECT fence.next_generation($1)`. Функция идемпотентна для одного `replid` и записывает его в `fence.meta`. Пока поколение для текущего `master_replid` не получено, захваты по этому соединению отклоняются ответом `-TRYAGAIN`.

## 5. Идентификатор клиента

`ClientID` – строка.

- Sidecar: значение переменной `RUBICON_CLIENT_ID` (имя пода, константа `EnvClientID`).
- Пул за HAProxy: адрес источника из заголовка PROXY protocol v2.

Оба слушателя одного шлюза (RESP и PostgreSQL) для одного источника дают одинаковый `ClientID`.

## 6. Вызов fence.enter

```
fence.enter(p_client text, p_epochs jsonb, p_via text) returns void
```

Функция `SECURITY DEFINER`, `search_path` закреплён. Шлюз вызывает её в начале каждой транзакции прикладной роли, в одном пакете с первым запросом: `SELECT fence.enter($1, $2::jsonb, $3)`.

Источник эпох для `p_epochs` зависит от режима идентификации:

- sidecar – кэш эпох в памяти шлюза, заполненный ответами Lua-скрипта: все соединения клиента идут через один экземпляр шлюза, поэтому кэш не может устареть относительно захватов этого клиента;
- пул за HAProxy – эпохи читаются из `fence:{T}:holder` перед каждым `fence.enter`: берутся ключи, где поле `client` равно `ClientID`, эпоха – поля `gen` и `cnt`. Кэш здесь только подсказывает, какие ключи читать; эпоху из кэша передавать нельзя.

В пуле клиент может захватить блокировку через одну реплику шлюза, а транзакцию начать через другую, чей кэш хранит эпоху более раннего захвата; такую эпоху `fence.enter` зарегистрирует, и запись бывшего владельца пройдёт (конфигурация `FencingPoolCache`). Чтение `holder` этот сценарий закрывает (`FencingHolder`).

Внутри функции:

1. `set_config('fence.client', p_client, true)`, `set_config('fence.epochs', p_epochs::text, true)`, `set_config('fence.via', p_via, true)` – значения живут до конца транзакции, что совместимо с PgBouncer в режиме транзакций.
2. Для каждой пары «ключ – эпоха» из `p_epochs` – блокировка строки `fence.fence_state` по ключу (стратегия `row`) или `pg_advisory_xact_lock(hashtextextended(key, 0))` (стратегия `advisory`).
3. Правило А13:
   - эпоха больше зарегистрированной – зарегистрировать эпоху и `owner_client`;
   - равная – принять только от того же владельца;
   - меньшая (причина `stale_epoch`) или равная от другого клиента (причина `foreign_owner`) – нарушение;
   - поколение ниже `fence.meta.min_generation` – нарушение (причина `stale_generation`).
4. В режиме `protect` нарушение – `RAISE` с `SQLSTATE '40001'` и `DETAIL` в JSON; в режиме `observe` – строка в `fence.fence_violation`, транзакция продолжается.

GUC: `fence.client` (`GUCClient`), `fence.epochs` (`GUCEpochs`), `fence.via` (`GUCVia`) и служебный `fence.seal`.

Первые три значения любой сеанс может выставить сам через `set_config`, поэтому `fence.enter` дополнительно ставит `fence.seal` – дайджест секрета из `fence.seal_key`, PID обслуживающего процесса, начала транзакции и трёх значений. Триггеры доверяют значениям только при совпадающей печати, иначе считают, что отметки шлюза нет (ADR 0008).

`DETAIL` нарушения – JSON (тип `fenceschema.Violation`): `type` (`write_rejected`, для проверки перед фиксацией – `precommit_rollback`), `reason`, `stage` (`enter`, `trigger`, `precommit`), `mode`, `gateway_id`, `client_id`, `lock_key`, `epoch`, `registered_epoch`, `registered_owner`, `table`, `operation`, `details`. Отклонённая транзакция откатывается вместе со строкой журнала, поэтому шлюз до ответа клиенту сохраняет нарушение отдельным вызовом `fence.log_violation(p_detail jsonb) returns bigint` под ролью `rubicon_gateway` (`fenceschema.LogViolationQuery`).

## 7. Триггер защиты

Триггер генерируется по соответствию: `BEFORE INSERT OR UPDATE OR DELETE … FOR EACH ROW`. Он строит ключ из `NEW`/`OLD` по выражению `key_expr`, читает эпоху ключа из `fence.epochs` и сравнивает её с `fence.fence_state` по правилу А13.

- Запись прикладной роли без `fence.via` в режиме `protect` отклоняется (FR-13, причина `missing_via`).
- Запись без эпохи для ключа (в `fence.epochs` нет этого ключа): триггер читает строку `fence_state` ключа под `FOR SHARE`. Если строки нет, владелец в ней не назван или совпадает с `fence.client`, запись пропускается, в журнал пишется событие `write_without_epoch`. Если назван другой владелец – нарушение с причиной `missing_epoch`.
- Нарушение в режиме `protect` – `40001`, в режиме `observe` – строка в `fence.fence_violation`, запись продолжается.
- Служебные сеансы (суперпользователь, члены `rubicon_owner` и `rubicon_control`, определяются по `session_user`) проходят без отметки шлюза с событием `write_without_epoch` и причиной `service_role`.
- Функции сгенерированных триггеров лежат в схеме `fence_protect`, владелец `rubicon_control`. `TRUNCATE` строковые триггеры не видят, поэтому прикладным ролям это право не выдаётся.

Безусловный пропуск записи без эпохи небезопасен: клиент, чья блокировка истекла, пока он стоял на паузе, после отказа шлюза приходит без эпохи и пишет поверх нового владельца (конфигурация `FencingNoEpochPass`). Правило с проверкой владельца под `FOR SHARE` TLC проверяет без нарушений (`FencingNoEpochOwner`).

## 8. Объекты и роли PostgreSQL

Схема `fence`: `fence.fence_state`, `fence.fence_violation`, `fence.meta`, `fence.lock_mapping`, `fence.config_version`, `fence.outbox_event`, `fence.generation_seq`, `fence.generation_history`, `fence.seal_key`, `fence.before_image`, `fence.hold_histogram`, `fence.ttl_recommendation`. Схема `fence_protect` – функции сгенерированных триггеров.

Функции: `fence.enter`, `fence.next_generation`, `fence.log_violation`, `fence.check_write` (вызывают триггеры), `fence.precommit_check` (отложенный constraint-триггер), `fence.compact`, `fence.maintain_hold_histogram`. Миграции применяет суперпользователь; роли создаются с `NOLOGIN`, пароли и `LOGIN` задаёт окружение.

| Роль | Назначение |
|---|---|
| `rubicon_owner` | владелец схемы `fence` |
| `rubicon_gateway` | служебные вызовы шлюза (`fence.next_generation`, `fence.log_violation`) |
| `rubicon_control` | сервис управления: соответствия, триггеры (нужно право `TRIGGER` на защищаемые таблицы), компакция |
| `rubicon_exporter` | экспортёр журнала: чтение и отметка `fence.outbox_event` |
| `rubicon_auditor` | только чтение журнала |
| `app_billing`, `app_inventory` | прикладные роли: нет прав на таблицы `fence`, только `EXECUTE` на `fence.enter` |

Клиент аутентифицируется на шлюзе учётными данными шлюза; шлюз подключается к PgBouncer под той же прикладной ролью с другим паролем, известным только шлюзу (по образцу `auth_query`). У сервиса нет учётных данных для прямого подключения.

## 9. Событие журнала

JSON, схема `api/schemas/event.v1.json`, Go-структура `contracts.Event`.

| Поле | Тип | Обязательно | Описание |
|---|---|---|---|
| `id` | строка | да | UUIDv7 |
| `ts` | строка, RFC 3339 | да | время события |
| `type` | строка | да | тип события, см. ниже |
| `gateway_id` | строка | да | идентификатор шлюза или сервиса |
| `client_id` | строка | нет | `ClientID` |
| `lock_key` | строка | нет | ключ блокировки |
| `epoch` | строка `g:c` | нет | эпоха; нулевая не выводится |
| `table` | строка | нет | таблица со схемой |
| `mode` | `observe` или `protect` | нет | режим соответствия |
| `trace_id` | строка, 32 hex | нет | идентификатор трассы OpenTelemetry |
| `details` | объект | нет | поля, зависящие от типа |

Типы событий: `lock_acquired`, `lock_extended`, `lock_released`, `txn_entered`, `write_accepted`, `write_rejected`, `write_without_epoch`, `precommit_rollback`, `generation_changed`, `fail_closed`, `config_applied`.

## 10. Метрики

Префикс `rubicon_`, имена – константы в `internal/contracts/metrics.go`, регистрация – `contracts.NewMetrics(prometheus.Registerer)`. Метки с высокой кардинальностью (ключи блокировок, `ClientID`, токены) запрещены.

| Метрика | Тип | Описание |
|---|---|---|
| `rubicon_redis_commands_total{cmd,result}` | counter | команды Redis через шлюз |
| `rubicon_lock_ops_total{lib,op,result}` | counter | распознанные операции блокировок (`lib`: `redsync`, `redisson`, `unknown`; `op`: `acquire`, `extend`, `release`) |
| `rubicon_pg_txn_total{result}` | counter | транзакции PostgreSQL через шлюз |
| `rubicon_fence_violations_total{mode,reason}` | counter | нарушения, найденные `fence.enter` и триггерами |
| `rubicon_proxy_added_latency_seconds{protocol}` | histogram | задержка, добавленная шлюзом (`protocol`: `redis`, `postgres`) |
| `rubicon_generation` | gauge | текущее поколение эпох |
| `rubicon_fail_closed` | gauge | 1, пока шлюз отклоняет записи из-за недоступности Redis |
| `rubicon_lock_hold_seconds{pattern}` | histogram | время удержания блокировки по шаблону соответствия |
| `rubicon_outbox_lag_seconds` | gauge | возраст старейшего невыгруженного события |
| `rubicon_config_version` | gauge | версия применённой конфигурации соответствий |

Значения `result`: `ok`, `fail`, `error`, `rejected`. Значения `reason` – раздел 12. Метка `cmd` – имя команды в верхнем регистре из фиксированного списка шлюза, остальные команды учитываются как `other` (`CmdOther`). Метка `pattern` – шаблон из соответствия, её значения ограничены числом соответствий.

## 11. Конфигурация

`rubicon.yaml` – конфигурация шлюза (пакет `internal/config`, пример `configs/rubicon.example.yaml`). Соответствия хранятся в PostgreSQL (`fence.lock_mapping`, версии в `fence.config_version`), Go-тип – `contracts.Mapping`:

```yaml
mappings:
  - name: account-balance
    lock_key_pattern: "lock:account:{id}"
    tables:
      - table: public.accounts
        key_expr: "'lock:account:' || {row}.id"
    mode: protect          # observe | protect
    lock_strategy: row     # row | advisory
```

В `key_expr` заполнитель `{row}` заменяется на `NEW` или `OLD`. Все параметры шлюза переопределяются переменными окружения `RUBICON_*`; конфигурация проверяется при запуске, ошибка – отказ запуска.

## 12. Коды ошибок

- Отклонение записи клиенту – `ErrorResponse` с `SQLSTATE 40001`, сообщение начинается с `rubicon:`.
- Fail-closed по Redis – `40001` с причиной `lock_service_unavailable`.
- Причины нарушений: `stale_epoch`, `foreign_owner`, `stale_generation`, `missing_via`, `missing_epoch`; проверка шлюза перед фиксацией – `precommit_lock_lost` (блокировка утрачена или её срок меньше δ, транзакция откатывается).
- `DETAIL` нарушения – JSON из раздела 6; шлюз сохраняет его через `fence.log_violation` до ответа клиенту.
