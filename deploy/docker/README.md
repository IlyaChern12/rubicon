# deploy/docker

Многоэтапный `Dockerfile` для трёх образов: `rubicon` (шлюз), `rubicon-control` (сервис управления), `rubicon-exporter` (экспортёр журнала).

- Сборка с `CGO_ENABLED=1`: `internal/sqlinfo` будет использовать pg_query_go, который компилирует libpg_query из C.
- `.git` в контекст сборки не попадает, поэтому версию бинарника задаёт аргумент `VERSION` (`make docker` передаёт `IMAGE_TAG`, CI – SHA коммита).
- Итоговый образ – `gcr.io/distroless/base-debian13:nonroot`: без оболочки, пользователь `nonroot`, glibc той же версии Debian, что и в сборочном образе.
- `HEALTHCHECK` вызывает сам бинарник с флагом `--healthcheck`, который запрашивает `/healthz` на loopback.
- Базовые образы закреплены по digest; обновления предлагает Dependabot.

Сборка из корня репозитория:

```
docker build -f deploy/docker/Dockerfile --build-arg VERSION=dev --target rubicon -t rubicon:dev .
docker build -f deploy/docker/Dockerfile --target rubicon-control -t rubicon-control:dev .
docker build -f deploy/docker/Dockerfile --target rubicon-exporter -t rubicon-exporter:dev .
```

Или `make docker`.

Проверка:

```
docker run --rm rubicon:dev --version
docker inspect --format '{{.Config.User}}' rubicon:dev   # nonroot:nonroot
```
