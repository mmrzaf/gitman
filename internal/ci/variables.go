package ci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/mmrzaf/gitman/internal/activity"
	"github.com/mmrzaf/gitman/internal/apperr"
	"github.com/mmrzaf/gitman/internal/postgres"
)

// MaxInstanceVariables bounds how many instance variables there may be,
// the same bound as a pipeline's own env.
const MaxInstanceVariables = MaxEnvVars

// maxVariableName bounds a variable's name, as the schema does.
const maxVariableName = 128

// Variable is one instance variable: an environment variable every
// pipeline gets unless its own env sets the same name. It is not secret;
// anyone who can read a run can read the values it ran with.
type Variable struct {
	Name      string
	Value     string
	UpdatedAt time.Time
	// UpdatedBy is the username of who last set it; empty for the command
	// line or a person who was since removed.
	UpdatedBy string
}

// RunVariable is an instance variable as one run got it.
type RunVariable struct {
	Name  string
	Value string
	// Overridden reports that the run's pipeline or target set the same
	// name, so the step saw the pipeline's value, not this one.
	Overridden bool
}

// ValidateVariable checks an instance variable by the same rules as a
// pipeline's env, since that is what it becomes.
func ValidateVariable(name, value string) error {
	switch {
	case !envKeyPattern.MatchString(name) || len(name) > maxVariableName:
		return apperr.New(apperr.KindInvalid, "a variable name is uppercase letters, digits and underscores, does not start with a digit, and is at most 128 characters")
	case strings.HasPrefix(name, "GITMAN_"):
		return apperr.New(apperr.KindInvalid, fmt.Sprintf("%q starts with the \"GITMAN_\" prefix, which is reserved for Gitman's own variables", name))
	case len(value) > MaxEnvValueLen:
		return apperr.New(apperr.KindInvalid, fmt.Sprintf("the value is %d bytes; the limit is %d", len(value), MaxEnvValueLen))
	case strings.IndexFunc(value, unicode.IsControl) >= 0:
		return apperr.New(apperr.KindInvalid, "the value contains a control character, such as a line break")
	}
	return nil
}

// Variables returns every instance variable, by name.
func (s *Service) Variables(ctx context.Context) ([]Variable, error) {
	rows, err := s.db.Q.Query(ctx, `
		SELECT v.name, v.value, v.updated_at, COALESCE(p.username, '')
		FROM instance_variables v LEFT JOIN people p ON p.id = v.updated_by
		ORDER BY v.name`)
	if err != nil {
		return nil, fmt.Errorf("list instance variables: %w", err)
	}
	defer rows.Close()
	var variables []Variable
	for rows.Next() {
		var v Variable
		if err := rows.Scan(&v.Name, &v.Value, &v.UpdatedAt, &v.UpdatedBy); err != nil {
			return nil, err
		}
		variables = append(variables, v)
	}
	return variables, rows.Err()
}

// SetVariable creates or replaces an instance variable. Runs created from
// now on get the new value; runs already created keep theirs.
func (s *Service) SetVariable(ctx context.Context, name, value, actorID string) error {
	if err := ValidateVariable(name, value); err != nil {
		return err
	}
	return s.db.Tx(ctx, func(tx postgres.Tx) error {
		// The table lock makes the count and the insert one decision, so
		// two admins adding at once cannot pass the limit together.
		if _, err := tx.Exec(ctx, `LOCK TABLE instance_variables IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return err
		}
		var count int
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT count(*), bool_or(name = $1) IS TRUE FROM instance_variables`, name).Scan(&count, &exists); err != nil {
			return err
		}
		if !exists && count >= MaxInstanceVariables {
			return apperr.New(apperr.KindInvalid, fmt.Sprintf("an instance has at most %d variables", MaxInstanceVariables))
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO instance_variables (name, value, updated_by) VALUES ($1, $2, NULLIF($3, ''))
			ON CONFLICT (name) DO UPDATE SET value = EXCLUDED.value, updated_at = now(), updated_by = EXCLUDED.updated_by
		`, name, value, actorID); err != nil {
			return fmt.Errorf("set instance variable: %w", err)
		}
		return activity.RecordAdmin(ctx, tx, "", actorID, activity.VariableSet, name)
	})
}

// ErrVariableNotFound is returned when removing a variable that is not set.
var ErrVariableNotFound = apperr.New(apperr.KindNotFound, "no instance variable has that name")

// DeleteVariable removes an instance variable.
func (s *Service) DeleteVariable(ctx context.Context, name, actorID string) error {
	return s.db.Tx(ctx, func(tx postgres.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM instance_variables WHERE name = $1`, name)
		if err != nil {
			return fmt.Errorf("remove instance variable: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return ErrVariableNotFound
		}
		return activity.RecordAdmin(ctx, tx, "", actorID, activity.VariableDeleted, name)
	})
}

// snapshotVariables reads the instance variables a run being created in tx
// gets, as the JSON object stored with it.
func snapshotVariables(ctx context.Context, tx postgres.Querier) ([]byte, error) {
	var snapshot []byte
	if err := tx.QueryRow(ctx, `SELECT COALESCE(jsonb_object_agg(name, value), '{}'::jsonb) FROM instance_variables`).Scan(&snapshot); err != nil {
		return nil, fmt.Errorf("read instance variables: %w", err)
	}
	return snapshot, nil
}

// decodeVariables reads a run's stored instance variables.
func decodeVariables(raw []byte) (map[string]string, error) {
	variables := map[string]string{}
	if len(raw) == 0 {
		return variables, nil
	}
	if err := json.Unmarshal(raw, &variables); err != nil {
		return nil, errors.Join(errors.New("decode the run's instance variables"), err)
	}
	return variables, nil
}

// runVariables lists the instance variables a run got, marking those its
// pipeline or target replaced. A pipeline that does not parse overrides
// nothing: such a run never started a step.
func runVariables(variables map[string]string, pipeline []byte, target string) []RunVariable {
	if len(variables) == 0 {
		return nil
	}
	overridden := map[string]bool{}
	if cfg, err := Parse(pipeline); err == nil {
		for name := range cfg.Env {
			overridden[name] = true
		}
		if t, ok := cfg.Targets[target]; ok {
			for name := range t.Env {
				overridden[name] = true
			}
		}
	}
	out := make([]RunVariable, 0, len(variables))
	for _, name := range sortedKeys(variables) {
		out = append(out, RunVariable{Name: name, Value: variables[name], Overridden: overridden[name]})
	}
	return out
}
