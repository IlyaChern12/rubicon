# lease-ttl – вероятностная модель срока блокировки

Эталонная реализация модели, по которой Rubicon выбирает срок блокировки (PX)
так, чтобы вероятность преждевременного истечения не превышала заданного
ε (FR-08, NFR-05). Здесь же – симуляционная проверка модели на синтетических
данных, отчётные графики и тестовые векторы, по которым проверяется
Go-реализация в плоскости управления.

Шлюз применяет рекомендацию только увеличением PX; модель лишь вычисляет
значение и ничего не знает о Redis.

## Содержание каталога

| Путь | Назначение |
|---|---|
| `src/lease_ttl/histogram.py` | логарифмические гистограммы в формате `hold_histogram`, слияние с затуханием |
| `src/lease_ttl/empirical.py` | эмпирический квантиль с поправкой DKW, EWMA-вариант |
| `src/lease_ttl/evt.py` | хвост по теории экстремальных значений (POT/GPD) |
| `src/lease_ttl/baselines.py` | базовые линии: множитель к среднему, RFC 6298, φ accrual |
| `src/lease_ttl/selector.py` | выбор метода, ограничение и округление, режим watchdog |
| `src/lease_ttl/simulate.py` | синтетические нагрузки и проверка NFR-05 |
| `src/lease_ttl/vectors.py` | генерация тестовых векторов |
| `src/lease_ttl/report.py` | симуляционное исследование и графики |
| `vectors/` | тестовые векторы для Go-порта |
| `figures/` | графики (PNG и SVG) и таблицы `nfr05.md`, `methods.md` |

## Как запустить

Нужен [uv](https://docs.astral.sh/uv/); нужную версию Python (3.13) uv
поставит сам.

```sh
make sync      # uv sync --locked
make lint      # ruff check, ruff format --check, mypy --strict
make test      # pytest: модульные и статистические тесты с фиксированным seed, около минуты
make test-slow # полная проверка NFR-05 (200 испытаний на ячейку), около 12 минут
make vectors   # пересоздать vectors/*.json
make report    # симуляция и графики в figures/, около 5 минут на 8 ядрах
```

Рекомендация по гистограмме или сырым выборкам:

```sh
uv run python -m lease_ttl recommend --input hist.json --eps 1e-3
uv run python -m lease_ttl recommend --input samples.json --eps 1e-2 --method evt --mode watchdog
uv run python -m lease_ttl recommend --input hist.json --eps 1e-3 --params params.json
```

Вход – JSON одного из видов: гистограмма (`{"layout": ..., "counts": [...]}`,
см. ниже), `{"samples_ms": [...]}` с сырыми временами удержания или
`{"histograms": [...]}` – гистограммы по интервалам, от старых к новым,
которые сливаются с затуханием (полупериод – `half_life` в интервалах).
Параметры – объект с полями класса `Params` (`src/lease_ttl/types.py`);
неизвестные поля, значения не того типа и вне допустимых диапазонов
отклоняются. Результат печатается в stdout:

```json
{"ttl_ms": 589.0, "method": "evt", "n_eff": 5000.0, "point_ms": 509.06,
 "lower_ms": 443.05, "upper_ms": 607.71, "confidence": 0.95, "details": {...}}
```

Код выхода: 0 – успех, 1 – некорректный вход или ошибка чтения файла
(сообщение `lease_ttl: ...` в stderr), 2 – неверные аргументы командной строки.
Если данных мало для оценки (меньше `min_samples`, пустая гистограмма,
нет хвоста для подгонки), возвращается `default_ttl_ms` с методом
`insufficient` – это не ошибка.
