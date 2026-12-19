package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
)

func TestLocalRecovery(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agent.json")
	c := Config{AgentID: "a", ServerURL: "http://localhost"}
	open := func() *localQueue {
		q, err := openLocal(path, c)
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	for _, id := range []string{"waiting", "interrupted"} {
		d := agentapi.Delivery{ID: id, Format: "epl", Data: []byte("one")}
		for range 2 {
			if err := q.save(ctx, "p", d); err != nil {
				t.Fatal(err)
			}
		}
		d.Data = []byte("changed")
		if q.save(ctx, "p", d) == nil {
			t.Fatal("accepted changed payload")
		}
	}
	if _, err := q.db.Exec("UPDATE queue SET state=CASE id WHEN 'waiting' THEN 'waiting' ELSE 'dispatching' END"); err != nil {
		t.Fatal(err)
	}
	q.db.Close()
	q = open()
	defer q.db.Close()
	var n int
	if err := q.db.QueryRow("SELECT count(*) FROM queue WHERE (id='waiting' AND state='waiting' AND data IS NOT NULL) OR (id='interrupted' AND state='sent_unknown' AND data IS NULL)").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
func TestDualLabelLanguages(t *testing.T) {
	q := windowsQueue{Name: "dual", Format: dualLabel, WidthMM: 60, HeightMM: 40, DPI: 203}
	c := Config{WindowsQueues: []windowsQueue{q}}
	if err := c.validateBackend("windows"); err != nil {
		t.Fatal(err)
	}
	if !q.accepts("epl") || !q.accepts("zpl") || q.accepts("pdf") || q.accepts("zpl+epl") || len(q.profile().Formats) != 2 {
		t.Fatal(q)
	}
	db, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	calls := 0
	b := &spoolBackend{q: q, timeout: time.Second, submit: func(ctx context.Context, name, id string, data []byte) agentapi.SpoolResult {
		calls++
		return agentapi.SpoolResult{Bytes: len(data), JobID: 1}
	}}
	for _, d := range []agentapi.Delivery{{ID: "1", Format: "epl", Data: []byte("N\nP1\n")}, {ID: "2", Format: "zpl", Data: []byte("^XA^FDa^FS^XZ")}, {ID: "3", Format: "zpl", Data: []byte("^XA~JA^XZ")}} {
		if err := db.save(t.Context(), "p", d); err != nil {
			t.Fatal(err)
		}
		if _, err := db.db.Exec("UPDATE queue SET state='waiting' WHERE id=?", d.ID); err != nil {
			t.Fatal(err)
		}
		if err := db.dispatch(t.Context(), "p", d.ID, b); (err != nil) != (d.ID == "3") {
			t.Fatal(d.ID, err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestOutboundQueueOneConnection(t *testing.T) {
	peers := map[string]bool{}
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peers[r.RemoteAddr] = true
		if r.Header.Get("Authorization") != "Bearer fake" {
			t.Error("missing auth")
		}
		var in agentapi.QueueSync
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
		}
		calls++
		out := agentapi.QueueDecision{}
		switch calls {
		case 1:
			out.Delivery = &agentapi.Delivery{ID: "a", Format: "epl", Data: []byte("first")}
		case 2:
			out.Stored = in.Pending
			out.Delivery = &agentapi.Delivery{ID: "b", Format: "epl", Data: []byte("second")}
		case 3:
			out.Stored = in.Pending
			out.Cancel = []string{"a"}
		case 4:
			if len(in.Results) != 1 || in.Results[0].State != "cancelled" || in.Claim != "b" {
				t.Errorf("cancel: %+v", in)
			}
			out.Ack = []string{"a"}
			out.Granted = in.Claim
		case 5:
			if len(in.Results) != 1 || in.Results[0].JobID != 42 {
				t.Errorf("receipt: %+v", in)
			}
			out.Ack = []string{"b"}
		}
		json.NewEncoder(w).Encode(out)
	}))
	defer ts.Close()
	c := Config{AgentID: "pc", ServerURL: ts.URL, Token: "fake", WindowsQueues: []windowsQueue{{Name: "Fake", Format: "epl"}}}
	path := filepath.Join(t.TempDir(), "agent.json")
	a := &agent{cfg: c, cli: ts.Client(), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var err error
	a.local, err = openLocal(path, c)
	if err != nil {
		t.Fatal(err)
	}
	defer a.local.db.Close()
	n := 0
	b := a.spoolBackends()[0].(*spoolBackend)
	b.timeout = time.Second
	b.ready = func(context.Context, string) bool { return true }
	b.submit = func(_ context.Context, name, id string, data []byte) agentapi.SpoolResult {
		n++
		if id != "b" || string(data) != "second" {
			t.Error(id)
		}
		return agentapi.SpoolResult{JobID: 42, Bytes: len(data)}
	}
	ctx := context.Background()
	if !a.addBackend(ctx, b) {
		t.Fatal("no queue")
	}
	defer a.shutdown()
	for _, p := range a.printers {
		if p.ln != nil || p.Port != 0 {
			t.Fatal("inbound listener opened")
		}
	}
	for range 6 {
		if _, err = a.syncQueue(ctx, "p", b); err != nil {
			t.Fatal(err)
		}
	}
	ts.Close()
	if n != 1 || len(peers) != 1 {
		t.Fatal(n, peers)
	}
}
