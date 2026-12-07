# cmd/rubiconctl

CLI оператора. Глобальные флаги: `--config` (`RUBICON_CONFIG`), `--admin-url` (`RUBICON_ADMIN_URL`), `--output json|table`.

Новая подкоманда – отдельный файл `cmd/rubiconctl/<name>.go` с фабрикой `newXxxCmd(*globalOptions) *cobra.Command`, добавленной в `subcommands()` в `root.go`; результат печатается через `opts.printer(...)`. Пример – `version.go`.

```
go run ./cmd/rubiconctl version -o json
```
