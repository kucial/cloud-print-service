package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

// fakePrinter stands in for a USB printer: it answers ~HI/~HS like a GK888t (captured
// replies), delivers them in small chunks as USB does, and records label bytes.
type fakePrinter struct {
	mu      sync.Mutex
	pending []byte // reply bytes not yet read
	labels  strings.Builder
	wire    strings.Builder // everything written, queries included, in order
	stale   []byte          // a late reply left over from an earlier query
	opens   int
}

const (
	realHI = "\x02GK888t (EPL)-200dpi,V71.17.15Z,8,2104KB\x03\r\n"
	realHS = "\x02030,0,0,0333,000,0,0,0,000,0,0,0\x03\r\n\x02001,0,0,0,1,2,3,0,00000000,1,000\x03\r\n\x021234,0\x03\r\n"
)

type fakePort struct{ p *fakePrinter }

func (f *fakePrinter) open(string) (usbPort, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens++
	if f.stale != nil {
		f.pending = append(f.pending, f.stale...)
		f.stale = nil
	}
	return &fakePort{p: f}, nil
}

func (f *fakePort) Write(b []byte, _ time.Duration) (int, error) {
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	f.p.wire.Write(b)
	switch s := string(b); {
	case strings.HasPrefix(s, printer.CmdHostID):
		f.p.pending = append(f.p.pending, realHI...)
	case strings.HasPrefix(s, printer.CmdHostStatus):
		f.p.pending = append(f.p.pending, realHS...)
	default:
		f.p.labels.Write(b)
	}
	return len(b), nil
}

func (f *fakePort) Read(b []byte, timeout time.Duration) (int, error) {
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	if len(f.p.pending) == 0 {
		f.p.mu.Unlock()
		time.Sleep(min(timeout, 20*time.Millisecond))
		f.p.mu.Lock()
		return 0, errUSBTimeout
	}
	n := copy(b, f.p.pending[:min(len(f.p.pending), 17)]) // dribble: 17 bytes at a time
	f.p.pending = f.p.pending[n:]
	return n, nil
}

func (f *fakePort) Close() error { return nil }

func withFakeUSB(t *testing.T) *fakePrinter {
	t.Helper()
	fp := &fakePrinter{}
	prev := openUSB
	openUSB = fp.open
	t.Cleanup(func() { openUSB = prev })
	return fp
}

func TestUSBQueryReassemblesChunkedHostStatus(t *testing.T) {
	withFakeUSB(t)
	u := &usbPrinter{dev: usbDevice{Path: "fake"}}
	raw, err := u.query(context.Background(), printer.CmdHostStatus)
	if err != nil {
		t.Fatal(err)
	}
	if raw != realHS {
		t.Fatalf("reply not reassembled:\n got %q\nwant %q", raw, realHS)
	}
	st, err := (&usbSink{u: u}).Status(context.Background())
	if err != nil || st.State != printer.StateIdle {
		t.Fatalf("status: %+v err=%v", st, err)
	}
}

// A reply that arrives after its query gave up must not be read as the next answer.
func TestUSBQueryDrainsStaleReply(t *testing.T) {
	fp := withFakeUSB(t)
	fp.stale = []byte(realHI)
	u := &usbPrinter{dev: usbDevice{Path: "fake"}}
	raw, err := u.query(context.Background(), printer.CmdHostStatus)
	if err != nil {
		t.Fatal(err)
	}
	if raw != realHS {
		t.Fatalf("stale ~HI reply leaked into ~HS answer: %q", raw)
	}
}

func TestUSBWritePassesLabelThrough(t *testing.T) {
	fp := withFakeUSB(t)
	u := &usbPrinter{dev: usbDevice{Path: "fake"}}
	label := "^XA^FO50,50^A0N,40,40^FDhello^FS^XZ"
	n, err := (&usbSink{u: u}).Write(context.Background(), []byte(label))
	if err != nil || n != len(label) {
		t.Fatalf("write: n=%d err=%v", n, err)
	}
	if got := fp.labels.String(); got != label {
		t.Fatalf("printer received %q", got)
	}
}

