package db_test

import (
	"context"
	"strings"
	"testing"

	"github.com/nsc99/pa/internal/db"
	"github.com/nsc99/pa/internal/dbtest"
)

func TestMain(m *testing.M) { dbtest.Main(m) }

func TestMigrateIsIdempotent(t *testing.T) {
	pool := dbtest.New(t) // already migrated once
	ctx := context.Background()
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var tables int
	err := pool.QueryRow(ctx, `select count(*) from information_schema.tables
		where table_schema = 'public' and table_name in ('schedules', 'routine_runs', 'todos', 'outbox')`).Scan(&tables)
	if err != nil || tables != 4 {
		t.Fatalf("expected 4 tables, got %d (%v)", tables, err)
	}
	var applied int
	if err := pool.QueryRow(ctx, `select count(*) from schema_migrations`).Scan(&applied); err != nil || applied != 2 {
		t.Fatalf("expected 2 applied migrations, got %d (%v)", applied, err)
	}
}

func TestOpenDoesNotEchoTheURL(t *testing.T) {
	_, err := db.Open(context.Background(), "postgres://u:hunter2@host:notaport/db")
	if err == nil {
		t.Fatal("expected an error")
	}
	if got := err.Error(); strings.Contains(got, "hunter2") {
		t.Fatalf("error leaks the password: %s", got)
	}
}
