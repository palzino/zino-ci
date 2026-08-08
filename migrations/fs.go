package migrations

import "embed"

// FS contains versioned SQL migrations applied on boot.
//
//go:embed *.sql
var FS embed.FS
