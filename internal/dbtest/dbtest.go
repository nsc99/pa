// Package dbtest gives tests a fresh, migrated Postgres database.
//
// A package that uses New must call Main from its TestMain. Main starts a
// throwaway Postgres cluster (initdb in a temporary directory, Unix socket
// only, no TCP) unless PA_TEST_DATABASE_URL names a server whose user may
// create databases. Tests never skip for lack of a database: run them inside
// `nix develop`, which provides initdb and pg_ctl.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nsc99/pa/internal/db"
)

var adminURL string

// Main runs the package's tests against a throwaway cluster and exits.
func Main(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if url := os.Getenv("PA_TEST_DATABASE_URL"); url != "" {
		adminURL = url
		return m.Run()
	}
	dir, err := socketDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dbtest:", err)
		return 1
	}
	defer os.RemoveAll(dir)
	data := filepath.Join(dir, "data")
	if err := command("initdb", "-D", data, "--auth=trust", "--username=pa", "--locale=C", "--encoding=UTF8", "--no-sync"); err != nil {
		fmt.Fprintln(os.Stderr, "dbtest: initdb failed (run the tests inside `nix develop`):", err)
		return 1
	}
	if err := command("pg_ctl", "-D", data, "-l", filepath.Join(dir, "postgres.log"), "-w",
		"-o", fmt.Sprintf("-F -k %s -c listen_addresses=''", dir), "start"); err != nil {
		log, _ := os.ReadFile(filepath.Join(dir, "postgres.log"))
		fmt.Fprintf(os.Stderr, "dbtest: pg_ctl start failed: %v\n%s", err, log)
		return 1
	}
	defer func() { _ = command("pg_ctl", "-D", data, "-m", "immediate", "-w", "stop") }()
	adminURL = fmt.Sprintf("postgres://pa@/postgres?host=%s&sslmode=disable", dir)
	return m.Run()
}

// socketDir returns a new directory short enough for a Unix socket path
// (about 104 bytes on macOS), falling back to /tmp when TMPDIR is long.
func socketDir() (string, error) {
	dir, err := os.MkdirTemp("", "pa-pg-")
	if err == nil && len(dir) < 80 {
		return dir, nil
	}
	if err == nil {
		os.RemoveAll(dir)
	}
	return os.MkdirTemp("/tmp", "pa-pg-")
}

func command(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	// Inherited libpq and server defaults must not redirect the throwaway cluster.
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PG") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// New creates an empty database, applies the migrations and returns a pool.
// The database is dropped when the test ends.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	if adminURL == "" {
		t.Fatal("dbtest: call dbtest.Main from TestMain")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := pgx.Connect(ctx, adminURL)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	name := "test_" + hex.EncodeToString(suffix)
	if _, err := admin.Exec(ctx, "create database "+name); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgxpool.ParseConfig(adminURL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Database = name
	pool, err := db.OpenConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if admin, err := pgx.Connect(ctx, adminURL); err == nil {
			_, _ = admin.Exec(ctx, "drop database "+name+" with (force)")
			admin.Close(ctx)
		}
	})
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}
