package fleet

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/driver"
	"github.com/kucial/cloud-print-service/server/internal/observ"
)

// A status probe must not erase the "which document caused this" pointer: operators
// debug a flapping printer by looking at the last job that touched it.
func TestPollPreservesLastJob(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr, err := NewManager([]domain.Printer{
		{PrinterID: "p1", Name: "p1", Driver: "mock", Host: "x", Enabled: true,
			Mock: &domain.MockCfg{State: "idle"}},
	}, log, observ.NewBus(), ManagerOpts{PollInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	p, _ := mgr.Get("p1")
	p.NoteJob("job_42", domain.JobPrinted)
	mgr.ProbeAll(context.Background())
	mgr.ProbeAll(context.Background())

	got := p.Cached()
	if got.LastJob == nil {
		t.Fatal("last_job pointer was wiped by a status probe")
	}
	if got.LastJob.JobID != "job_42" || got.LastJob.State != domain.JobPrinted {
		t.Fatalf("wrong last job: %+v", got.LastJob)
	}
	if got.State != domain.StateIdle {
		t.Fatalf("state = %q", got.State)
	}
}

// Usability requires positive evidence: never polled, offline, or consumable-out all
// mean "not usable", and unknown must never be reported as usable.
func TestUsableRequiresEvidence(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	mgr, err := NewManager([]domain.Printer{
		{PrinterID: "unprobed", Driver: "mock", Host: "x", Enabled: true, Mock: &domain.MockCfg{}},
		{PrinterID: "out", Driver: "mock", Host: "x", Enabled: true, Mock: &domain.MockCfg{State: "media_out"}},
		{PrinterID: "off", Driver: "mock", Host: "x", Enabled: true, Mock: &domain.MockCfg{Offline: true}},
		{PrinterID: "disabled", Driver: "mock", Host: "x", Enabled: false, Mock: &domain.MockCfg{}},
		{PrinterID: "ok", Driver: "mock", Host: "x", Enabled: true, Mock: &domain.MockCfg{State: "idle"}},
	}, log, observ.NewBus(), ManagerOpts{PollInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close()

	// Before any probe, nothing is known — "unknown" must never read as usable.
	if p, _ := mgr.Get("unprobed"); p.View().Usable {
		t.Fatal("a printer that has never been observed must not be usable")
	}
	mgr.ProbeAll(context.Background())

	want := map[string]bool{
		"unprobed": true, // it is a healthy mock, now observed
		"out":      false,
		"off":      false,
		"disabled": false,
		"ok":       true,
	}
	for id, expect := range want {
		p, _ := mgr.Get(id)
		if got := p.View().Usable; got != expect {
			t.Errorf("%s usable = %v, want %v (state %q)", id, got, expect, p.Cached().State)
		}
	}

	// The dashboard filter is what a WMS uses to raise an alarm.
	no := map[string]bool{}
	for _, v := range mgr.List(Filter{Usable: boolp(false)}) {
		no[v.PrinterID] = true
	}
	if len(no) != 3 {
		t.Fatalf("usable=false should list out/off/disabled, got %v", no)
	}
	if !no["out"] || no["ok"] {
		t.Fatalf("filter picked the wrong printers: %v", no)
	}
}

func boolp(b bool) *bool { return &b }

// Sync starts a poller for every new printer, so a caller that also calls StartPolling
// used to give each device two pollers sharing one status socket — which made healthy
// printers look offline. One poller per printer, enforced.
func TestOnlyOnePollerPerPrinter(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := NewManager(nil, log, observ.NewBus(), ManagerOpts{PollInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := m.Registry().Upsert(SourceConfig, "", domain.Printer{
		PrinterID: "p1", Driver: "mock", Host: "h", Enabled: true,
		Mock: &domain.MockCfg{State: "idle"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// Both of these are safe no-ops for an already-polled printer.
	m.StartPolling(ctx)
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}

	p, ok := m.Get("p1")
	if !ok {
		t.Fatal("printer missing after sync")
	}
	time.Sleep(150 * time.Millisecond)
	if !p.polling.Load() {
		t.Fatal("expected exactly one active poller")
	}
	st := p.Cached()
	if st.State != domain.StateIdle {
		t.Fatalf("healthy printer reported %q (offline means pollers collided)", st.State)
	}
}

func TestTogglePrinterEnabled(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := NewManager([]domain.Printer{
		{PrinterID: "p1", Driver: "mock", Host: "h", Enabled: true,
			Mock: &domain.MockCfg{State: "idle"}},
	}, log, observ.NewBus(), ManagerOpts{PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()

	ctx := context.Background()
	m.ProbeAll(ctx)
	p, _ := m.Get("p1")
	if v := p.View(); !v.Usable || v.Status.State != domain.StateIdle {
		t.Fatalf("initial view = usable:%v state:%q, want true/idle", v.Usable, v.Status.State)
	}

	// Disabling sets enabled=false and usable=false while preserving the physical printer's
	// real status (idle), so operators can distinguish hardware readiness from server disable.
	off := false
	if _, err := m.Registry().UpdateMetadata("p1", MetadataPatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if v := p.View(); v.Enabled || v.Usable || v.Status.State != domain.StateIdle {
		t.Fatalf("after disable: enabled=%v usable=%v state=%q, want false/false/idle", v.Enabled, v.Usable, v.Status.State)
	}
	m.ApplyStatus("p1", domain.Status{State: domain.StateMediaOut, ObservedAt: time.Now().UTC().Add(time.Second)})
	if v := p.View(); v.Usable || v.Status.State != domain.StateMediaOut {
		t.Fatalf("after ApplyStatus while disabled: usable=%v state=%q, want false/media_out", v.Usable, v.Status.State)
	}

	// Re-enabling immediately reflects the live hardware state without waiting for PollInterval.
	m.ApplyStatus("p1", domain.Status{State: domain.StateIdle, ObservedAt: time.Now().UTC().Add(2 * time.Second)})
	on := true
	if _, err := m.Registry().UpdateMetadata("p1", MetadataPatch{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if v := p.View(); !v.Enabled || !v.Usable || v.Status.State != domain.StateIdle {
		t.Fatalf("after re-enable: enabled=%v usable=%v state=%q, want true/true/idle", v.Enabled, v.Usable, v.Status.State)
	}
}

// A direct-USB printer on a Windows local-queue agent keeps the Zebra driver's
// profile, but the server has no printer socket for it: the agent owns dispatch.
// No direct operation may dial the agent's host/port or claim diagnostics.
func TestQueuedAgentPrinterNeverDials(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	dialed := make(chan struct{}, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
			dialed <- struct{}{}
		}
	}()

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m, err := NewManagerWithRegistry(NewRegistry(), log, observ.NewBus(), ManagerOpts{PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	if err := m.Registry().upsert(SourceAgent, "win7", domain.Printer{
		PrinterID: "win7-usb1", Driver: printer.DriverZebra, Host: "127.0.0.1", Port: port,
		QueueAgent: "win7", Enabled: true,
	}, [32]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := m.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, ok := m.Get("win7-usb1")
	if !ok {
		t.Fatal("printer missing after sync")
	}

	if n, err := p.Send(context.Background(), []byte("^XA^XZ")); n != 0 || !errors.Is(err, driver.ErrNotSupported) {
		t.Fatalf("Send = %d, %v; want 0, ErrNotSupported", n, err)
	}
	if _, err := p.Dispatch(context.Background(), driver.Doc{Data: []byte("^XA^XZ")}); !errors.Is(err, driver.ErrNotSupported) {
		t.Fatalf("Dispatch err = %v; want ErrNotSupported", err)
	}
	if info, err := p.Identify(context.Background()); info != nil || !errors.Is(err, driver.ErrNotSupported) {
		t.Fatalf("Identify = %v, %v; want nil, ErrNotSupported", info, err)
	}
	if err := p.Cancel(context.Background()); !errors.Is(err, driver.ErrNotSupported) {
		t.Fatalf("Cancel err = %v; want ErrNotSupported", err)
	}
	if _, err := p.HostConfig(context.Background()); !errors.Is(err, driver.ErrNotSupported) {
		t.Fatalf("HostConfig err = %v; want ErrNotSupported", err)
	}
	if _, err := p.HostDirectory(context.Background()); !errors.Is(err, driver.ErrNotSupported) {
		t.Fatalf("HostDirectory err = %v; want ErrNotSupported", err)
	}
	if err := p.Control(context.Background(), "^XA^XZ"); !errors.Is(err, driver.ErrNotSupported) {
		t.Fatalf("Control err = %v; want ErrNotSupported", err)
	}
	if caps := p.Capabilities(); len(caps) != 1 || caps[0] != "test_print" {
		t.Fatalf("Capabilities = %v; want only test_print", caps)
	}
	if st, err := p.Status(context.Background()); err != nil || st.State != domain.StateUnknown {
		t.Fatalf("Status = %+v, %v; want unknown without error", st, err)
	}
	select {
	case <-dialed:
		t.Fatal("a queued agent printer was dialed directly")
	case <-time.After(100 * time.Millisecond):
	}
}
