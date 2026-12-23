package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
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
	q := newSpoolBackend(Config{}, discoveredPrinter{Profile: spoolProfile(dualLabel)})
	c := Config{WindowsBackend: "spooler"}
	if err := c.validateBackend("windows"); err != nil {
		t.Fatal(err)
	}
	if !q.acceptsFormat("epl") || !q.acceptsFormat("zpl") || q.acceptsFormat("pdf") || q.acceptsFormat("zpl+epl") || len(q.Profile().Formats) != 2 {
		t.Fatal(q)
	}
	db, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	calls := 0
	b := &spoolBackend{printer: q.printer, timeout: time.Second, submit: func(ctx context.Context, name, id string, data []byte) agentapi.SpoolResult {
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
		if err := db.dispatch(t.Context(), "p", d.ID, b, nil); (err != nil) != (d.ID == "3") {
			t.Fatal(d.ID, err)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestQueuePollingIntervals(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		idle, step time.Duration
	}{
		{"balanced", time.Second, 800 * time.Millisecond},
		{"responsive", 500 * time.Millisecond, 500 * time.Millisecond},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
				defer cancel()
				cfg := Config{AgentID: "pc", ServerURL: "http://fake", Token: "fake", QueuePolling: tc.mode}
				q, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), cfg)
				if err != nil {
					t.Fatal(err)
				}
				defer q.db.Close()
				b := newSpoolBackend(cfg, discoveredPrinter{Key: "fake", Profile: spoolProfile("epl")})
				a := &agent{cfg: cfg, log: quiet, local: q, registered: true,
					printers: map[string]*localPrinter{"p": {backend: b}}}
				// Delivery resets the delay. Empty syncs back off to the preset limit.
				want := []time.Duration{0, tc.idle, 100 * time.Millisecond, 200 * time.Millisecond,
					400 * time.Millisecond, tc.step, tc.idle, tc.idle, 100 * time.Millisecond, 3 * time.Second, tc.idle}
				last := time.Now()
				calls := 0
				a.cli = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
					if elapsed := time.Since(last); elapsed != want[calls] {
						t.Errorf("poll %d after %v, want %v", calls+1, elapsed, want[calls])
					}
					last = time.Now()
					calls++
					var out agentapi.QueueDecision
					switch calls {
					case 2:
						out.Delivery = &agentapi.Delivery{ID: "job", Format: "epl", Data: []byte("N\nP1\n")}
					case 8:
						out.Cancel = []string{"job"}
					case 9:
						return nil, errors.New("offline")
					case len(want):
						cancel()
					}
					return jsonResp(200, out), nil
				})}
				a.runQueueWorker(ctx, "p")
				if calls != len(want) {
					t.Fatalf("got %d polls, want %d", calls, len(want))
				}
			})
		})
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
	c := Config{AgentID: "pc", ServerURL: ts.URL, Token: "fake", WindowsBackend: "spooler"}
	path := filepath.Join(t.TempDir(), "agent.json")
	a := &agent{cfg: c, cli: ts.Client(), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	var err error
	a.local, err = openLocal(path, c)
	if err != nil {
		t.Fatal(err)
	}
	defer a.local.db.Close()
	n := 0
	b := newSpoolBackend(c, discoveredPrinter{Key: "fake", Model: "Fake", spoolToken: "test", Profile: spoolProfile("epl")})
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
		if _, err = a.syncQueue(ctx, "p", b, nil); err != nil {
			t.Fatal(err)
		}
	}
	ts.Close()
	if n != 1 || len(peers) != 1 {
		t.Fatal(n, peers)
	}
}

type confirmUSB struct {
	mu       sync.Mutex
	pending  []byte
	statuses int
	labels   bytes.Buffer
}

func (d *confirmUSB) open(string) (usbPort, error) { return &confirmPort{d: d}, nil }

type confirmPort struct{ d *confirmUSB }

func (p *confirmPort) Write(b []byte, _ time.Duration) (int, error) {
	p.d.mu.Lock()
	defer p.d.mu.Unlock()
	switch string(b) {
	case printer.CmdHostStatus:
		if p.d.statuses == 0 {
			p.d.pending = append(p.d.pending, strings.Replace(realHS, "030,0,0,0333,000", "030,0,0,0333,002", 1)...)
		} else {
			p.d.pending = append(p.d.pending, realHS...)
		}
		p.d.statuses++
	default:
		p.d.labels.Write(b)
	}
	return len(b), nil
}

