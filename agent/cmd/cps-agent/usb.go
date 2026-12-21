package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

// USB tier: talk to a printer through the operating system's own USB printer class
// driver — usbprint.sys on Windows, usblp on Linux. Both expose the printer as a
// bidirectional byte pipe, so the agent can send documents and read status replies
// (~HS for labels, DLE EOT for receipts, PJL for office printers) with no driver swap,
// no libusb and no cgo. The vendor print driver (ZDesigner) stays
// installed and keeps working, because the agent opens the device only for the length
// of one operation.

// usbDevice is a USB printer found by the platform layer.
type usbDevice struct {
	Path   string // what openUSBPort opens: an interface path or /dev/usb/lpN
	Key    string // stable per printer (USB serial, or the port it is plugged into)
	ID1284 string // IEEE-1284 device id, e.g. "MFG:Zebra;MDL:GK888t;…" (may be empty)
	// WriteOnly is a printer interface with no way back (no IN endpoint): it prints,
	// but cannot answer status queries.
	WriteOnly bool
}

// usbPort is one open handle to a device. Timeouts are per call: a read that sees no
// data returns 0, errUSBTimeout.
type usbPort interface {
	Write(p []byte, timeout time.Duration) (int, error)
	Read(p []byte, timeout time.Duration) (int, error)
	Close() error
}

var errUSBPending = errors.New("USB cancellation pending; transfer outcome unknown")
var errUSBTimeout = errors.New("usb i/o timeout")

// Windows reserves a case-folded device path until CloseHandle. A nonzero
// timestamp identifies a detached request still owned by the driver.
var activePorts sync.Map // string -> time.Time

// errNoReply is a query the printer took but did not answer in time.
var errNoReply = errors.New("no reply")

// openUSB and listUSB are swapped out by tests.
var (
	openUSB            = openUSBPort
	listUSB            = listUSBPrinters
	usbProbeAttempts   = 3
	usbProbeRetryDelay = 1 * time.Second
)

type usbPrinter struct {
	dev     usbDevice
	model   string
	key     string // USB serial, or a stable hash of the port for serial-less devices
	profile printer.Profile

	// One pipe carries both label data and status replies, so every operation holds
	// mu: a ~HS must never land in the middle of a label, nor a label eat a reply.
	mu sync.Mutex
	// queueSlot serializes local-queue dispatches for this printer.
	queueSlot sync.Mutex
}

func (u *usbPrinter) Name() string             { return "usb/" + u.key }
func (u *usbPrinter) Model() string            { return u.model }
func (u *usbPrinter) Key() string              { return u.key }
func (u *usbPrinter) Profile() printer.Profile { return u.profile }
func (u *usbPrinter) DeviceID1284() string     { return u.dev.ID1284 }

func (u *usbPrinter) Open(ctx context.Context) (Sink, error) { return &usbSink{u: u}, nil }
func (u *usbPrinter) Close() error                           { return nil }

// open retries briefly when the device is busy (the spooler is printing through it);
// nothing has been sent yet, so retrying cannot duplicate a label.
func (u *usbPrinter) open(ctx context.Context) (usbPort, error) {
	var lastErr error
	for i := 0; i < 10; i++ {
		if err := ctx.Err(); err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return nil, errUSBTimeout
			}
			return nil, err
		}
		port, err := openUSB(u.dev.Path)
		if err == nil {
			if c, ok := port.(interface{ setContext(context.Context) }); ok {
				c.setContext(ctx)
			}
			return port, nil
		}
		if errors.Is(err, errUSBPending) {
			return nil, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, fmt.Errorf("open %s: %w", u.dev.Path, lastErr)
}

