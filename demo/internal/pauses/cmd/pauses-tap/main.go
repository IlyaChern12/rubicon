// Command pauses-tap runs a service as its child and turns the service's
// log into pause metrics (package pauses). On the stand it wraps the JVM of
// billing-redisson:
//
//	pauses-tap -install /pauses              # init container: copy itself
//	/pauses/pauses-tap -- java -jar app.jar  # service entrypoint
//
// The metrics address comes from -addr or PAUSES_METRICS_ADDR.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/IlyaChern12/rubicon/demo/internal/pauses"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("pauses-tap", flag.ContinueOnError)
	addr := fs.String("addr", envOr(pauses.EnvAddr, ":9101"), "address of /metrics")
	install := fs.String("install", "", "copy this binary into the directory and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *install != "" {
		dst, err := pauses.InstallBinary(*install)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Fprintln(os.Stderr, "installed", dst)
		return 0
	}
	code, err := pauses.Wrap(context.Background(), *addr, fs.Args(), os.Stdout, os.Stderr)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	return code
}

func envOr(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}