func (p *confirmPort) Read(b []byte, _ time.Duration) (int, error) {
	p.d.mu.Lock()
	defer p.d.mu.Unlock()
	if len(p.d.pending) == 0 {
		return 0, errUSBTimeout
	}
	n := copy(b, p.d.pending)
	p.d.pending = p.d.pending[n:]
	return n, nil
}
func (p *confirmPort) Close() error { return nil }

func TestDirectUSBLocalQueueDispatch(t *testing.T) {
	ctx := context.Background()
	c := Config{WindowsBackend: "direct_usb"}
	oldOpen := openUSB
	oldTimeout, oldSettle := usbQueueConfirmTimeout, usbQueueConfirmSettle
	t.Cleanup(func() {
		openUSB = oldOpen
		usbQueueConfirmTimeout, usbQueueConfirmSettle = oldTimeout, oldSettle
	})
	usbQueueConfirmTimeout, usbQueueConfirmSettle = 500*time.Millisecond, 100*time.Millisecond
	dev := &confirmUSB{}
	openUSB = dev.open
	u := &usbPrinter{dev: usbDevice{Path: "fake-direct", Key: "SER"}, profile: zebraProfile}
	db, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	doc := []byte("^XA^FDhello^FS^XZ")
	if err = db.save(ctx, "p", agentapi.Delivery{ID: "printed", Format: "zpl", Data: doc}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec("UPDATE queue SET state='waiting' WHERE id='printed'"); err != nil {
		t.Fatal(err)
	}
	lp := &localPrinter{Printer: agentapi.Printer{PrinterID: "p"}, backend: u}
	if err = db.dispatch(ctx, "p", "printed", u, lp); err != nil {
		t.Fatal(err)
	}
	var state string
	var win int
	var data []byte
	if err = db.db.QueryRow("SELECT state,win,data FROM queue WHERE id='printed'").Scan(&state, &win, &data); err != nil {
		t.Fatal(err)
	}
	if state != "printed" || win != 0 || data != nil || !bytes.Equal(dev.labels.Bytes(), doc) {
		t.Fatalf("state=%q win=%d data=%v labels=%q", state, win, data, dev.labels.Bytes())
	}
}

func TestDirectUSBLocalQueueUncertainAndFailed(t *testing.T) {
	ctx := context.Background()
	c := Config{WindowsBackend: "direct_usb"}
	oldOpen := openUSB
	oldTimeout, oldSettle := usbQueueConfirmTimeout, usbQueueConfirmSettle
	oldWrite := usbQueueWriteTimeout
	t.Cleanup(func() {
		openUSB = oldOpen
		usbQueueConfirmTimeout, usbQueueConfirmSettle = oldTimeout, oldSettle
		usbQueueWriteTimeout = oldWrite
	})
	// Idle alone never confirms after a complete write, and direct USB keeps full ZPL.
	fp := withFakeUSB(t)
	usbQueueConfirmTimeout, usbQueueConfirmSettle = 80*time.Millisecond, 20*time.Millisecond
	u := &usbPrinter{dev: usbDevice{Path: "fake", Key: "SER"}, profile: zebraProfile}
	db, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), c)
	if err != nil {
		t.Fatal(err)
	}
	defer db.db.Close()
	doc := []byte("^XA~JA^XZ")
	if err = db.save(ctx, "p", agentapi.Delivery{ID: "unknown", Format: "zpl", Data: doc}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec("UPDATE queue SET state='waiting' WHERE id='unknown'"); err != nil {
		t.Fatal(err)
	}
	if err = db.dispatch(ctx, "p", "unknown", u, nil); err != nil {
		t.Fatal(err)
	}
	var state string
	if err = db.db.QueryRow("SELECT state FROM queue WHERE id='unknown'").Scan(&state); err != nil || state != "sent_unknown" {
		t.Fatalf("state=%q err=%v", state, err)
	}
	if got := fp.labels.String(); got != string(doc) {
		t.Fatalf("labels %q", got)
	}

	// Failing to open the USB device writes no bytes and is a definite failure.
	openUSB = func(string) (usbPort, error) { return nil, errors.New("device missing") }
	usbQueueWriteTimeout = 80 * time.Millisecond
	if err = db.save(ctx, "p", agentapi.Delivery{ID: "failed", Format: "zpl", Data: doc}); err != nil {
		t.Fatal(err)
	}
	if _, err = db.db.Exec("UPDATE queue SET state='waiting' WHERE id='failed'"); err != nil {
		t.Fatal(err)
	}
	if err = db.dispatch(ctx, "p", "failed", u, nil); err != nil {
		t.Fatal(err)
	}
	if err = db.db.QueryRow("SELECT state FROM queue WHERE id='failed'").Scan(&state); err != nil || state != "failed" {
		t.Fatalf("state=%q err=%v", state, err)
	}
}

