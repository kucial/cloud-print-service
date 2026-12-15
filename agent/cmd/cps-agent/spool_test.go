package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

func TestWindowsBackendSelection(t *testing.T) {
	for _, cfg := range []Config{{WindowsBackend: "other"}, {WindowsBackend: "spooler"}, {WindowsBackend: "spooler", WindowsQueues: []windowsQueue{{Name: "A"}, {Name: "a"}}}, {WindowsBackend: "spooler", WindowsQueues: []windowsQueue{{Name: "A", Format: "invalid"}}}} {
		if cfg.validateBackend("windows") == nil {
			t.Fatalf("invalid selection accepted: %+v", cfg)
		}
	}
	cfg := Config{WindowsBackend: "spooler", WindowsQueues: []windowsQueue{{Name: "Packing"}, {Name: "Ship", Format: printer.FormatEPL}}}
	if cfg.validateBackend("linux") == nil {
		t.Fatal("unexpected platform fallback")
	}
	if err := cfg.validateBackend("windows"); err != nil {
		t.Fatal(err)
	}
	old := listUSB
	defer func() { listUSB = old }()
	scanned := false
	listUSB = func() ([]usbDevice, error) { scanned = true; return nil, nil }
	a := &agent{cfg: cfg, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	bs, err := a.initialBackends(context.Background())
	if err != nil || len(bs) != 2 || scanned || profileOf(bs[0]).Driver != printer.DriverWinSpool || profileOf(bs[0]).Formats[0] != printer.FormatZPL || profileOf(bs[1]).Formats[0] != printer.FormatEPL {
		t.Fatalf("unexpected backends: %v, %v", bs, err)
	}
	a.cfg.WindowsBackend = "usb"
	bs, err = a.initialBackends(context.Background())
	if err != nil || !scanned || len(bs) != 0 {
		t.Fatal("USB-only selection ignored")
	}
}

func TestSpoolWholeJob(t *testing.T) {
	a := &agent{registered: true, cfg: Config{Token: "secret"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	p := &localPrinter{Printer: agentapi.Printer{PrinterID: "pc-win-a"}}
	raw := bytes.Repeat([]byte("^XA^FDlabel\x00^FS^XZ"), 5000)
	calls := 0
	b := &spoolBackend{q: windowsQueue{Name: "Queue", Format: "zpl"}, timeout: time.Second, slot: make(chan struct{}, 1), submit: func(ctx context.Context, name, id string, data []byte) agentapi.SpoolResult {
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
		if !b.reserve() || b.reserve() {
			t.Fatal("worker admission failed")
		}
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
