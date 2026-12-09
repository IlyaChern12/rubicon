// Package templates embeds the SQL templates of the protection triggers.
package templates

import "embed"

// FS holds the *.sql.tmpl files.
//
//go:embed *.sql.tmpl
var FS embed.FS