func TestQueueOfflineRecoveryAndFIFO(t *testing.T) {
	ctx := t.Context()
	var requests []agentapi.QueueSync
	a := &agent{cfg: Config{AgentID: "pc", ServerURL: "http://fake"}, log: quiet,
		cli: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var in agentapi.QueueSync
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				return nil, err
			}
			requests = append(requests, in)
			var out agentapi.QueueDecision
			switch len(requests) {
			case 1:
				out.Ack = []string{"interrupted"}
			case 2:
				out.Cancel = []string{"old"}
			case 3:
				out.Ack = []string{"old"}
				out.Granted = in.Claim
			case 4:
				out.Ack = []string{"next"}
			}
			return jsonResp(200, out), nil
		})}}
	q, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), a.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	a.local = q
	for _, d := range []agentapi.Delivery{{ID: "interrupted", Format: "zpl", Data: []byte("first")}, {ID: "old", Format: "epl", Data: []byte("second")}, {ID: "next", Format: "zpl", Data: []byte("third")}} {
		if err := q.save(ctx, "p", d); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.db.Exec("UPDATE queue SET state=CASE id WHEN 'interrupted' THEN 'dispatching' ELSE 'waiting' END"); err != nil {
		t.Fatal(err)
	}
	sync := func(b queuedBackend) {
		t.Helper()
		if _, err := a.syncQueue(ctx, "p", b, nil); err != nil {
			t.Fatal(err)
		}
	}
	sync(nil) // Recover an interrupted result without reopening the database.
	sync(nil) // Reconcile while unplugged.
	if len(requests) != 1 || requests[0].Claim != "" || requests[0].Capacity != 0 || len(requests[0].Results) != 1 || requests[0].Results[0].State != "sent_unknown" {
		t.Fatalf("offline requests: %+v", requests)
	}
	fp := withFakeUSB(t)
	u := &usbPrinter{profile: zebraProfile, dev: usbDevice{Path: "fake", WriteOnly: true}}
	sync(u) // The incompatible head must be cancelled before the next job can run.
	sync(u)
	sync(u)
	if len(requests) != 4 || requests[1].Claim != "" || requests[2].Claim != "next" || len(requests[3].Results) != 1 || requests[3].Results[0].State != "sent_unknown" || fp.labels.String() != "third" {
		t.Fatalf("sync requests: %+v, labels %q", requests, fp.labels.String())
	}
	if ids, err := q.unfinishedPrinters(ctx); err != nil || len(ids) != 0 {
		t.Fatal(ids, err)
	}
}

type partialQueuePort struct{ writes int }

func (p *partialQueuePort) Write(b []byte, _ time.Duration) (int, error) {
	p.writes++
	return len(b) / 2, errUSBPending
}
func (*partialQueuePort) Read([]byte, time.Duration) (int, error) { return 0, errUSBTimeout }
func (*partialQueuePort) Close() error                            { return nil }

