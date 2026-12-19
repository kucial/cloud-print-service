package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

// Configuration only. Each wire document still has exactly one native language.
const dualLabel printer.Format = "zpl+epl"

type windowsQueue struct {
	WidthMM  float64        `json:"media_width_mm,omitempty"`
	HeightMM float64        `json:"media_height_mm,omitempty"`
	DPI      int            `json:"dpi,omitempty"`
	Name     string         `json:"name"`
	Format   printer.Format `json:"format"`
}

func (q windowsQueue) accepts(format string) bool {
	if q.Format == dualLabel {
		return format == string(printer.FormatZPL) || format == string(printer.FormatEPL)
	}
	return format == string(q.Format)
}
func (q windowsQueue) profile() printer.Profile {
	kind := printer.KindLabel
	switch q.Format {
	case dualLabel:
		return printer.Profile{Kind: printer.KindLabel, Driver: printer.DriverWinSpool, Formats: []printer.Format{printer.FormatZPL, printer.FormatEPL}}
	case printer.FormatESCPOS:
		kind = printer.KindReceipt
	case printer.FormatPCL, printer.FormatPostScript, printer.FormatPDF:
		kind = printer.KindDocument
	}
	return printer.Profile{Kind: kind, Driver: printer.DriverWinSpool, Formats: []printer.Format{q.Format}}
}

// On Windows every job goes through the persistent local queue first. The selected
// backend only decides how the dispatcher hands a stored document to the printer.
func (c *Config) validateBackend(platform string) error {
	if platform != "windows" {
		if c.WindowsBackend != "" || len(c.WindowsQueues) > 0 {
			return errors.New("Windows printing configuration requires Windows")
		}
		return nil
	}
	c.WindowsBackend = strings.ToLower(strings.TrimSpace(c.WindowsBackend))
	switch c.WindowsBackend {
	case "":
		if len(c.WindowsQueues) > 0 {
			c.WindowsBackend = "spooler"
		} else {
			return errors.New("select windows_backend spooler (with windows_queues) or direct_usb")
		}
	case "spooler", "direct_usb":
	default:
		return errors.New("windows_backend must be spooler or direct_usb")
	}
	if c.WindowsBackend == "direct_usb" {
		// Queues may remain in the file while direct USB is selected; they are unused.
		return nil
	}
	if len(c.WindowsQueues) == 0 || len(c.WindowsQueues) > 32 {
		return errors.New("select between 1 and 32 Windows queues")
	}
	if c.SpoolTimeoutSeconds == 0 {
		c.SpoolTimeoutSeconds = 5
	}
	if c.SpoolTimeoutSeconds < 1 || c.SpoolTimeoutSeconds > 60 {
		return errors.New("spool_timeout_seconds must be 1 to 60")
	}
	if c.SpoolTransferTimeoutSeconds == 0 {
		c.SpoolTransferTimeoutSeconds = 60
	}
	if c.SpoolTransferTimeoutSeconds < 1 || c.SpoolTransferTimeoutSeconds > 600 {
		return errors.New("spool_transfer_timeout_seconds must be 1 to 600")
	}
	seen := map[string]bool{}
	for i := range c.WindowsQueues {
		q := &c.WindowsQueues[i]
		q.Name = strings.TrimSpace(q.Name)
		key := strings.ToLower(q.Name)
		if key == "" || strings.ContainsAny(key, "\x00\r\n") || seen[key] {
			return fmt.Errorf("invalid or duplicate Windows queue %q", q.Name)
		}
		seen[key] = true
		if (q.WidthMM == 0) != (q.HeightMM == 0) || q.WidthMM < 0 || q.HeightMM < 0 || q.WidthMM > 600 || q.HeightMM > 1500 || q.DPI < 0 || q.DPI > 1200 {
			return errors.New("invalid queue media dimensions or resolution")
		}
		if q.Format == "" {
			q.Format = printer.FormatZPL
		}
		switch q.Format {
		case dualLabel, printer.FormatZPL, printer.FormatEPL, printer.FormatESCPOS, printer.FormatPCL, printer.FormatPostScript, printer.FormatPDF:
		default:
			return fmt.Errorf("unsupported Windows RAW format %q", q.Format)
		}
	}
	return nil
}

