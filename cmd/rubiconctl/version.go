package main

import (
	"strconv"

	"github.com/spf13/cobra"

	"github.com/IlyaChern12/rubicon/internal/buildinfo"
)

type versionResult struct {
	buildinfo.Info
}

func (v versionResult) header() []string {
	return []string{"VERSION", "COMMIT", "MODIFIED", "GO"}
}

func (v versionResult) rows() [][]string {
	return [][]string{{v.Version, v.Commit, strconv.FormatBool(v.Modified), v.GoVersion}}
}

func newVersionCmd(opts *globalOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the rubiconctl version",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return opts.printer(cmd.OutOrStdout()).print(versionResult{buildinfo.Read()})
		},
	}
}
