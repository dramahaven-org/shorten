package main

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

type boolRow struct {
	value bool
	err   error
}

func (r boolRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*(dest[0].(*bool)) = r.value
	return nil
}

type fakeTarget struct {
	calls []string
	fail  bool
}

func (f *fakeTarget) QueryRow(_ context.Context, query string, args ...any) pgx.Row {
	f.calls = append(f.calls, query)
	if f.fail {
		return boolRow{err: fmt.Errorf("database unavailable")}
	}
	if strings.Contains(query, "to_regclass") {
		return boolRow{value: args[0] != "public.\"missing\""}
	}
	return boolRow{value: strings.Contains(query, `"drama"`)}
}
func TestPopulatedTargetsChecksBeforeMigration(t *testing.T) {
	f := &fakeTarget{}
	got, err := populatedTargets(context.Background(), f, []string{"account", "download", "missing", "drama", "episode"})
	if err != nil || len(got) != 1 || got[0] != "drama" {
		t.Fatalf("got %v err %v", got, err)
	}
	if len(f.calls) != 5 {
		t.Fatalf("unexpected query count %d", len(f.calls))
	}
	f.fail = true
	if _, err := populatedTargets(context.Background(), f, []string{"drama"}); err == nil {
		t.Fatal("ignored database error")
	}
}