func (a *agent) initialBackends(ctx context.Context) ([]Backend, error) {
	if runtime.GOOS == "windows" || a.cfg.WindowsBackend != "" || len(a.cfg.WindowsQueues) > 0 {
		if a.cfg.WindowsBackend == "direct_usb" {
			return usbBackends(ctx, a.log), nil
		}
		return a.spoolBackends(), nil
	}
	return openBackends(ctx, a.log)
}

func (a *agent) spoolBackends() []Backend {
	out := make([]Backend, 0, len(a.cfg.WindowsQueues))
	for i, q := range a.cfg.WindowsQueues {
		out = append(out, &spoolBackend{
			q: q, port: a.cfg.BasePort + i,
			timeout:         time.Duration(a.cfg.SpoolTimeoutSeconds) * time.Second,
			transferTimeout: time.Duration(a.cfg.SpoolTransferTimeoutSeconds) * time.Second,
			slot:            make(chan struct{}, 1), submit: submitWindows, ready: spoolReady,
		})
	}
	return out
}

// Windows assigns this at process initialization. Keep the common path testable
// with a fake, without loading a driver or touching an installed queue.
type spoolSubmit func(context.Context, string, string, []byte) agentapi.SpoolResult

var submitWindows spoolSubmit
var spoolReady func(context.Context, string) bool
var spoolWorkers = make(chan struct{}, 4)

type spoolBackend struct {
	q               windowsQueue
	port            int // fixed by queue order, including retries after a failed bind
	timeout         time.Duration
	transferTimeout time.Duration
	slot            chan struct{}
	submit          spoolSubmit
	ready           func(context.Context, string) bool
}

func (b *spoolBackend) Name() string  { return "winspool/" + b.q.Name }
func (b *spoolBackend) Model() string { return b.q.Name }
func (b *spoolBackend) Key() string {
	hash := sha256.Sum256([]byte(strings.ToLower(b.q.Name)))
	return fmt.Sprintf("win-%x", hash[:8])
}
func (b *spoolBackend) Profile() printer.Profile { return b.q.profile() }
func (b *spoolBackend) Open(context.Context) (Sink, error) {
	if b.submit == nil {
		return nil, fmt.Errorf("Windows spooler unavailable on %s", runtime.GOOS)
	}
	return b, nil
}
func (*spoolBackend) Close() error { return nil }
func (*spoolBackend) Write(context.Context, []byte) (int, error) {
	return 0, errors.New("spooler requires a complete authenticated job")
}
func (*spoolBackend) Status(context.Context) (agentapi.Status, error) {
	return agentapi.Status{State: printer.StateUnknown, ObservedAt: time.Now().UTC(), Detail: "Windows RAW queue configured. Physical status unavailable."}, nil
}

// Bound memory and worker processes before reading any job body. The server
// owns the FIFO. Closing before "ready" is safe to retry.
func (b *spoolBackend) reserve() bool {
	select {
	case b.slot <- struct{}{}:
	default:
		return false
	}
	select {
	case spoolWorkers <- struct{}{}:
		return true
	default:
		<-b.slot
		return false
	}
}
func (b *spoolBackend) release() { <-spoolWorkers; <-b.slot }

// queuedBackend implementation: the local queue persists the document first, then the
// spooler hands the complete RAW job to the configured Windows queue.
func (b *spoolBackend) acceptsFormat(format string) bool { return b.q.accepts(format) }

func (b *spoolBackend) acceptsDocument(format string, data []byte) bool {
	return b.q.accepts(format) && !(format == string(printer.FormatZPL) && unsafeSharedZPL(data))
}

func (b *spoolBackend) available(ctx context.Context) bool {
	return b.ready != nil && b.ready(ctx, b.q.Name)
}

