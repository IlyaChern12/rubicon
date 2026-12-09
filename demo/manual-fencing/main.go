// Command manual-fencing is the reference the experiments compare against: the
// same reservation as inventory-redsync, but the lock hands out a fencing
// token and the write is conditional on it (UPDATE ... WHERE version < token).
// This is the classic fix that requires changing application code and schema;
// Rubicon aims for the same outcome without either.
package main

import (
	"context"
	"os"

	"github.com/IlyaChern12/rubicon/demo/internal/inventory"
)

func main() {
	host, _ := os.Hostname()
	app := inventory.App{Name: "manual-fencing", NewLocker: newTokenLocker, Fenced: true}
	os.Exit(app.Main(context.Background(), os.Args[1:], os.LookupEnv, host, os.Stderr))
}
