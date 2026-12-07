# deploy/compose

Стенд для `docker compose`: шлюз (несколько реплик), сервис управления, экспортёр, Redis с Sentinel, PostgreSQL 17 с потоковой репликой, PgBouncer в режиме транзакций, MinIO, Prometheus, Grafana, Tempo, демо-сервисы.

Запуск из корня репозитория: `make compose-up`, остановка – `make compose-down`. Цель ожидает файл `deploy/compose/compose.yaml`.

Статус: каталог зарезервирован.
