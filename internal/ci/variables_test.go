package ci

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/git"
	"github.com/mmrzaf/gitman/internal/postgres"
	"github.com/mmrzaf/gitman/internal/postgres/pgtest"
	"github.com/mmrzaf/gitman/internal/repo"
)

func TestValidateVariable(t *testing.T) {
	for _, name := range []string{"NPM_CONFIG_REGISTRY", "_PRIVATE", "A1", "PATH"} {
		if err := ValidateVariable(name, "value"); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, value := range map[string]string{
		"lowercase":                "x",
		"1LEADING_DIGIT":           "x",
		"HAS-DASH":                 "x",
		"":                         "x",
		"GITMAN_COMMIT":            "x",
		strings.Repeat("A", 129):   "x",
		"LINE_BREAK":               "a\nb",
		"TOO_LONG":                 strings.Repeat("a", MaxEnvValueLen+1),
		"NUL":                      "a\x00b",
		"GITMAN_WORKSPACE_HOST":    "/tmp",
		"ESCAPE_SEQUENCE_IN_VALUE": "\x1b[31m",
	} {
		if err := ValidateVariable(name, value); apperr.KindOf(err) != apperr.KindInvalid {
			t.Errorf("%q=%q: err = %v, want invalid", name, value, err)
		}
	}
	if err := ValidateVariable("EMPTY", ""); err != nil {
		t.Errorf("an empty value: %v", err)
	}
}

// The schema holds the same rule as the service, so a row written by any
// other path cannot reach a run.
func TestInstanceVariablesTableRefusesWhatValidationRefuses(t *testing.T) {
	db := pgtest.Open(t)
	for _, name := range []string{"lower", "GITMAN_X", "1A", strings.Repeat("A", 129)} {
		if _, err := db.Pool.Exec(t.Context(), `INSERT INTO instance_variables (name, value) VALUES ($1, 'x')`, name); err == nil {
			t.Errorf("the table took %q", name)
		}
	}
}

func TestVariablesAreSetReplacedAndRemoved(t *testing.T) {
	db := pgtest.Open(t)
	ctx := t.Context()
	s := NewService(db)
	if err := s.SetVariable(ctx, "MIRROR", "https://mirror.invalid/a", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetVariable(ctx, "MIRROR", "https://mirror.invalid/b", ""); err != nil {
		t.Fatal(err)
	}
	variables, err := s.Variables(ctx)
	if err != nil || len(variables) != 1 || variables[0].Value != "https://mirror.invalid/b" {
		t.Fatalf("variables = %+v, %v", variables, err)
	}
	if err := s.DeleteVariable(ctx, "MIRROR", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVariable(ctx, "MIRROR", ""); !errors.Is(err, ErrVariableNotFound) {
		t.Fatalf("removing a missing variable: %v", err)
	}
	var events int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE action LIKE 'variable.%' AND admin_only`).Scan(&events); err != nil || events != 3 {
		t.Fatalf("admin-only variable events = %d, %v", events, err)
	}
}

func TestVariablesStopAtTheLimit(t *testing.T) {
	db := pgtest.Open(t)
	ctx := t.Context()
	s := NewService(db)
	for i := range MaxInstanceVariables {
		if err := s.SetVariable(ctx, fmt.Sprintf("V%d", i), "x", ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetVariable(ctx, "ONE_MORE", "x", ""); apperr.KindOf(err) != apperr.KindInvalid {
		t.Fatalf("past the limit: %v", err)
	}
	if err := s.SetVariable(ctx, "V0", "replaced", ""); err != nil {
		t.Fatalf("replacing at the limit: %v", err)
	}
}

// A run keeps the variables it was created with: an edit after it was
// queued changes neither what its worker runs nor what its page shows.
func TestRunsKeepTheVariablesTheyWereCreatedWith(t *testing.T) {
	db := pgtest.Open(t)
	ctx := t.Context()
	seedRepo(t, db, "r1", "demo")
	s := NewService(db)
	for name, value := range map[string]string{"MIRROR": "https://mirror.invalid", "REGION": "north", "SHARED": "instance"} {
		if err := s.SetVariable(ctx, name, value, ""); err != nil {
			t.Fatal(err)
		}
	}
	pipeline := []byte("image: alpine:3.20\nenv:\n  SHARED: pipeline\ntargets:\n  staging:\n    branch: main\n    env:\n      REGION: south\nsteps:\n  - name: build\n    run: env\n")
	var created *Created
	if err := db.Tx(ctx, func(tx postgres.Tx) error {
		var err error
		created, err = s.CreateTx(ctx, tx, CreateParams{RepoID: "r1", Commit: strings.Repeat("a", 40), RefKind: git.KindBranch, RefName: "main",
			Trigger: TriggerPush, Pipeline: pipeline, Decision: repo.Decision{}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetVariable(ctx, "MIRROR", "https://changed.invalid", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteVariable(ctx, "REGION", ""); err != nil {
		t.Fatal(err)
	}

	if err := s.RegisterWorker(ctx, "w", "host"); err != nil {
		t.Fatal(err)
	}
	claim, err := s.ClaimNext(ctx, "w", time.Minute, []string{"alpine:3.20"})
	if err != nil || claim == nil || claim.RunID != created.ID {
		t.Fatalf("claim = %+v, %v", claim, err)
	}
	want := map[string]string{"MIRROR": "https://mirror.invalid", "REGION": "north", "SHARED": "instance"}
	if fmt.Sprint(claim.InstanceVariables) != fmt.Sprint(want) {
		t.Fatalf("claimed variables = %v, want %v", claim.InstanceVariables, want)
	}

	cfg, err := Parse(pipeline)
	if err != nil {
		t.Fatal(err)
	}
	env := cfg.ResolvedEnv(RunContext{Repo: "demo", RunNumber: 1, Commit: strings.Repeat("a", 40), RefKind: git.KindBranch, RefName: "main", Target: "staging"}, claim.InstanceVariables)
	if env["MIRROR"] != "https://mirror.invalid" || env["SHARED"] != "pipeline" || env["REGION"] != "south" || env["GITMAN_TARGET"] != "staging" {
		t.Fatalf("resolved env = %v", env)
	}

	detail, err := s.Run(ctx, "r1", created.Number)
	if err != nil {
		t.Fatal(err)
	}
	got := fmt.Sprint(detail.Variables)
	if wantShown := "[{MIRROR https://mirror.invalid false} {REGION north true} {SHARED instance true}]"; got != wantShown {
		t.Fatalf("run page variables = %s, want %s", got, wantShown)
	}
}

func TestRunsCreatedWithoutVariablesShowNone(t *testing.T) {
	db := pgtest.Open(t)
	ctx := context.Background()
	seedRepo(t, db, "r1", "demo")
	s := NewService(db)
	if err := db.Tx(ctx, func(tx postgres.Tx) error {
		_, err := s.CreateTx(ctx, tx, CreateParams{RepoID: "r1", Commit: strings.Repeat("a", 40), RefKind: git.KindBranch, RefName: "main",
			Trigger: TriggerManual, Pipeline: []byte("image: alpine:3.20\nsteps:\n  - name: b\n    run: true\n")})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	detail, err := s.Run(ctx, "r1", 1)
	if err != nil || detail.Variables != nil {
		t.Fatalf("variables = %v, %v", detail.Variables, err)
	}
}