func TestUSBBackendsIdentifyAndName(t *testing.T) {
	withFakeUSB(t)
	prev := listUSB
	listUSB = func() ([]usbDevice, error) {
		return []usbDevice{{Path: "fake", Key: "19J152400112", ID1284: "MFG:Zebra;MDL:ZTC GK888t (EPL);"}}, nil
	}
	t.Cleanup(func() { listUSB = prev })

	bs := usbBackends(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if len(bs) != 1 {
		t.Fatalf("want 1 backend, got %d", len(bs))
	}
	u := bs[0].(*usbPrinter)
	if u.Model() != "GK888t (EPL)-200dpi" {
		t.Fatalf("model %q", u.Model())
	}
	if got := u.Key(); got != "19J152400112" {
		t.Fatalf("key %q: the printer id should be <agent>-<serial>", got)
	}
}

func TestUSBKeyIsStableForLocationIDs(t *testing.T) {
	a := usbKey("6&2b4c1d&0&1")
	if a != usbKey("6&2b4c1d&0&1") || strings.ContainsAny(a, "&#") || !strings.HasPrefix(a, "usb") {
		t.Fatalf("location-based id must hash to a stable, clean name: %q", a)
	}
	if model1284("MANUFACTURER:Zebra Technologies;COMMAND SET:EPL;MODEL:ZTC GK888t (EPL);") != "ZTC GK888t (EPL)" {
		t.Fatal("1284 MODEL not parsed")
	}
}

// Replies without STX/ETX framing (virtual printers, legacy ^HS) end when the line
// goes quiet rather than waiting out the whole timeout.
func TestReadReplyEndsOnQuietForUnframedReplies(t *testing.T) {
	data := []byte("^HS0,0,0,0^HS")
	read := func(p []byte, d time.Duration) (int, error) {
		if len(data) == 0 {
			time.Sleep(min(d, 10*time.Millisecond))
			return 0, errUSBTimeout
		}
		n := copy(p, data)
		data = data[n:]
		return n, nil
	}
	start := time.Now()
	raw, err := readReply(read, "^HS", 3*time.Second)
	if err != nil || raw != "^HS0,0,0,0^HS" {
		t.Fatalf("raw=%q err=%v", raw, err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("waited %v for an unframed reply", time.Since(start))
	}
}

type flakyPort struct {
	failWrites int
	writes     int
	inner      *fakePrinter
}

func (f *flakyPort) Write(b []byte, timeout time.Duration) (int, error) {
	f.writes++
	if f.writes <= f.failWrites {
		return 0, errUSBTimeout
	}
	return (&fakePort{p: f.inner}).Write(b, timeout)
}

func (f *flakyPort) Read(b []byte, timeout time.Duration) (int, error) {
	return (&fakePort{p: f.inner}).Read(b, timeout)
}

func (f *flakyPort) Close() error { return nil }

func TestUSBProbeRetriesUntilPrinterAnswers(t *testing.T) {
	origOpen, origList := openUSB, listUSB
	origAttempts, origDelay := usbProbeAttempts, usbProbeRetryDelay
	t.Cleanup(func() {
		openUSB, listUSB = origOpen, origList
		usbProbeAttempts, usbProbeRetryDelay = origAttempts, origDelay
	})

	usbProbeAttempts = 3
	usbProbeRetryDelay = 5 * time.Millisecond

	fp := &flakyPort{failWrites: 2, inner: &fakePrinter{}}
	listUSB = func() ([]usbDevice, error) {
		return []usbDevice{{Path: `\\?\usb#p1`, Key: "SER1"}}, nil
	}
	openUSB = func(string) (usbPort, error) { return fp, nil }

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	bs := usbBackends(context.Background(), log)
	if len(bs) != 1 {
		t.Fatalf("expected 1 printer after retries, got %d (writes=%d)", len(bs), fp.writes)
	}
	if fp.writes != 3 {
		t.Fatalf("writes = %d, want 3", fp.writes)
	}
}

func TestUSBRescanPicksUpLatePrinterWithoutDisturbingServed(t *testing.T) {
	origOpen, origList := openUSB, listUSB
	origAttempts, origDelay := usbProbeAttempts, usbProbeRetryDelay
	t.Cleanup(func() {
		openUSB, listUSB = origOpen, origList
		usbProbeAttempts, usbProbeRetryDelay = origAttempts, origDelay
	})

	usbProbeAttempts = 1
	usbProbeRetryDelay = time.Millisecond

	p1 := &fakePrinter{}
	p2 := &fakePrinter{}
	p2Ready := false

	listUSB = func() ([]usbDevice, error) {
		return []usbDevice{
			{Path: `\\?\usb#p1`, Key: "SER1"},
			{Path: `\\?\usb#p2`, Key: "SER2"},
		}, nil
	}
	openUSB = func(path string) (usbPort, error) {
		if path == `\\?\usb#p1` {
			return p1.open(path)
		}
		if !p2Ready {
			return &flakyPort{failWrites: 10, inner: p2}, nil
		}
		return p2.open(path)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	a, err := newAgent(Config{ServerURL: "http://127.0.0.1:1", AgentID: "pc7", Token: "tok", BasePort: 0}, "", log)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		a.shutdown()
	})

	// Let Windows assign ephemeral test listeners even when a real agent is running.
	a.cfg.BasePort = 0
	a.nextPort = 0
	// Initial scan finds only p1 (p2 times out).
	bs := usbBackends(ctx, log)
	if len(bs) != 1 {
		t.Fatalf("initial scan: got %d printers, want 1", len(bs))
	}
	if err := a.serveLocal(ctx, bs); err != nil {
		t.Fatalf("serveLocal: %v", err)
	}
	p1OpensBefore := p1.opens

	// p2 powers on; rescan picks up p2 without touching p1.
	p2Ready = true
	if added := a.addDiscovered(ctx, <-a.scanUSB(ctx)); added != 1 {
		t.Fatalf("rescanUSB added %d, want 1", added)
	}
	if p1.opens != p1OpensBefore {
		t.Fatalf("rescan opened already-served p1 (%d -> %d)", p1OpensBefore, p1.opens)
	}
	if a.printerCount() != 2 {
		t.Fatalf("printerCount = %d, want 2", a.printerCount())
	}
}

func TestHeartbeatSkipsBusyPrinterWithoutBlockingUSB(t *testing.T) {
	origOpen := openUSB
	t.Cleanup(func() { openUSB = origOpen })

	opened := 0
	openUSB = func(string) (usbPort, error) {
		opened++
		return (&fakePrinter{}).open("")
	}

	u := &usbPrinter{dev: usbDevice{Path: "p1", Key: "SER1"}, profile: zebraProfile}
	sink, _ := u.Open(context.Background())

	a := &agent{
		cfg: Config{ServerURL: "http://127.0.0.1:1", AgentID: "pc7", Token: "tok"},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		cli: &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})},
		printers: map[string]*localPrinter{
			"pc7-SER1": {
				Printer: agentapi.Printer{PrinterID: "pc7-SER1"},
				profile: zebraProfile,
				backend: u,
				sink:    sink,
			},
		},
	}

	// Hold p.job to simulate an in-flight print job.
	p := a.printers["pc7-SER1"]
	p.job.Lock()
	a.heartbeat(context.Background())
	p.job.Unlock()

	if opened != 0 {
		t.Fatalf("heartbeat touched USB while print job was active (opened=%d)", opened)
	}
	if p.status.State != printer.StatePrinting {
		t.Fatalf("status while busy = %q, want %q", p.status.State, printer.StatePrinting)
	}
}

