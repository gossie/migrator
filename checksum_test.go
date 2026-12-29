package migrator

import (
	"context"
	"database/sql"
	"embed"
	"strings"
	"testing"
	"testing/fstest"
)

//go:embed checksum_test.go
var testSources embed.FS

func declaredMigration(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "marker declared")
	return err
}

type valueMigration struct{}

func (valueMigration) Name() string { return "value" }
func (valueMigration) Migrate(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "marker value")
	return err
}

type pointerMigration struct{}

func (*pointerMigration) Name() string { return "pointer" }
func (*pointerMigration) Migrate(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "marker pointer")
	return err
}

func TestChecksumFindsSource(t *testing.T) {
	source, err := testSources.ReadFile("checksum_test.go")
	if err != nil {
		t.Fatal(err)
	}
	literal := MigrationFunc(func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "marker literal")
		return err
	})
	trivial := MigrationFunc(func(ctx context.Context, tx *sql.Tx) error {
		_ = "marker trivial"
		return nil
	})
	migrations := map[string]Migration{
		"declared": MigrationFunc(declaredMigration),
		"value":    valueMigration{},
		"pointer":  &pointerMigration{},
		"literal":  literal,
		"trivial":  trivial,
	}
	for changed := range migrations {
		data := strings.Replace(string(source), `"marker `+changed+`"`, `"changed"`, 1)
		sources := fstest.MapFS{"checksum_test.go": {Data: []byte(data)}}
		for name, m := range migrations {
			before, err := checksum(m, testSources)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			after, err := checksum(m, sources)
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if (before != after) != (name == changed) {
				t.Errorf("changing %s: checksum of %s changed: %v", changed, name, before != after)
			}
		}
	}

	viaPointer, err := checksum(&valueMigration{}, testSources)
	if err != nil {
		t.Fatal(err)
	}
	if direct, _ := checksum(valueMigration{}, testSources); direct != viaPointer {
		t.Error("checksum depends on whether a pointer is registered")
	}
}

func TestChecksumErrors(t *testing.T) {
	if _, err := checksum(valueMigration{}, nil); err == nil {
		t.Error("expected an error without sources")
	}
	if _, err := checksum(valueMigration{}, fstest.MapFS{}); err == nil {
		t.Error("expected an error for a missing source file")
	}
	a, b := MigrationFunc(func(context.Context, *sql.Tx) error { return nil }), MigrationFunc(func(context.Context, *sql.Tx) error { return sql.ErrNoRows })
	for _, m := range []Migration{a, b} {
		if _, err := checksum(m, testSources); err == nil || !strings.Contains(err.Error(), "separate lines") {
			t.Errorf("expected an error for ambiguous literals, got %v", err)
		}
	}
}

func TestHashTokens(t *testing.T) {
	base := hashTokens([]byte(`func() { f(a, "x"); return }`))
	same := "func() {\n\t// comment\n\tf(\n\t\ta,\n\t\t\"x\",\n\t)\n\n\treturn\n}"
	if hashTokens([]byte(same)) != base {
		t.Error("formatting and comments must not matter")
	}
	for _, other := range []string{
		`func() { f(a, "x "); return }`,
		`func() { f(b, "x"); return }`,
		`func() { f(a, "x") }`,
	} {
		if hashTokens([]byte(other)) == base {
			t.Errorf("change not detected: %s", other)
		}
	}
}
