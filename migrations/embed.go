// Package migrations embeds the SQL schema, so the binary carries the exact
// version of the schema it was built against.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