func TestUSBQueryRespectsContextDeadline(t *testing.T) {
	origOpen := openUSB
	t.Cleanup(func() { openUSB = origOpen })

	var sawWriteTimeout time.Duration
	openUSB = func(string) (usbPort, error) {
		return &timeoutRecordPort{onWrite: func(d time.Duration) { sawWriteTimeout = d }}, nil
	}

	u := &usbPrinter{dev: usbDevice{Path: "p1", Key: "SER1"}, profile: zebraProfile}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := u.query(ctx, printer.CmdHostStatus)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if sawWriteTimeout <= 0 || sawWriteTimeout > 150*time.Millisecond {
		t.Fatalf("write timeout = %v, want <= 150ms (honoring ctx deadline)", sawWriteTimeout)
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("query took %v, ignored 120ms ctx deadline", elapsed)
	}
}

type timeoutRecordPort struct {
	onWrite func(time.Duration)
}

func (p *timeoutRecordPort) Write(_ []byte, d time.Duration) (int, error) {
	if p.onWrite != nil {
		p.onWrite(d)
	}
	return 0, errUSBTimeout
}
func (p *timeoutRecordPort) Read(_ []byte, _ time.Duration) (int, error) { return 0, errUSBTimeout }
func (p *timeoutRecordPort) Close() error                                { return nil }