// query sends a status or identity command and returns the printer's reply.
func (u *usbPrinter) query(ctx context.Context, cmd string) (string, error) {
	if u.dev.WriteOnly {
		return "", errWriteOnly
	}
	// Server-initiated queries bypass statusFor. A PCL-only printer can
	// render PJL commands as text, so reject them before opening the port.
	if !u.profile.PJL && printer.IsPJLQuery([]byte(cmd)) {
		return "", errors.New("USB printer does not advertise PJL")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	port, err := u.open(ctx)
	if err != nil {
		return "", err
	}
	defer port.Close()

	capTimeout := func(def time.Duration) time.Duration {
		if ctx.Err() != nil {
			return 0
		}
		if d, ok := ctx.Deadline(); ok {
			left := time.Until(d)
			if left <= 0 {
				return 0
			}
			if left < def {
				return left
			}
		}
		return def
	}

	// A reply that arrived after an earlier query gave up would otherwise be read as
	// the answer to this one.
	drain := make([]byte, 512)
	for i := 0; i < 8; i++ {
		dt := capTimeout(30 * time.Millisecond)
		if dt <= 0 {
			return "", errUSBTimeout
		}
		if n, _ := port.Read(drain, dt); n == 0 {
			break
		}
	}
	wt := capTimeout(3 * time.Second)
	if wt <= 0 {
		return "", errUSBTimeout
	}
	if _, err := port.Write([]byte(cmd), wt); err != nil {
		return "", err
	}
	rt := capTimeout(3 * time.Second)
	if rt <= 0 {
		return "", errUSBTimeout
	}
	return readReply(port.Read, cmd, rt)
}

type usbSink struct{ u *usbPrinter }

func (s *usbSink) Write(ctx context.Context, p []byte) (int, error) {
	n, _, err := s.u.writeDevice(ctx, p)
	return n, err
}

// writeDevice reports whether the device was opened, so the local queue can tell a
// definite pre-write failure from an uncertain transfer.
func (u *usbPrinter) writeDevice(ctx context.Context, p []byte) (int, bool, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	port, err := u.open(ctx)
	if err != nil {
		return 0, false, err
	}
	defer port.Close()
	timeout := 30 * time.Second
	if d, ok := ctx.Deadline(); ok {
		timeout = time.Until(d)
		if timeout <= 0 {
			return 0, true, errUSBTimeout
		}
	}
	// n>0 with an error is reported as is: the caller must not retry a partial label.
	n, err := port.Write(p, timeout)
	return n, true, err
}

func (s *usbSink) Status(ctx context.Context) (agentapi.Status, error) {
	// Even a write-only device can have pending Windows I/O. Do not
	// attempt another transfer or assume that unplugging released it.
	if v, ok := activePorts.Load(strings.ToLower(s.u.dev.Path)); ok {
		if since := v.(time.Time); !since.IsZero() {
			err := fmt.Errorf("%w on %s since %s. Check output before resubmitting. If it persists, restart the agent", errUSBPending, s.u.dev.Path, since.Format(time.RFC3339))
			return agentapi.Status{State: printer.StateOffline, ObservedAt: time.Now().UTC(), Detail: err.Error()}, err
		}
	}
	return statusFor(ctx, s.u.profile, s.u.query)
}

func (s *usbSink) Close() error { return nil }

var (
	usbQueueWriteTimeout   = 60 * time.Second
	usbQueueConfirmTimeout = 10 * time.Second
	usbQueueConfirmSettle  = time.Second
)

func (u *usbPrinter) acceptsFormat(format string) bool {
	for _, f := range u.profile.Formats {
		if string(f) == format {
			return true
		}
	}
	return false
}

func (u *usbPrinter) acceptsDocument(format string, _ []byte) bool {
	return u.acceptsFormat(format)
}

func (u *usbPrinter) reserve() bool { return u.queueSlot.TryLock() }
func (u *usbPrinter) release()      { u.queueSlot.Unlock() }

// available checks that the USB device can be opened without writing anything.
func (u *usbPrinter) available(ctx context.Context) bool {
	if v, ok := activePorts.Load(strings.ToLower(u.dev.Path)); ok && !v.(time.Time).IsZero() {
		return false
	}
	if !u.mu.TryLock() {
		return false
	}
	defer u.mu.Unlock()
	actx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	port, err := u.open(actx)
	if err != nil {
		return false
	}
	_ = port.Close()
	return true
}

func (u *usbPrinter) submitQueued(ctx context.Context, lp *localPrinter, _, _ string, data []byte) queueOutcome {
	if lp != nil {
		lp.lockJob()
		defer lp.job.Unlock()
	}
	wctx, cancel := context.WithTimeout(ctx, usbQueueWriteTimeout)
	n, opened, err := u.writeDevice(wctx, data)
	cancel()
	if !opened {
		return queueOutcome{State: "failed"}
	}
	if err != nil || n != len(data) {
		return queueOutcome{State: "sent_unknown"}
	}
	if u.confirmPrinted(ctx) {
		return queueOutcome{State: "printed"}
	}
	return queueOutcome{State: "sent_unknown"}
}

// confirmPrinted accepts only fresh printing -> idle evidence, the same rule the
// server applies to direct printers. Idle alone, write-only devices and protocols
// without completion status remain unconfirmed.
func (u *usbPrinter) confirmPrinted(ctx context.Context) bool {
	switch u.profile.Driver {
	case printer.DriverESCPOS, printer.DriverESCPR:
		return false
	}
	timeout := usbQueueConfirmTimeout
	if timeout <= 0 {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	settle := time.Now().Add(min(usbQueueConfirmSettle, timeout/3))
	printing := false
	for probe := 0; cctx.Err() == nil; probe++ {
		st, err := statusFor(cctx, u.profile, u.query)
		if err != nil || cctx.Err() != nil || st.State == printer.StateUnknown {
			return false
		}
		switch {
		case st.State == printer.StatePrinting:
			printing = true
		case st.State == printer.StateIdle && printing:
			return true
		case st.State.BlocksUse():
			return false
		}
		if !printing && !time.Now().Before(settle) {
			return false
		}
		delay := min(100*time.Millisecond, max(5*time.Millisecond, timeout/5))
		if !printing {
			if probe < 2 {
				delay = 10 * time.Millisecond
			}
			delay = min(delay, time.Until(settle))
		}
		if delay < 0 {
			delay = 0
		}
		timer := time.NewTimer(delay)
		select {
		case <-cctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
}

// usbBackends finds USB printers and works out what each is from its 1284 device id:
// a Zebra is confirmed with ~HI, a receipt or office printer is asked its model in its
// own language, an Epson inkjet is taken at its id's word. A device the id does not
// place is tried as a Zebra, unless the id rules that out: ~HI to another maker's
// printer can come out as a printed page.
func isDefaultListUSB() bool {
	return reflect.ValueOf(listUSB).Pointer() == reflect.ValueOf(listUSBPrinters).Pointer()
}

func usbBackends(ctx context.Context, log *slog.Logger) []Backend {
	return usbBackendsFiltered(ctx, log, nil)
}

// usbBackendsFiltered discovers USB printers, skipping any device path already in
// skipPaths so periodic rescans never probe or disturb an actively served printer.
func usbBackendsFiltered(ctx context.Context, log *slog.Logger, skipPaths map[string]bool) []Backend {
	var (
		devs []usbDevice
		err  error
	)
	if len(skipPaths) > 0 && isDefaultListUSB() {
		devs, err = listUSBPrintersFiltered(skipPaths)
	} else {
		devs, err = listUSB()
	}
	if err != nil {
		log.Warn("cannot list USB printers", "err", err)
		return nil
	}
	return identifyUSBBackends(ctx, log, devs, skipPaths)
}

func identifyUSBBackends(ctx context.Context, log *slog.Logger, devs []usbDevice, skipPaths map[string]bool) []Backend {
	var out []Backend
	for _, d := range devs {
		if ctx.Err() != nil {
			break
		}
		if skipPaths[d.Path] {
			continue
		}
		id1284 := printer.ParseDeviceID(d.ID1284)
		u := &usbPrinter{dev: d, key: usbKey(d.Key), profile: id1284.Profile()}
		if u.profile.Driver == "" && !id1284.MayBeZebra() {
			log.Warn("USB printer speaks no language the agent serves; skipping",
				"model", model1284(d.ID1284), "device", d.ID1284, "path", d.Path)
			continue
		}
		switch u.profile.Driver {
		case printer.DriverESCPOS, printer.DriverPDL, printer.DriverESCPR:
			qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			u.model = identifyModel(qctx, u.profile, model1284(d.ID1284), u.query)
			cancel()
			log.Info("found USB printer", "model", u.model, "kind", u.profile.Kind, "driver", u.profile.Driver,
				"formats", u.profile.Formats, "write_only", d.WriteOnly, "key", d.Key, "device", d.ID1284)
			out = append(out, u)
			continue
		}
		id, raw, err := probeZebraHostID(ctx, u)
		if err != nil {
			// Without ~HI there is no ~HS either, and the server could never tell a
			// printed label from a lost one; serving it would only look broken.
			log.Warn("USB printer did not identify itself; skipping",
				"model", model1284(d.ID1284), "device", d.ID1284, "path", d.Path, "err", err, "reply", raw,
				"attempts", usbProbeAttempts,
				"hint", "a Zebra must be in ZPL mode (EPL printers do not answer ~HI/~HS); other printers are "+
					"recognised by the command set in their device id")
			continue
		}
		u.model, u.profile = id.Model, zebraProfile
		log.Info("found USB printer", "model", id.Model, "firmware", id.Firmware, "kind", u.profile.Kind,
			"key", d.Key, "device", d.ID1284)
		out = append(out, u)
	}
	return out
}

// probeZebraHostID sends ~HI with short retries so a printer that is waking up or
// momentarily busy is not skipped on the first timeout.
func probeZebraHostID(ctx context.Context, u *usbPrinter) (printer.HostID, string, error) {
	attempts := usbProbeAttempts
	if attempts < 1 {
		attempts = 1
	}
	var (
		lastRaw string
		lastErr error
	)
	for i := 0; i < attempts; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return printer.HostID{}, lastRaw, ctx.Err()
			case <-time.After(usbProbeRetryDelay):
			}
		}
		qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		raw, err := u.query(qctx, printer.CmdHostID)
		cancel()
		lastRaw = raw
		if err == nil {
			if id, ok := printer.ParseHostID(raw); ok {
				return id, raw, nil
			}
			lastErr = fmt.Errorf("unrecognised ~HI reply %q", raw)
			break // got a real non-Zebra reply; retrying won't change it
		}
		lastErr = err
		if errors.Is(err, errWriteOnly) || errors.Is(err, errUSBPending) || ctx.Err() != nil {
			break
		}
	}
	return printer.HostID{}, lastRaw, lastErr
}

// usbKey identifies a USB printer in its printer id: the USB serial number, which
// survives restarts and moving the cable to another port. The model is not part of it
// (it has its own field).
func usbKey(key string) string {
	if key == "" || strings.ContainsAny(key, "&\\/#{}") {
		// Windows makes up location-based instance ids ("6&2b4c…&0&1") for devices
		// without a serial; those are stable per port, so hash them short.
		sum := sha256.Sum256([]byte(key))
		return "usb" + hex.EncodeToString(sum[:4])
	}
	return sanitizeID(key)
}

func sanitizeID(s string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('_')
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// model1284 extracts the model from an IEEE-1284 device id ("…;MDL:GK888t;…").
func model1284(id string) string {
	for _, f := range strings.Split(id, ";") {
		k, v, ok := strings.Cut(f, ":")
		if !ok {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(k)) {
		case "MDL", "MODEL":
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// readReply collects the reply to a query: until replyComplete, or,
// for replies without framing (virtual printers), until the line goes quiet. read returns 0, errUSBTimeout (or any timeout) when no data
// arrived within its window.
func readReply(read func(p []byte, timeout time.Duration) (int, error), cmd string, total time.Duration) (string, error) {
	const quiet = 300 * time.Millisecond
	deadline := time.Now().Add(total)
	buf := make([]byte, 512)
	var acc []byte
	for time.Now().Before(deadline) {
		window := time.Until(deadline)
		if window <= 0 {
			break
		}
		if len(acc) > 0 && window > quiet {
			window = quiet
		}
		n, err := read(buf, window)
		if n > 0 {
			acc = append(acc, buf[:n]...)
			if replyComplete(cmd, acc) {
				break
			}
			continue
		}
		if len(acc) > 0 {
			break // quiet after some data: the reply is complete
		}
		if err != nil && !isTimeoutErr(err) {
			return "", err
		}
		if err == nil {
			time.Sleep(20 * time.Millisecond) // a driver that returns 0 bytes at once
		}
	}
	if len(acc) == 0 {
		return "", fmt.Errorf("%w to %q", errNoReply, strings.TrimSpace(cmd))
	}
	return string(acc), nil
}

func isTimeoutErr(err error) bool {
	if errors.Is(err, errUSBTimeout) {
		return true
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

// identifiedUSBDevices is for platforms where discovery can fail while the
// spooler owns a printer. Never turn an open error or missing ID into a ~HI.
func identifiedUSBDevices(paths []string, skip map[string]bool, identify func(string) (usbDevice, error)) []usbDevice {
	var devices []usbDevice
	for _, path := range paths {
		if path == "" || skip[path] || blockedUSB.MatchString(path) {
			continue
		}
		d, err := identify(path)
		if err != nil {
			continue
		}
		id := printer.ParseDeviceID(d.ID1284)
		if id.Manufacturer == "" && id.Model == "" && len(id.Commands) == 0 {
			continue
		}
		devices = append(devices, d)
	}
	return devices
}

// cancelUSB waits briefly for normal cancellation (including the quiet read
// before a query). If the driver stalls, the worker takes ownership of cleanup.
// The unbuffered handoff ensures exactly one side owns the handle.
func cancelUSB(path string, finish func() (int, error), cleanup func(), grace time.Duration) (int, error, bool) {
	type result struct {
		n   int
		err error
	}
	done := make(chan result)
	detach := make(chan struct{})
	go func() {
		n, err := finish()
		select {
		case done <- result{n, err}:
		case <-detach:
			cleanup()
			slog.Info("USB cancellation finished, released device path", "path", path, "bytes", n, "err", err)
		}
	}()
	select {
	case r := <-done:
		return r.n, r.err, false
	case <-time.After(grace):
		// Publish before allowing cleanup to remove the reservation.
		activePorts.Store(path, time.Now().UTC())
		slog.Warn("USB cancellation still pending, keeping device path reserved", "path", path, "grace", grace)
		close(detach)
		return 0, errUSBTimeout, true
	}
}
