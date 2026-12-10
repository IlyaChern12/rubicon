# test/e2e

Сквозные тесты на testcontainers-go (тег сборки `integration`): демо-сервисы через шлюз, сценарии FR-04, FR-07, FR-11, NFR-04 через PgBouncer.

Запуск: `make test-integration` (нужен Docker).

Сейчас здесь `baseline_test.go` – базовая линия без шлюза: стенд `deploy/compose`, профиль `base`, сценарий запоздалой записи для redsync и Redisson даёт нарушения, эталон с ручным fencing – нет. Тест запускает `docker compose` под отдельным именем проекта и удаляет стенд после прогона.
