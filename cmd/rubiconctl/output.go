package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
)

type outputFormat string

const (
	outputJSON  outputFormat = "json"
	outputTable outputFormat = "table"
)

func (f outputFormat) validate() error {
	if f != outputJSON && f != outputTable {
		return fmt.Errorf("unknown output format %q: use json or table", string(f))
	}
	return nil
}

// tabular is implemented by results that can be shown as a table.
type tabular interface {
	header() []string
	rows() [][]string
}

type printer struct {
	w      io.Writer
	format outputFormat
}

// print writes v as indented JSON or, for tabular values, as an aligned
// table.
func (p printer) print(v any) error {
	t, isTable := v.(tabular)
	if p.format == outputJSON || !isTable {
		enc := json.NewEncoder(p.w)
		enc.SetIndent("", "  ")
		if err := enc.Encode(v); err != nil {
			return fmt.Errorf("encode output: %w", err)
		}
		return nil
	}
	tw := tabwriter.NewWriter(p.w, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, strings.Join(t.header(), "\t"))
	for _, r := range t.rows() {
		_, _ = fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write table: %w", err)
	}
	return nil
}
