package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

func TestWindowsBackendSelection(t *testing.T) {
	for _, cfg := range []Config{{}, {WindowsBackend: "spooler"}, {WindowsBackend: "direct_usb"}} {
		if err := cfg.validateBackend("windows"); err != nil {
			t.Fatalf("valid selection rejected: %+v: %v", cfg, err)
		}
	}
	bad := Config{WindowsBackend: "usb"}
	if bad.validateBackend("windows") == nil {
		t.Fatal("unknown backend accepted")
	}
	other := Config{WindowsBackend: "spooler"}
	if other.validateBackend("linux") == nil {
		t.Fatal("unexpected platform fallback")
	}
	old := listInstalledQueues
	t.Cleanup(func() { listInstalledQueues = old })
	listInstalledQueues = func() ([]string, error) { return []string{"Packing", "Ship"}, nil }
	a := &agent{cfg: Config{WindowsBackend: "spooler"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	bs := a.spoolBackends(context.Background())
	if len(bs) != 2 || profileOf(bs[0]).Driver != printer.DriverWinSpool {
		t.Fatalf("unexpected backends: %v", bs)
	}
}

func TestLegacyWindowsQueuesAreIgnored(t *testing.T) {
	var cfg Config
	if err := json.Unmarshal([]byte(`{"windows_backend":"spooler","windows_queues":[{"name":"Test"}]}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := cfg.validateBackend("windows"); err != nil {
		t.Fatal(err)
	}
	saved, _ := json.Marshal(cfg)
	if bytes.Contains(saved, []byte("windows_queues")) {
		t.Fatal("legacy queue field persisted")
	}
}

func TestSpoolWholeJob(t *testing.T) {
	a := &agent{registered: true, cfg: Config{Token: "secret"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	p := &localPrinter{Printer: agentapi.Printer{PrinterID: "pc-win-a"}}
	raw := bytes.Repeat([]byte("^XA^FDlabel\x00^FS^XZ"), 5000)
	calls := 0
	b := &spoolBackend{q: windowsQueue{Name: "Queue", Format: "zpl"}, timeout: time.Second, transferTimeout: time.Minute, slot: make(chan struct{}, 1), submit: func(ctx context.Context, name, id string, data []byte) agentapi.SpoolResult {
		calls++
		if _, ok := ctx.Deadline(); !ok || name != "Queue" || id != "req-1" || !bytes.Equal(data, raw) {
			t.Error("incorrect submission")
		}
		return agentapi.SpoolResult{JobID: 42, Bytes: len(data)}
	}}
	for _, tc := range []struct {
		token    string
		data     []byte
		rejected bool
	}{
		{"wrong", raw, true}, {"secret", []byte("^XA~JA^XZ"), true}, {"secret", raw, false},
	} {
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() { defer close(done); defer server.Close(); a.serveSpool(context.Background(), p, b, server) }()
		_ = client.SetDeadline(time.Now().Add(2 * time.Second))
		s, err := agentapi.NewStream(client, agentapi.SpoolKey(tc.token, p.PrinterID), false)
		if tc.token != "secret" {
			if err == nil {
				t.Fatal("invalid key accepted")
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			if b.reserve() {
				t.Fatal("queue was not reserved before ready")
			}
			if err = s.WriteFrame("job", append([]byte("req-1\nzpl\n"), tc.data...)); err != nil {
				t.Fatal(err)
			}
			data, err := s.ReadFrame("result", 4096)
			var r agentapi.SpoolResult
			if err != nil || json.Unmarshal(data, &r) != nil || r.Rejected != tc.rejected || (!r.Rejected && r.JobID != 42) {
				t.Fatalf("reply: %+v err=%v", r, err)
			}
		}
		client.Close()
		<-done
	}
	if calls != 1 {
		t.Fatalf("submitted %d times", calls)
	}
}

func TestSharedZPLFilter(t *testing.T) {
	for _, s := range []string{"^XA^FDOrder! U1^FS^XZ", "^XA^FH^FD_5EID^FS^XZ", "^XA^FDvalue!\tU1^FS^XZ", "!", "^X"} {
		if unsafeSharedZPL([]byte(s)) {
			t.Errorf("unexpected refusal of %q", s)
		}
	}
	for _, s := range []string{"^xa^fdTest~jA^fs^xz", "^XA^FD^IdR:*.*^FS^XZ", "^XA^XFR:TEST.ZPL^FS^XZ", "!  \tu1 setvar", "^XA^FDx\n! U1", "^XA^XZ^XA^hH^XZ", "~HS", " ^HW"} {
		if !unsafeSharedZPL([]byte(s)) {
			t.Errorf("missed command in %q", s)
		}
	}
	data := bytes.Repeat([]byte("^XA^FDHello! U1^FS^XZ"), 1024)
	if n := testing.AllocsPerRun(10, func() { unsafeSharedZPL(data) }); n != 0 {
		t.Fatalf("filter allocated %.0f times", n)
	}
}

func TestSpoolTransferTimeout(t *testing.T) {
	oldQueues := listInstalledQueues
	t.Cleanup(func() { listInstalledQueues = oldQueues })
	listInstalledQueues = func() ([]string, error) { return []string{"Test"}, nil }
	cfg := Config{WindowsBackend: "spooler"}
	if err := cfg.validateBackend("windows"); err != nil || cfg.SpoolTransferTimeoutSeconds != 60 {
		t.Fatalf("default transfer timeout: %v, %d", err, cfg.SpoolTransferTimeoutSeconds)
	}
	for _, bad := range []int{-1, 601} {
		cfg.SpoolTransferTimeoutSeconds = bad
		if err := cfg.validateBackend("windows"); err == nil {
			t.Fatalf("accepted %d", bad)
		}
	}
	for _, delay := range []time.Duration{12 * time.Second, 21 * time.Second} {
		synctest.Test(t, func(t *testing.T) {
			cfg.SpoolTransferTimeoutSeconds = 20
			cfg.Token = "secret"
			a := &agent{cfg: cfg, log: quiet, registered: true}
			b := a.spoolBackends(context.Background())[0].(*spoolBackend)
			b.q.Format = printer.FormatZPL
			p := &localPrinter{Printer: agentapi.Printer{PrinterID: "pc-test"}}
			submitted := false
			b.submit = func(ctx context.Context, queue, id string, data []byte) agentapi.SpoolResult {
				submitted = true
				dl, ok := ctx.Deadline()
				if !ok || time.Until(dl) != 5*time.Second {
					t.Error("missing independent submission budget")
				}
				return agentapi.SpoolResult{JobID: 1, Bytes: len(data)}
			}
			client, server := net.Pipe()
			defer client.Close()
			done := make(chan struct{})
			go func() { defer close(done); defer server.Close(); a.serveSpool(t.Context(), p, b, server) }()
			s, err := agentapi.NewStream(client, agentapi.SpoolKey(cfg.Token, p.PrinterID), false)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(delay)
			err = s.WriteFrame("job", []byte("req\nzpl\n^XA^XZ"))
			if err == nil {
				_, err = s.ReadFrame("result", 4096)
			}
			<-done
			want := delay < 20*time.Second
			if (err == nil) != want || submitted != want || len(b.slot) != 0 {
				t.Fatalf("delay %v submitted=%t err=%v", delay, submitted, err)
			}
		})
	}
}