func TestDirectUSBPartialWriteNeverReplayed(t *testing.T) {
	old := openUSB
	t.Cleanup(func() { openUSB = old })
	port := &partialQueuePort{}
	openUSB = func(string) (usbPort, error) { return port, nil }
	u := &usbPrinter{profile: zebraProfile, dev: usbDevice{Path: "fake-partial"}}
	ctx := t.Context()
	q, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	if err := q.save(ctx, "p", agentapi.Delivery{ID: "partial", Format: "zpl", Data: []byte("^XA^XZ")}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.db.Exec("UPDATE queue SET state='waiting'"); err != nil {
		t.Fatal(err)
	}
	if err := q.dispatch(ctx, "p", "partial", u, nil); err != nil {
		t.Fatal(err)
	}
	if err := q.dispatch(ctx, "p", "partial", u, nil); err == nil {
		t.Fatal("duplicate dispatch")
	}
	var state string
	if err := q.db.QueryRow("SELECT state FROM queue WHERE data IS NULL").Scan(&state); err != nil || state != "sent_unknown" || port.writes != 1 {
		t.Fatal(err, state, port.writes)
	}
}

func TestQueuedSpoolSubmissionOutcomes(t *testing.T) {
	for _, tc := range []struct {
		result agentapi.SpoolResult
		want   string
	}{
		{agentapi.SpoolResult{Bytes: 3, JobID: 42}, "spooled"},
		{agentapi.SpoolResult{Bytes: 2, JobID: 42}, "sent_unknown"},
		{agentapi.SpoolResult{Bytes: 3, JobID: 42, Error: "EndDoc failed"}, "sent_unknown"},
		{agentapi.SpoolResult{Error: "worker timed out"}, "sent_unknown"},
		{agentapi.SpoolResult{Rejected: true, JobID: 42}, "sent_unknown"},
		{agentapi.SpoolResult{Rejected: true, Retryable: true}, "failed"},
	} {
		b := &spoolBackend{timeout: time.Second, submit: func(context.Context, string, string, []byte) agentapi.SpoolResult { return tc.result }}
		got := b.submitQueued(t.Context(), nil, "job", "zpl", []byte("abc"))
		if got.State != tc.want || got.WinID != tc.result.JobID {
			t.Fatalf("%+v: got %+v", tc.result, got)
		}
	}
}

func TestDirectUSBQueueHotplug(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cfg := Config{WindowsBackend: "direct_usb", AgentID: "pc", ServerURL: "http://fake", Token: "durable"}
	q, err := openLocal(filepath.Join(t.TempDir(), "agent.json"), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer q.db.Close()
	dev := &confirmUSB{}
	oldOpen := openUSB
	openUSB = dev.open
	defer func() { openUSB = oldOpen }()
	const id = "pc-serial"
	doc := []byte("^XA^FDone^FS^XZ")
	receipt := make(chan agentapi.QueueReceipt, 1)
	a := &agent{cfg: cfg, local: q, log: quiet, queueStarted: map[string]bool{}}
	registered := false
	a.cli = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case agentapi.PathRegister:
			var in agentapi.RegisterRequest
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				return nil, err
			}
			if len(in.Printers) == 0 {
				if !in.LocalQueue {
					t.Error("missing offline queue flag")
				}
			} else {
				p := in.Printers[0]
				if !p.LocalQueue || p.Port != 0 || p.PrinterID != id {
					t.Errorf("bad USB registration: %+v", p)
				}
				registered = true
			}
			return jsonResp(200, agentapi.RegisterResponse{}), nil
		case agentapi.QueuePath:
			var in agentapi.QueueSync
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				return nil, err
			}
			if !registered || in.PrinterID != id {
				t.Error("queue started before registration")
			}
			var out agentapi.QueueDecision
			switch {
			case len(in.Results) > 0:
				select {
				case receipt <- in.Results[0]:
				default:
				}
				out.Ack = []string{"one"}
			case in.Claim != "":
				out.Granted = in.Claim
			case len(in.Pending) > 0:
				out.Stored = in.Pending
			default:
				out.Delivery = &agentapi.Delivery{ID: "one", Format: "zpl", Data: doc}
			}
			return jsonResp(200, out), nil
		}
		return nil, errors.New("unexpected request")
	})}
	defer func() { cancel(); a.queueWG.Wait(); a.shutdown() }()
	if err := a.register(ctx); err != nil {
		t.Fatal(err)
	}
	u := &usbPrinter{key: "serial", dev: usbDevice{Path: "fake-usb"}, profile: zebraProfile}
	if a.addDiscovered(ctx, []Backend{u, u}) != 1 {
		t.Fatal("duplicate USB registration")
	}
	if err := a.register(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-receipt:
		if r.ID != "one" || r.State != "printed" || r.JobID != 0 {
			t.Fatal(r)
		}
	case <-ctx.Done():
		t.Fatal("no receipt")
	}
	dev.mu.Lock()
	defer dev.mu.Unlock()
	if !bytes.Equal(dev.labels.Bytes(), doc) {
		t.Fatalf("USB output %q", dev.labels.Bytes())
	}
}
