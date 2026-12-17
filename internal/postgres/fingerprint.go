package postgres

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"strings"
)

// expectedSchema is the fingerprint of the schema this binary's migrations
// produce on PostgreSQL 18. TestSchemaGolden checks it against a freshly
// migrated database and rewrites it with UPDATE_SCHEMA_GOLDEN=1.
//
//go:embed schema.sha256
var expectedSchema string

// ExpectedSchemaFingerprint is the fingerprint the migrations produce.
func ExpectedSchemaFingerprint() string { return strings.TrimSpace(expectedSchema) }

// SchemaDescription describes the live schema the connection works in:
// every column with its type, nullability and default, every index with
// its definition, and every constraint with its definition, one per line
// in a fixed order and without the schema's own name. Nullability is read
// from the columns, not from the NOT NULL constraints PostgreSQL 18 also
// lists, so the description does not change with that version. Two databases with
// the same description have the same tables, indexes and constraints. Ordering
// collates with "C": other collations order names with underscores differently,
// which would change the fingerprint without any schema difference.
func (d *DB) SchemaDescription(ctx context.Context) (string, error) {
	var schema string
	if err := d.Q.QueryRow(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		return "", fmt.Errorf("read the current schema: %w", err)
	}
	var b strings.Builder
	// Only the schema's own tables count: a view, or a table, index or
	// constraint that an extension such as pg_stat_statements installed
	// in the schema, is not Gitman's and does not make it drift.
	const ownTables = `
		SELECT c.oid FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = $1 AND c.relkind IN ('r', 'p')
		  AND NOT EXISTS (SELECT 1 FROM pg_depend d
		                  WHERE d.classid = 'pg_class'::regclass AND d.objid = c.oid AND d.deptype = 'e')`
	queries := []string{
		`SELECT format('column %s.%s %s null=%s default=%s', a.attrelid::regclass, a.attname,
		               format_type(a.atttypid, a.atttypmod), CASE WHEN a.attnotnull THEN 'NO' ELSE 'YES' END,
		               COALESCE(pg_get_expr(ad.adbin, ad.adrelid), ''))
		 FROM pg_attribute a LEFT JOIN pg_attrdef ad ON ad.adrelid = a.attrelid AND ad.adnum = a.attnum
		 WHERE a.attrelid IN (` + ownTables + `) AND a.attnum > 0 AND NOT a.attisdropped
		 ORDER BY a.attrelid::regclass::text COLLATE "C", a.attnum`,
		`SELECT format('index %s %s %s', i.indrelid::regclass, i.indexrelid::regclass, pg_get_indexdef(i.indexrelid))
		 FROM pg_index i WHERE i.indrelid IN (` + ownTables + `)
		 ORDER BY i.indrelid::regclass::text COLLATE "C", i.indexrelid::regclass::text COLLATE "C"`,
		`SELECT format('constraint %s %s %s', c.conrelid::regclass, c.conname, pg_get_constraintdef(c.oid))
		 FROM pg_constraint c
		 WHERE c.conrelid IN (` + ownTables + `) AND c.contype <> 'n'
		 ORDER BY c.conrelid::regclass::text COLLATE "C", c.conname COLLATE "C"`,
	}
	for _, query := range queries {
		rows, err := d.Q.Query(ctx, query, schema)
		if err != nil {
			return "", fmt.Errorf("describe the schema: %w", err)
		}
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				rows.Close()
				return "", err
			}
			b.WriteString(strings.ReplaceAll(line, schema+".", ""))
			b.WriteByte('\n')
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return "", fmt.Errorf("describe the schema: %w", err)
		}
	}
	return b.String(), nil
}

// SchemaFingerprint is the SHA-256 of SchemaDescription.
func (d *DB) SchemaFingerprint(ctx context.Context) (string, error) {
	description, err := d.SchemaDescription(ctx)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(description))
	return hex.EncodeToString(sum[:]), nil
}

// CheckSchema refuses a fully migrated database whose schema is not what
// its migrations produce: a column, index or constraint changed or
// removed by hand, or a ledger that records a migration whose effect is
// missing. It returns the live fingerprint either way.
func (d *DB) CheckSchema(ctx context.Context) (string, error) {
	live, err := d.SchemaFingerprint(ctx)
	if err != nil {
		return "", err
	}
	if live != ExpectedSchemaFingerprint() {
		return live, fmt.Errorf("the database schema (fingerprint %.12s) is not what this version's migrations produce (%.12s); a table, column, index or constraint was changed outside Gitman", live, ExpectedSchemaFingerprint())
	}
	return live, nil
}
