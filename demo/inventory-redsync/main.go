// Command inventory-redsync reserves stock under a redsync lock: acquire
// lock:sku:<sku>, read qty, pause, write qty-1, release. It trusts the lock
// completely, so a pause longer than the lock TTL lets two instances write
// from the same read.
package main

import (
	"context"
	"os"

	"github.com/IlyaChern12/rubicon/demo/internal/inventory"
)

func main() {
	host, _ := os.Hostname()
	app := inventory.App{Name: "inventory-redsync", NewLocker: newRedsyncLocker}
	os.Exit(app.Main(context.Background(), os.Args[1:], os.LookupEnv, host, os.Stderr))
}
