// Package moneyagent embeds the database schema so the backend binary carries its own migrations.
package moneyagent

import "embed"

// SchemaSQL is the P0 baseline. Later changes are numbered files in migrations/.
//
//go:embed schema.sql
var SchemaSQL string

// Migrations holds migrations/NNN_*.sql, applied in name order after SchemaSQL.
//
//go:embed migrations/*.sql
var Migrations embed.FS
