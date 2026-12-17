package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestOpenKeepsDataAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	// A space and a "?" in the path must not be read as part of the options.
	dir := filepath.Join(t.TempDir(), "data dir?x")

	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES ('k', 'v')`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}()
	var value string
	if err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = 'k'`).Scan(&value); err != nil || value != "v" {
		t.Fatalf("value = %q, %v; want v", value, err)
	}
	for path, want := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, fileName): 0o600} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("%s has mode %o, want %o", path, got, want)
		}
	}
}

func TestMigrations(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	file := func(sql string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(sql)} }
	openWith := func(files fstest.MapFS) error {
		s, err := open(ctx, dir, files)
		if err != nil {
			return err
		}
		return s.Close()
	}

	one := fstest.MapFS{"0001_a.sql": file(`CREATE TABLE a (x TEXT)`)}
	if err := openWith(one); err != nil {
		t.Fatal(err)
	}

	// A failing migration leaves nothing behind, so it can be fixed and rerun.
	broken := fstest.MapFS{"0001_a.sql": one["0001_a.sql"], "0002_b.sql": file(`CREATE TABLE b (x TEXT); nonsense`)}
	if err := openWith(broken); err == nil {
		t.Fatal("broken migration: want an error")
	}
	two := fstest.MapFS{"0001_a.sql": one["0001_a.sql"], "0002_b.sql": file(`CREATE TABLE b (x TEXT)`)}
	if err := openWith(two); err != nil {
		t.Fatal(err)
	}

	// An older program must not run against a newer database.
	if err := openWith(one); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("older program: got %v, want a newer-database error", err)
	}

	clash := fstest.MapFS{"0001_a.sql": one["0001_a.sql"], "0001_b.sql": file(`SELECT 1`)}
	if err := openWith(clash); err == nil {
		t.Fatal("two migrations with one number: want an error")
	}
}
