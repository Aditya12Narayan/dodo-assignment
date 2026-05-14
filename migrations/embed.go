// Package migrations embeds the SQL migration files so they ship with the
// binary. Loaded once at startup; idempotent across restarts.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