func (b *spoolBackend) submitQueued(ctx context.Context, _ *localPrinter, id, _ string, data []byte) queueOutcome {
	if b.submit == nil {
		return queueOutcome{State: "failed"}
	}
	sub, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	r := b.submit(sub, b.q.Name, id, data)
	out := queueOutcome{State: "sent_unknown", WinID: r.JobID}
	if r.Rejected && r.JobID == 0 && r.Bytes == 0 {
		out = queueOutcome{State: "failed"}
	} else if !r.Rejected && r.Error == "" && r.JobID != 0 && r.Bytes == len(data) {
		out = queueOutcome{State: "spooled", WinID: r.JobID}
	}
	return out
}

func (a *agent) serveSpool(ctx context.Context, p *localPrinter, b *spoolBackend, c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	token := a.dispatchToken()
	if token == "" {
		return
	}
	reserved := false
	stream, err := agentapi.AcceptSpoolStream(c, agentapi.SpoolKey(token, p.PrinterID), func() bool {
		reserved = a.dispatchToken() == token && b.reserve()
		return reserved
	})
	if reserved {
		defer b.release()
	}
	if err != nil {
		return
	}
	_ = c.SetReadDeadline(time.Now().Add(b.transferTimeout))
	frame, err := stream.ReadFrame("job", agentapi.MaxSpoolBytes+160)
	if err != nil || a.dispatchToken() != token {
		return
	}
	name, rest, ok := bytes.Cut(frame, []byte("\n"))
	format, data, found := bytes.Cut(rest, []byte("\n"))
	result := agentapi.SpoolResult{Rejected: true, Error: "invalid RAW job or queue format"}
	started := time.Now()
	if ok && found && len(name) > 0 && len(name) <= 128 && !bytes.ContainsAny(name, "\x00\r") && string(format) == string(b.q.Format) && len(data) > 0 && len(data) <= agentapi.MaxSpoolBytes {
		if b.q.Format == printer.FormatZPL && unsafeSharedZPL(data) {
			result.Error = "printer control commands are disabled for shared queues"
		} else {
			jobCtx, cancel := context.WithTimeout(ctx, b.timeout)
			result = b.submit(jobCtx, b.q.Name, string(name), data)
			cancel()
		}
		a.log.Info("Windows RAW submission", "printer_id", p.PrinterID, "queue", b.q.Name, "request_id", string(name), "spool_job_id", result.JobID, "bytes", result.Bytes, "duration", time.Since(started), "retryable", result.Retryable, "error", result.Error)
	}
	_ = c.SetWriteDeadline(time.Now().Add(3 * time.Second))
	reply, _ := json.Marshal(result)
	if err := stream.WriteFrame("result", reply); err != nil {
		a.log.Warn("Windows submission acknowledgement failed", "printer_id", p.PrinterID, "err", err)
	}
}

// Scan ASCII command prefixes in place, including commands embedded in a
// batch. This is a precaution for shared queues, not a full ZPL parser.
func unsafeSharedZPL(data []byte) bool {
	field := false
	for i := 0; i+2 < len(data); i++ {
		switch data[i] {
		case '^', '~':
			cmd := [3]byte{data[i], upperASCII(data[i+1]), upperASCII(data[i+2])}
			switch string(cmd[:]) {
			case "^FD", "^FV":
				field = true
			case "^FS", "^XA", "^XZ":
				field = false
			case "~JA", "~JR", "~JC", "^JU", "^ID", "^CC", "~CC", "^CT", "~CT",
				"~HI", "~HS", "^HS", "^HH", "^HW", "^XF":
				return true
			}
		case '\r', '\n':
			// A new line can start an SGD command even after malformed ZPL.
			field = false
		case '!':
			if field || (data[i+1] != ' ' && data[i+1] != '\t') {
				continue
			}
			rest := bytes.TrimLeft(data[i+1:], " \t")
			if len(rest) >= 2 && upperASCII(rest[0]) == 'U' && rest[1] == '1' {
				return true
			}
		}
	}
	return false
}

func upperASCII(c byte) byte {
	if c >= 'a' && c <= 'z' {
		return c - ('a' - 'A')
	}
	return c
}
