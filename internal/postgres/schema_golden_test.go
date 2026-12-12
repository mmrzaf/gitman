package postgres_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mmrzaf/gitman/internal/postgres"
	"github.com/mmrzaf/gitman/internal/postgres/pgtest"
)

// TestSchemaGolden pins the migrated schema and the fingerprint the binary
// checks a live database against. A deliberate migration updates both with
// UPDATE_SCHEMA_GOLDEN=1 go test ./internal/postgres; an accidental drift
// fails instead of reaching a release.
func TestSchemaGolden(t *testing.T) {
	ctx := context.Background()
	database := pgtest.Open(t)
	description, err := database.SchemaDescription(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint, err := database.SchemaFingerprint(ctx)
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "schema.golden")
	if os.Getenv("UPDATE_SCHEMA_GOLDEN") == "1" {
		if err := os.WriteFile(golden, []byte(description), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile("schema.sha256", []byte(fingerprint+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if description != string(want) {
		t.Fatalf("schema differs from %s; if this migration is intentional, update it with UPDATE_SCHEMA_GOLDEN=1", golden)
	}
	if _, err := database.CheckSchema(ctx); err != nil {
		t.Fatalf("a freshly migrated database: %v", err)
	}
}

// TestCheckSchemaFindsAChangeMadeByHand: an index dropped outside Gitman is
// found, though the migration ledger still says everything is applied.
func TestCheckSchemaFindsAChangeMadeByHand(t *testing.T) {
	ctx := context.Background()
	database := pgtest.Open(t)
	if _, err := database.Pool.Exec(ctx, `DROP INDEX idx_runs_repo_target_admitted`); err != nil {
		t.Fatal(err)
	}
	live, err := database.CheckSchema(ctx)
	if err == nil || !strings.Contains(err.Error(), "changed outside Gitman") || live == postgres.ExpectedSchemaFingerprint() {
		t.Fatalf("CheckSchema = %s, %v", live, err)
	}
}

// TestCheckSchemaIgnoresWhatIsNotGitmans: a view an operator adds beside
// Gitman's tables, for a report, is not drift.
func TestCheckSchemaIgnoresWhatIsNotGitmans(t *testing.T) {
	ctx := context.Background()
	database := pgtest.Open(t)
	if _, err := database.Pool.Exec(ctx, `CREATE VIEW run_counts AS SELECT repo_id, count(*) FROM runs GROUP BY repo_id`); err != nil {
		t.Fatal(err)
	}
	if _, err := database.CheckSchema(ctx); err != nil {
		t.Fatalf("a view counted as drift: %v", err)
	}
}