func TestDiscoverySkipsBusyAndUnidentifiedUSB(t *testing.T) {
	devs := identifiedUSBDevices([]string{"served", "busy", "empty", "invalid", "ready"}, map[string]bool{"served": true}, func(path string) (usbDevice, error) {
		switch path {
		case "served":
			t.Fatal("reopened served printer")
		case "busy":
			return usbDevice{}, io.ErrClosedPipe
		case "empty":
			return usbDevice{Path: path}, nil
		case "invalid":
			return usbDevice{Path: path, ID1284: "garbage"}, nil
		}
		return usbDevice{Path: path, ID1284: "MFG:Zebra;"}, nil
	})
	if len(devs) != 1 || devs[0].Path != "ready" {
		t.Fatalf("probe candidates: %+v", devs)
	}
}

func TestUSBCancellationOwnership(t *testing.T) {
	const path = "fake-port"
	n, err, detached := cancelUSB(path, func() (int, error) { return 7, nil }, func() { t.Error("unexpected cleanup") }, time.Second)
	if n != 7 || err != nil || detached {
		t.Fatalf("completion raced cancellation: %d %v %v", n, err, detached)
	}
	release := make(chan struct{})
	cleaned := make(chan struct{})
	_, err, detached = cancelUSB(path, func() (int, error) { <-release; return 0, io.ErrClosedPipe }, func() {
		activePorts.Delete(path)
		close(cleaned)
	}, time.Millisecond)
	if !detached || err != errUSBTimeout {
		t.Fatalf("stalled cancellation: %v %v", err, detached)
	}
	sink := &usbSink{u: &usbPrinter{dev: usbDevice{Path: "FAKE-port"}, profile: printer.Profile{Driver: printer.DriverESCPR}}}
	if st, err := sink.Status(context.Background()); err == nil || st.State != printer.StateOffline || !strings.Contains(st.Detail, "FAKE-port") {
		t.Errorf("missing pending status: %+v, %v", st, err)
	}
	select {
	case <-cleaned:
		t.Fatal("freed pending request")
	default:
	}
	close(release)
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("late completion leaked handle")
	}
	if st, err := sink.Status(context.Background()); err != nil || st.State != printer.StateUnknown {
		t.Fatalf("pending status survived cleanup: %+v, %v", st, err)
	}
}

type stalledStatusSink struct {
	Sink
	started chan struct{}
}

func (s stalledStatusSink) Status(ctx context.Context) (agentapi.Status, error) {
	close(s.started)
	<-ctx.Done()
	return agentapi.Status{}, ctx.Err()
}

func pollingAgent(p *localPrinter, onHeartbeat func()) *agent {
	return &agent{
		cfg:      Config{ServerURL: "http://localhost", AgentID: "pc", Token: "tok", PollSecs: 1},
		log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		printers: map[string]*localPrinter{p.PrinterID: p},
		cli: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == agentapi.PathHeartbeat {
				onHeartbeat()
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	}
}

func TestJobPreemptsHeartbeat(t *testing.T) {
	started := make(chan struct{})
	p := &localPrinter{Printer: agentapi.Printer{PrinterID: "usb"}, sink: stalledStatusSink{started: started}, status: agentapi.Status{State: printer.StateIdle}}
	a := pollingAgent(p, func() {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { a.heartbeat(ctx); close(done) }()
	<-started
	var label labelState
	start := time.Now()
	label.hold(p)
	defer label.release(p)
	if time.Since(start) > time.Second {
		t.Fatal("job waited for probe timeout")
	}
	<-done
	if p.status.State != printer.StateIdle {
		t.Fatalf("interrupted probe changed status: %+v", p.status)
	}
}

func TestStalledRescanDoesNotStopHeartbeat(t *testing.T) {
	origList, interval := listUSBFiltered, usbRescanInterval
	defer func() { listUSBFiltered, usbRescanInterval = origList, interval }()
	usbRescanInterval = 10 * time.Millisecond
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	listUSBFiltered = func(map[string]bool) ([]usbDevice, error) {
		started <- struct{}{}
		<-release
		return nil, nil
	}
	p := &localPrinter{Printer: agentapi.Printer{PrinterID: "usb"}, sink: &orderSink{}}
	beat := make(chan struct{}, 1)
	a := pollingAgent(p, func() {
		select {
		case beat <- struct{}{}:
		default:
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.registerAndHeartbeat(ctx); close(done) }()
	defer func() { cancel(); close(release); <-done }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("scan never started")
	}
	select {
	case <-beat:
	case <-started:
		t.Fatal("launched overlapping scans")
	case <-time.After(2 * time.Second):
		t.Fatal("scan blocked heartbeat")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("shutdown waited for stalled discovery")
	}
}
