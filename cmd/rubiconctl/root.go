package main

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// Environment variables that provide defaults for the global flags.
const (
	envAdminURL = "RUBICON_ADMIN_URL"
	envConfig   = "RUBICON_CONFIG"
)

const defaultAdminURL = "https://localhost:8443"

// globalOptions are the persistent flags available to every subcommand.
type globalOptions struct {
	ConfigPath string
	AdminURL   string
	Output     string
}

func (o *globalOptions) printer(w io.Writer) printer {
	return printer{w: w, format: outputFormat(o.Output)}
}

// subcommands lists the factories of all subcommands; each one lives in its
// own file and receives the global options.
func subcommands() []func(*globalOptions) *cobra.Command {
	return []func(*globalOptions) *cobra.Command{
		newVersionCmd,
		newRecoverCmd,
		newAuditCmd,
	}
}

func newRootCmd(lookup func(string) (string, bool)) *cobra.Command {
	opts := &globalOptions{}
	root := &cobra.Command{
		Use:           "rubiconctl",
		Short:         "Operator CLI for Rubicon",
		Long:          "rubiconctl manages lock mappings, protection modes and audit data through the Rubicon Admin API.",
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(*cobra.Command, []string) error {
			return outputFormat(opts.Output).validate()
		},
	}
	adminURL := defaultAdminURL
	if v, ok := lookup(envAdminURL); ok && v != "" {
		adminURL = v
	}
	configPath, _ := lookup(envConfig)

	pf := root.PersistentFlags()
	pf.StringVar(&opts.ConfigPath, "config", configPath, "path to rubicon.yaml (env "+envConfig+")")
	pf.StringVar(&opts.AdminURL, "admin-url", adminURL, "Admin API base URL (env "+envAdminURL+")")
	pf.StringVarP(&opts.Output, "output", "o", string(outputTable), "output format: json or table")

	for _, f := range subcommands() {
		root.AddCommand(f(opts))
	}
	return root
}

func execute(ctx context.Context, args []string, stdout, stderr io.Writer, lookup func(string) (string, bool)) int {
	root := newRootCmd(lookup)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	if err := root.ExecuteContext(ctx); err != nil {
		_, _ = fmt.Fprintln(stderr, "rubiconctl:", err)
		return 1
	}
	return 0
}
