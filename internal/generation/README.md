# internal/generation

Проверка мастера Redis (`role:master`, `master_replid`) на каждом новом соединении и после разрыва, опрос `INFO replication` и события Sentinel `+switch-master` на открытых соединениях, получение поколения через `fence.next_generation` (FR-11, ADR 0003). Пока поколение для текущего мастера не получено, захват отклоняется ответом `-TRYAGAIN`.

Пока только `doc.go`.
