package token

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openTokenDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	return db
}

// The token lifecycle the API relies on, against both stores.
func TestTokenLifecycleOnEveryStore(t *testing.T) {
	stores := map[string]func(t *testing.T) Store{
		"memory": func(t *testing.T) Store { return NewMemoryStore() },
		"sqlite": func(t *testing.T) Store {
			db := openTokenDB(t, filepath.Join(t.TempDir(), "cps.db"))
			t.Cleanup(func() { db.Close() })
			st, err := NewSQLiteStore(context.Background(), db)
			if err != nil {
				t.Fatal(err)
			}
			return st
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s := NewService(open(t), time.Hour)
			tok, secret, err := s.Issue(ctx, IssueRequest{ClientID: "erp", Note: "n"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Verify(ctx, secret); err != nil {
				t.Fatalf("verify: %v", err)
			}
			if err := s.AddPrintJobs(ctx, tok.ID, 2); err != nil {
				t.Fatal(err)
			}
			if err := s.AddPrintJobs(ctx, tok.ID, 1); err != nil {
				t.Fatal(err)
			}
			if got, err := s.Get(ctx, tok.ID); err != nil || got.Uses != 1 || got.LastUsedAt == nil || got.PrintJobs != 3 {
				t.Fatalf("live totals: %+v %v", got, err)
			}
			if got, err := s.store.Get(ctx, tok.ID); err != nil || got.Uses != 0 || got.LastUsedAt != nil || got.PrintJobs != 3 {
				t.Fatalf("only print jobs should be persisted: %+v %v", got, err)
			}
			if err := s.FlushUsage(ctx); err != nil {
				t.Fatal(err)
			}
			if got, err := s.store.Get(ctx, tok.ID); err != nil || got.Uses != 1 || got.LastUsedAt == nil || got.PrintJobs != 3 {
				t.Fatalf("persisted totals: %+v %v", got, err)
			}
			_, _, _ = s.Issue(ctx, IssueRequest{ClientID: "wms"})
			if l, _ := s.List(ctx, "erp"); len(l) != 1 {
				t.Fatalf("list by client: %d", len(l))
			}
			if l, _ := s.List(ctx, ""); len(l) != 2 {
				t.Fatalf("list all: %d", len(l))
			}
			if _, err := s.Revoke(ctx, tok.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Verify(ctx, secret); err == nil {
				t.Fatal("revoked token still verifies")
			}
			if err := s.Delete(ctx, tok.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Get(ctx, tok.ID); !errors.Is(err, ErrNotFound) {
				t.Fatalf("purged token still there: %v", err)
			}
		})
	}
}

// Agent credentials and integration tokens must outlive a server restart.
func TestSQLiteTokensSurviveRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cps.db")
	db := openTokenDB(t, path)
	st, _ := NewSQLiteStore(ctx, db)
	s := NewService(st, time.Hour)
	tok, secret, err := s.Issue(ctx, IssueRequest{ClientID: "agent:pc7", Kind: KindAgent, AgentID: "pc7"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddPrintJobs(ctx, tok.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if err := s.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	db.Close()

	db = openTokenDB(t, path)
	defer db.Close()
	st, _ = NewSQLiteStore(ctx, db)
	s = NewService(st, time.Hour)
	got, err := s.Verify(ctx, secret)
	if err != nil || got.ID != tok.ID || got.AgentID != "pc7" || got.PrintJobs != 1 || got.Uses != 1 {
		t.Fatalf("agent credential lost across restart: %+v %v", got, err)
	}
	if g, err := s.Get(ctx, tok.ID); err != nil || g.Uses != 2 {
		t.Fatalf("use after restart not recorded: %+v %v", g, err)
	}
	next, _, _ := s.Issue(ctx, IssueRequest{ClientID: "erp"})
	if next.ID == tok.ID || next.ID[:6] != "tok_2_" {
		t.Fatalf("token ids must continue after restart: %q", next.ID)
	}
}

func TestSQLiteUsageBatch(t *testing.T) {
	ctx := t.Context()
	db := openTokenDB(t, filepath.Join(t.TempDir(), "cps.db"))
	defer db.Close()
	st, err := NewSQLiteStore(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	s := NewService(st, time.Hour)
	issue := func(client string) (*Token, string) {
		t.Helper()
		tok, secret, err := s.Issue(ctx, IssueRequest{ClientID: client})
		if err != nil {
			t.Fatal(err)
		}
		return tok, secret
	}
	a, key := issue("erp")
	b, other := issue("wms")
	purged, old := issue("old")
	verify := func(secret string) {
		t.Helper()
		if _, err := s.Verify(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	verify(old)
	if err := s.Delete(ctx, purged.ID); err != nil {
		t.Fatal(err)
	}
	verify(other)
	if _, err := s.Revoke(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(ctx, other); !errors.Is(err, ErrRevoked) {
		t.Fatalf("revoked token: %v", err)
	}
	// Fail the second write, regardless of map order, to exercise rollback.
	if _, err := db.Exec(`
		CREATE TABLE writes (id TEXT);
		CREATE TRIGGER track AFTER UPDATE ON tokens BEGIN
		  INSERT INTO writes VALUES (NEW.id);
		END;
		CREATE TRIGGER fail BEFORE UPDATE ON tokens WHEN (SELECT count(*) FROM writes) = 1 BEGIN
		  SELECT RAISE(ABORT, 'write failed');
		END;`); err != nil {
		t.Fatal(err)
	}
	for range 100 {
		verify(key)
	}
	if rows, err := s.List(ctx, "erp"); err != nil || len(rows) != 1 || rows[0].Uses != 100 || rows[0].LastUsedAt == nil {
		t.Fatalf("live usage: %+v %v", rows, err)
	}
	checkWrites := func(want int) {
		t.Helper()
		var n int
		if err := db.QueryRow("SELECT count(*) FROM writes").Scan(&n); err != nil || n != want {
			t.Fatalf("writes = %d, want %d: %v", n, want, err)
		}
	}
	checkWrites(0)
	if err := s.FlushUsage(ctx); err == nil {
		t.Fatal("expected failed transaction")
	}
	checkWrites(0)
	if _, err := db.Exec("DROP TRIGGER fail"); err != nil {
		t.Fatal(err)
	}
	verify(key)
	for range 2 {
		if err := s.FlushUsage(ctx); err != nil {
			t.Fatal(err)
		}
	}
	checkWrites(2)
	if got, err := st.Get(ctx, a.ID); err != nil || got.Uses != 101 {
		t.Fatalf("retried totals: %+v %v", got, err)
	}
	if got, err := st.Get(ctx, b.ID); err != nil || got.Uses != 1 || got.RevokedAt == nil {
		t.Fatalf("revocation lost: %+v %v", got, err)
	}
	if _, err := st.Get(ctx, purged.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("purged token: %v", err)
	}
}
