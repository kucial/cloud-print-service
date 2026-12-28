package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

func TestWindowsQueueSpoolerFlagsAndReuse(t *testing.T) {
	for flags, want := range map[uint32]printer.SpoolerStatus{
		0: "queued", 8: "spooling", 16: "printing", 17: "paused", 0x52: "paper_out", 0x22: "offline",
		2: "error", 0x200: "error", 0x400: "error", 0x80: "completed", 0x1000: "completed",
		0x4: "deleting", 0x104: "deleted",
	} {
		if got := matchingSpoolStatus("a", "CPS a", flags); got != want {
			t.Errorf("%x: %s want %s", flags, got, want)
		}
	}
	if matchingSpoolStatus("a", "CPS other", 0x80) != "removed" || matchingSpoolStatus("a", "", 0x80) != "unavailable" {
		t.Fatal("accepted unrelated document")
	}
}

func TestWindowsQueueSpoolerWatchRecovery(t *testing.T) {
	ctx := t.Context()
	updates := make(chan agentapi.SpoolerUpdate, 8)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var u agentapi.SpoolerUpdate
		if r.URL.Path != agentapi.SpoolerStatusPath || r.Header.Get("Authorization") != "Bearer test" || json.NewDecoder(r.Body).Decode(&u) != nil || u.ID != "one" || u.AgentID != "pc" || u.PrinterID != "p" || u.JobID != 42 {
			t.Errorf("unexpected report %+v", u)
		}
		updates <- u
		if len(updates) == 2 {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(204)
	}))
	defer ts.Close()
	c := Config{AgentID: "pc", ServerURL: ts.URL, Token: "test"}
	path := filepath.Join(t.TempDir(), "a.json")
	a := &agent{cfg: c, cli: ts.Client()}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	reopen := func() {
		if a.local != nil {
			must(a.local.db.Close())
		}
		var err error
		a.local, err = openLocal(path, c)
		must(err)
	}
	reopen()
	defer func() { a.local.db.Close() }()
	exec := func(stmt string) { t.Helper(); _, err := a.local.db.Exec(stmt); must(err) }
	calls := 0
	b := newSpoolBackend(c, discoveredPrinter{spoolToken: "private", Profile: spoolProfile("epl")})
	b.timeout = time.Second
	b.submit = func(_ context.Context, _ string, _ string, d []byte) agentapi.SpoolResult {
		calls++
		return agentapi.SpoolResult{Bytes: len(d), JobID: 42}
	}
	must(a.local.save(ctx, "p", agentapi.Delivery{ID: "one", Format: "epl", Data: []byte("N\nP1\n")}))
	exec("UPDATE queue SET state='waiting'")
	must(a.local.dispatch(ctx, "p", "one", b, nil))
	observations := 0
	status := printer.SpoolPrinting
	observe := func(_ context.Context, token, id string, win uint32) printer.SpoolerStatus {
		observations++
		if token != "private" || id != "one" || win != 42 {
			t.Fatal(token, id, win)
		}
		return status
	}
	next := func(want bool, fail bool) {
		t.Helper()
		exec("UPDATE spool_watch SET due=0")
		more, err := a.observeNext(ctx, observe)
		if more != want || (err != nil) != fail {
			t.Fatal(more, err)
		}
	}
	next(false, false) // Receipt not yet acknowledged.
	exec("UPDATE queue SET done=unixepoch()")
	reopen()
	next(true, false)
	next(true, false) // Same status, no network call.
	status = printer.SpoolCompleted
	next(true, true)
	reopen()
	status = printer.SpoolRemoved
	next(true, false) // Report the durable completion after a lost response.
	next(false, false)
	if observations != 3 || calls != 1 || len(updates) != 3 {
		t.Fatal(observations, calls, len(updates))
	}
	for _, want := range []printer.SpoolerStatus{"printing", "completed", "completed"} {
		if got := (<-updates).Status; got != want {
			t.Fatal(got)
		}
	}
}
