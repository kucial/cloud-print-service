package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

// agent is the running process: backends for local printers, one TCP listener per
// printer in legacy mode. Local queue mode shares the outbound HTTP transport.
type agent struct {
	local          *localQueue
	queueConnected sync.Once
	cfg            Config
	cfgPath        string
	log            *slog.Logger
	cli            *http.Client

	mu         sync.RWMutex
	printers   map[string]*localPrinter // printer_id -> printer with its listener
	nextPort   int
	ctx        context.Context
	status     agentStatus
	registered bool // current credential was accepted by the server

	acceptWG sync.WaitGroup
	connMu   sync.Mutex
	conns    map[net.Conn]struct{}
	connsWG  sync.WaitGroup

	queueWG      sync.WaitGroup
	queueStarted map[string]bool
}

// Agent phases, as the tray and the local panel show them.
const (
	phaseStarting   = "starting"
	phaseNoPrinters = "no_printers"
	phaseConnected  = "connected"
	phaseAuthError  = "auth_error"
	phaseError      = "error"
)

// agentStatus is what the agent knows about itself, for the people at the PC: the
// server sees the same facts through registration and heartbeats.
type agentStatus struct {
	Phase         string          `json:"phase"`
	LastRegister  *time.Time      `json:"last_register,omitempty"`
	LastHeartbeat *time.Time      `json:"last_heartbeat,omitempty"`
	LastError     string          `json:"last_error,omitempty"`
	Printers      []printerStatus `json:"printers"`
}

type printerStatus struct {
	ID     string `json:"id"`
	Model  string `json:"model"`
	Port   int    `json:"port"`
	State  string `json:"state,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Snapshot returns a copy of the agent's status, safe to hand to another goroutine.
func (a *agent) Snapshot() agentStatus {
	a.mu.RLock()
	defer a.mu.RUnlock()
	st := a.status
	st.Printers = make([]printerStatus, 0, len(a.printers))
	for _, p := range a.printers {
		st.Printers = append(st.Printers, printerStatus{ID: p.PrinterID, Model: p.Model, Port: p.Port,
			State: string(p.status.State), Detail: p.status.Detail})
	}
	sort.Slice(st.Printers, func(i, j int) bool { return st.Printers[i].Port < st.Printers[j].Port })
	return st
}

// setStatus records a phase change and, when err is not nil, why.
func (a *agent) setStatus(phase string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if phase == phaseAuthError {
		a.registered = false
	}
	a.status.Phase = phase
	a.status.LastError = ""
	if err != nil {
		a.status.LastError = err.Error()
	}
}

type localPrinter struct {
	agentapi.Printer
	profile printer.Profile
	backend Backend
	sink    Sink
	ln      net.Listener
	status  agentapi.Status
	// job is held by a connection while it is inside a label, so that a host query from
	// another connection cannot reach the printer between two pieces of it.
	job sync.Mutex
	// Publish the cancellation function atomically with claiming job for a poll.
	probeMu     sync.Mutex
	cancelProbe context.CancelFunc
	waiting     int
}

// lockJob gives foreground traffic priority without interleaving USB operations.
func (p *localPrinter) lockJob() {
	p.probeMu.Lock()
	p.waiting++
	if p.cancelProbe != nil {
		p.cancelProbe()
	}
	p.probeMu.Unlock()
	p.job.Lock()
	p.probeMu.Lock()
	p.waiting--
	p.probeMu.Unlock()
}

func (p *localPrinter) startProbe(ctx context.Context) (context.Context, bool) {
	p.probeMu.Lock()
	defer p.probeMu.Unlock()
	if p.waiting != 0 || !p.job.TryLock() {
		return nil, false
	}
	ctx, p.cancelProbe = context.WithTimeout(ctx, 3*time.Second)
	return ctx, true
}

func (p *localPrinter) endProbe() {
	p.probeMu.Lock()
	p.cancelProbe()
	p.cancelProbe = nil
	p.job.Unlock()
	p.probeMu.Unlock()
}

// profileOf is what a backend's printer is; backends that cannot tell serve Zebras.
func profileOf(b Backend) printer.Profile {
	if p, ok := b.(interface{ Profile() printer.Profile }); ok && p.Profile().Driver != "" {
		return p.Profile()
	}
	return zebraProfile
}

// query answers a host command (`^HS`, `~HI`) on the printer's control connection and
// returns the reply for the server.
func (p *localPrinter) query(ctx context.Context, cmd string) (string, error) {
	if q, ok := p.backend.(interface {
		query(context.Context, string) (string, error)
	}); ok {
		return q.query(ctx, cmd)
	}
	return "", fmt.Errorf("backend %s cannot answer host queries", p.backend.Name())
}

// Run starts everything and blocks until ctx is cancelled.
func (a *agent) Run(ctx context.Context) {
	a.ctx = ctx
	q, err := openLocal(a.cfgPath, a.cfg)
	if err != nil {
		a.log.Error("open local queue", "err", err)
		a.setStatus(phaseError, err)
		return
	}
	a.local = q
	defer q.db.Close()
	ids, err := q.unfinishedPrinters(ctx)
	if err != nil {
		a.setStatus(phaseError, err)
		a.log.Error("read local queue", "err", err)
		return
	}
	a.queueStarted = map[string]bool{}
	if a.cfg.WindowsBackend == "spooler" && observeWindows != nil {
		a.queueWG.Add(1)
		go func() {
			defer a.queueWG.Done()
			a.monitorSpooler(ctx)
		}()
	}
	for _, id := range ids {
		a.startQueueWorker(ctx, id)
	}
	a.setStatus(phaseStarting, nil)
	a.mu.Lock()
	a.printers = map[string]*localPrinter{}
	a.nextPort = a.cfg.BasePort
	a.mu.Unlock()

	backends, err := a.discoverBackends(ctx, false)
	if err != nil {
		a.log.Warn("no usable printer backends; will rescan periodically", "err", err, "interval", usbRescanInterval)
		a.setStatus(phaseNoPrinters, err)
	} else {
		a.log.Info("backends available", "backends", names(backends))
		if err := a.serveLocal(ctx, backends); err != nil {
			a.log.Warn("cannot serve local printers; will rescan periodically", "err", err, "interval", usbRescanInterval)
			a.setStatus(phaseNoPrinters, err)
		}
	}

	a.registerAndHeartbeat(ctx, a.rescan)
	a.queueWG.Wait()
	if a.cli != nil {
		a.cli.CloseIdleConnections()
	}
	a.shutdown()
}

func names(bs []Backend) []string {
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.Name())
	}
	return out
}

// serveLocal makes selected printers available for registration.
func (a *agent) serveLocal(ctx context.Context, backends []Backend) error {
	a.mu.Lock()
	if a.printers == nil {
		a.printers = map[string]*localPrinter{}
	}
	if a.nextPort == 0 {
		a.nextPort = a.cfg.BasePort
	}
	a.mu.Unlock()

	for _, b := range backends {
		a.addBackend(ctx, b)
	}

	if a.printerCount() == 0 {
		return errors.New("no printers found: nothing to serve")
	}
	return nil
}

func (a *agent) printerCount() int {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return len(a.printers)
}

func (a *agent) servedUSBPaths() map[string]bool {
	a.mu.RLock()
	defer a.mu.RUnlock()
	paths := make(map[string]bool, len(a.printers))
	for _, p := range a.printers {
		if u, ok := p.backend.(*usbPrinter); ok && u.dev.Path != "" {
			paths[u.dev.Path] = true
		}
	}
	return paths
}

func (a *agent) addBackend(ctx context.Context, b Backend) bool {
	// <agent>-<serial>: the host it hangs off and the device itself, nothing more.
	key := strings.ReplaceAll(b.Name(), "/", "-")
	if k, ok := b.(interface{ Key() string }); ok && k.Key() != "" {
		key = k.Key()
	}
	model := b.Name()
	if m, ok := b.(interface{ Model() string }); ok && m.Model() != "" {
		model = m.Model()
	}
	id := fmt.Sprintf("%s-%s", a.cfg.AgentID, key)
	if len(a.cfg.Printers) > 0 && !configuredPrinter(a.cfg.Printers, model, id, key) {
		return false
	}

	a.mu.RLock()
	_, exists := a.printers[id]
	a.mu.RUnlock()
	if exists {
		return false
	}

	if a.local != nil {
		if _, ok := b.(queuedBackend); !ok {
			a.log.Error("backend cannot use the local queue", "printer_id", id, "backend", b.Name())
			return false
		}
	}
	sink, err := b.Open(ctx)
	if err != nil {
		a.log.Warn("backend cannot open a printer", "backend", b.Name(), "err", err)
		return false
	}

	var port int
	var ln net.Listener
	if a.local == nil {
		a.mu.Lock()
		if a.nextPort == 0 {
			a.nextPort = a.cfg.BasePort
		}
		port = a.nextPort
		if port != 0 {
			a.nextPort++
		}
		a.mu.Unlock()
		ln, err = net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			a.log.Error("cannot listen for the server", "port", port, "err", err)
			_ = sink.Close()
			return false
		}
	}
	prof := profileOf(b)
	var id1284 string
	if d, ok := b.(interface{ DeviceID1284() string }); ok {
		id1284 = d.DeviceID1284()
	}
	p := &localPrinter{
		Printer: agentapi.Printer{
			LocalQueue: a.local != nil, PrinterID: id, Name: model, Site: a.cfg.Site,
			Driver: prof.Driver, Kind: prof.Kind, Formats: prof.Formats,
			DeviceID1284: id1284,
			Host:         a.cfg.Host, Port: port, Enabled: true, Model: model,
		},
		profile: prof, backend: b, sink: sink, ln: ln,
	}
	a.mu.Lock()
	if a.printers == nil {
		a.printers = map[string]*localPrinter{}
	}
	a.printers[id] = p
	a.mu.Unlock()
	if a.local != nil {
		a.log.Info("outbound queue ready", "printer_id", id, "backend", b.Name(), "formats", p.Formats, "width_mm", p.MediaWidthMM, "height_mm", p.MediaHeightMM, "dpi", p.DPI)
		return true
	}
	a.log.Info("serving printer", "printer_id", id, "backend", b.Name(), "kind", prof.Kind,
		"listen", fmt.Sprintf("%s:%d", a.cfg.Host, port))
	a.acceptWG.Add(1)
	go a.acceptLoop(ctx, p)
	return true
}

func configuredPrinter(selectors []string, model, id, key string) bool {
	model = strings.ToLower(strings.TrimSpace(model))
	id = strings.ToLower(strings.TrimSpace(id))
	key = strings.ToLower(strings.TrimSpace(key))
	for _, raw := range selectors {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == model || s == id || s == key {
			return true
		}
	}
	return false
}

func (a *agent) discoverBackends(ctx context.Context, rescan bool) ([]Backend, error) {
	if runtime.GOOS != "windows" {
		if rescan {
			return usbBackendsFiltered(ctx, a.log, a.servedUSBPaths()), nil
		}
		return openBackends(ctx, a.log)
	}
	cfg, live := a.windowsDiscoverySnapshot()
	return windowsBackends(ctx, cfg, a.log, live, discoverPrinters)
}

func (a *agent) windowsDiscoverySnapshot() (Config, map[string]*usbPrinter) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	live := map[string]*usbPrinter{}
	for _, p := range a.printers {
		if u, ok := p.backend.(*usbPrinter); ok {
			live[u.dev.Path] = u
		}
	}
	return a.cfg, live
}

func (a *agent) rescan(ctx context.Context) ([]Backend, error) {
	return a.discoverBackends(ctx, true)
}

type scanResult struct {
	printers []Backend
	err      error
}

// Only discovery runs in the worker. The registration loop owns changes to
// the inventory. A slow driver must not block heartbeats or start another scan.
func scanPrinters(ctx context.Context, rescan func(context.Context) ([]Backend, error)) <-chan scanResult {
	results := make(chan scanResult, 1)
	go func() {
		printers, err := rescan(ctx)
		results <- scanResult{printers, err}
	}()
	return results
}

// Windows discovery returns a complete snapshot. Removing a binding leaves
// the printer's durable queue worker in place for receipts and cancellation.
func (a *agent) reconcileWindows(ctx context.Context, found []Backend) bool {
	current := make(map[string]Backend, len(found))
	for _, b := range found {
		key := b.(interface{ Key() string }).Key()
		current[a.cfg.AgentID+"-"+key] = b
	}
	changed := false
	a.mu.Lock()
	// Even a newly reconnected printer may already have a queue worker.
	// Do not grant that worker access to the route before registration.
	for id := range current {
		if a.printers[id] == nil {
			changed = true
			break
		}
	}
	for id, p := range a.printers {
		next := current[id]
		if p.backend == next {
			continue
		}
		if old, ok := p.backend.(*spoolBackend); ok {
			if b, ok := next.(*spoolBackend); ok && old.printer.spoolToken == b.printer.spoolToken {
				continue
			}
		}
		delete(a.printers, id)
		changed = true
	}
	if changed {
		a.registered = false
	}
	a.mu.Unlock()
	if changed {
		a.addDiscovered(ctx, found)
	}
	return changed
}

func (a *agent) addDiscovered(ctx context.Context, backends []Backend) int {
	added := 0
	for _, b := range backends {
		if ctx.Err() != nil {
			break
		}
		if a.addBackend(ctx, b) {
			added++
		}
	}
	return added
}

// acceptLoop is deliberately dumb: one connection, one stream, no buffering, no retry.
// Every guarantee that matters (FIFO, at-most-once after the first byte, backpressure)
// belongs to the server; duplicating any of it here would create a second place to get
// it wrong. The agent's job is to move bytes and stop.
func (a *agent) trackConn(c net.Conn) {
	a.connMu.Lock()
	if a.conns == nil {
		a.conns = make(map[net.Conn]struct{})
	}
	a.conns[c] = struct{}{}
	a.connMu.Unlock()
}

func (a *agent) untrackConn(c net.Conn) {
	a.connMu.Lock()
	delete(a.conns, c)
	a.connMu.Unlock()
}

func (a *agent) acceptLoop(ctx context.Context, p *localPrinter) {
	defer a.acceptWG.Done()
	// Limit unauthenticated handshakes and active sockets per printer. A
	// stalled peer on one port must not occupy another printer's slots.
	slots := make(chan struct{}, 8)
	for {
		conn, err := p.ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			a.log.Warn("accept failed", "printer_id", p.PrinterID, "err", err)
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		a.trackConn(conn)
		a.connsWG.Add(1)
		go func() {
			defer a.connsWG.Done()
			defer func() { <-slots }()
			a.serveConn(ctx, p, conn)
		}()
	}
}

func (a *agent) serveConn(ctx context.Context, p *localPrinter, raw net.Conn) {
	defer func() {
		a.untrackConn(raw)
		_ = raw.Close()
	}()
	if b, ok := p.backend.(*spoolBackend); ok {
		a.serveSpool(ctx, p, b, raw)
		return
	}
	token := a.dispatchToken()
	if token == "" {
		return
	}
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	conn, err := agentapi.NewDirectConn(raw, agentapi.DirectKey(token, p.PrinterID), true)
	if err != nil {
		return
	}
	_ = conn.SetDeadline(time.Time{})
	var label labelState
	// The server sends each job on a connection of its own; when it closes, the job is
	// over. Pass that on: an office printer prints a PDF or PostScript job when its
	// connection ends, not when the next job begins.
	var doc printConnState
	remote := ""
	if addr := conn.RemoteAddr(); addr != nil {
		remote = addr.String()
	}
	a.log.Debug("connection accepted", "printer_id", p.PrinterID, "remote", remote)
	defer func() {
		if doc.wrote {
			if e, ok := p.sink.(interface{ EndJob(any) }); ok {
				label.hold(p)
				e.EndJob(conn)
				a.log.Debug("print stream closed", "printer_id", p.PrinterID, "remote", remote)
			}
			if !doc.failed {
				a.log.Info("print job forwarded",
					"printer_id", p.PrinterID,
					"bytes", doc.bytes,
					"duration", time.Since(doc.startedAt).Round(time.Millisecond),
					"remote", remote)
			}
		}
		label.release(p)
	}()
	buf := make([]byte, 32<<10)
	for {
		wait := 5 * time.Minute
		if label.held {
			// A pause is not a document boundary. Abandon a stalled
			// connection before letting a query or another job through.
			wait = 30 * time.Second
		}
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		n, err := conn.Read(buf)
		if n > 0 {
			if a.dispatchToken() != token || !a.handle(ctx, p, conn, buf[:n], &label, &doc, remote) {
				doc.failed = true
				return
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				doc.failed = true
				a.log.Debug("connection closed", "printer_id", p.PrinterID, "remote", remote, "err", err)
			}
			return
		}
	}
}

type printConnState struct {
	wrote     bool
	failed    bool
	bytes     int
	startedAt time.Time
}

// handle forwards one chunk and returns false when the connection should be dropped.
//
// The agent must be *transparent in both directions*: the server's driver asks the
// printer for its status (~HS, DLE EOT, @PJL INFO) on its status socket and expects a
// reply. Without status evidence, the server cannot confirm physical printing.
func (a *agent) handle(ctx context.Context, p *localPrinter, conn net.Conn, chunk []byte, label *labelState, doc *printConnState, remote string) bool {
	trimmed := strings.TrimLeft(string(chunk), " \r\n\t")
	switch {
	case !doc.wrote && isServerQuery(p.profile, chunk):
		// The server asks for status on its own connection right after sending a job,
		// while the agent may still be passing the document on in pieces. A query between
		// two pieces lands inside the document (in a ^GF graphic, the printer then drops
		// the whole label without an error), so it waits for the document to end.
		p.lockJob()
		reply, err := p.query(ctx, string(chunk))
		p.job.Unlock()
		if err != nil {
			if p.profile.Driver != printer.DriverZebra {
				// A receipt or office printer that cannot answer (write-only, no PJL)
				// gets no reply rather than a dropped connection: the server reads that
				// as "reachable, state unknown". The query is never sent on as data.
				a.log.Debug("printer cannot answer the server's query", "printer_id", p.PrinterID, "err", err)
				return true
			}
			a.log.Warn("host query failed", "printer_id", p.PrinterID, "remote", remote, "err", err)
			return false
		}
		_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write([]byte(reply)); err != nil {
			return false
		}
		a.log.Debug("host query answered", "printer_id", p.PrinterID, "bytes", len(reply), "remote", remote)
		return true

	case !doc.wrote && p.profile.Driver == printer.DriverZebra && strings.HasPrefix(trimmed, "~JA"):
		wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		_, err := p.sink.Write(wctx, []byte(chunk))
		cancel()
		if err != nil {
			a.log.Warn("cancel command failed", "printer_id", p.PrinterID, "remote", remote, "err", err)
			return false
		}
		a.log.Info("cancel command forwarded", "printer_id", p.PrinterID, "remote", remote)
		return true

	default:
		// Document data: straight through, no buffering, no interpretation.
		if !doc.wrote {
			doc.wrote = true
			doc.startedAt = time.Now()
		}
		label.hold(p)
		wctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		var (
			n   int
			err error
		)
		if js, ok := p.sink.(interface {
			WriteJob(context.Context, any, []byte) (int, error)
		}); ok {
			n, err = js.WriteJob(wctx, conn, chunk)
		} else {
			n, err = p.sink.Write(wctx, chunk)
		}
		cancel()
		doc.bytes += n
		if err != nil {
			doc.failed = true
			// Drop the connection so the write error cannot look like success upstream.
			a.log.Warn("write to printer failed",
				"printer_id", p.PrinterID,
				"bytes", doc.bytes,
				"remote", remote,
				"err", err)
			return false
		}
		if p.profile.Driver == printer.DriverZebra && label.ended(chunk) {
			label.release(p)
		}
		return true
	}
}

// labelState is one connection's place in its stream of label data.
type labelState struct {
	held bool
	tail string // the last non-blank bytes written, to spot a ^XZ split across reads
}

func (l *labelState) hold(p *localPrinter) {
	if !l.held {
		p.lockJob()
		l.held = true
	}
}

func (l *labelState) release(p *localPrinter) {
	if l.held {
		p.job.Unlock()
		l.held = false
	}
	l.tail = ""
}

// ended reports whether the data written so far ends a ZPL label: ^XZ, then only blanks.
func (l *labelState) ended(chunk []byte) bool {
	if t := bytes.TrimRight(chunk, " \r\n\t"); len(t) > 0 {
		l.tail += string(t[max(0, len(t)-3):])
		l.tail = l.tail[max(0, len(l.tail)-3):]
	}
	return strings.EqualFold(l.tail, "^XZ")
}

const (
	tokenCheckInterval = 12 * time.Hour
	tokenRenewBefore   = 30 * time.Hour * 24
)

var usbRescanInterval = 30 * time.Second

// registerAndHeartbeat tells the server what we serve, then keeps it informed.
func (a *agent) registerAndHeartbeat(ctx context.Context, rescan func(context.Context) ([]Backend, error)) {
	// Even an empty inventory must exchange the expiring bootstrap token
	// and withdraw any stale printers from the previous run.
	if err := a.register(ctx); err != nil {
		a.log.Error("registration failed (will retry)", "err", err)
	} else if err := a.maybeRefreshToken(ctx, tokenRenewBefore); err != nil {
		a.log.Warn("token refresh check failed", "err", err)
	}
	interval := time.Duration(a.cfg.PollSecs) * time.Second
	if interval <= 0 {
		interval = 15 * time.Second
	}
	t := time.NewTicker(interval)
	defer t.Stop()

	var scan <-chan scanResult
	var rescanC <-chan time.Time
	if usbRescanInterval > 0 {
		rt := time.NewTicker(usbRescanInterval)
		defer rt.Stop()
		rescanC = rt.C
	}

	lastTokenCheck := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-rescanC:
			if scan == nil {
				scan = scanPrinters(ctx, rescan)
			}
		case found := <-scan:
			scan = nil
			if found.err != nil {
				a.log.Warn("printer rescan failed", "err", found.err)
				continue
			}
			var changed bool
			if runtime.GOOS == "windows" {
				changed = a.reconcileWindows(ctx, found.printers)
			} else {
				changed = a.addDiscovered(ctx, found.printers) > 0
			}
			if changed {
				a.log.Info("printer inventory changed", "printers", a.printerCount())
				if err := a.register(ctx); err != nil {
					a.log.Warn("registration after printer rescan failed", "err", err)
				} else {
					a.heartbeat(ctx)
				}
			}
		case <-t.C:
			if err := a.register(ctx); err != nil {
				a.log.Warn("re-registration failed", "err", err)
				continue
			}
			a.heartbeat(ctx)
			if time.Since(lastTokenCheck) >= tokenCheckInterval {
				lastTokenCheck = time.Now()
				if err := a.maybeRefreshToken(ctx, tokenRenewBefore); err != nil {
					a.log.Warn("token refresh check failed", "err", err)
				}
			}
		}
	}
}

func (a *agent) register(ctx context.Context) error {
	a.mu.RLock()
	printers := make([]agentapi.Printer, 0, len(a.printers))
	for _, p := range a.printers {
		printers = append(printers, p.Printer)
	}
	a.mu.RUnlock()

	payload := agentapi.RegisterRequest{
		LocalQueue: a.local != nil && len(printers) == 0,
		AgentID:    a.cfg.AgentID, Site: a.cfg.Site, Hostname: hostname(),
		OS: goRuntime(), Version: version, AgentAddr: a.cfg.Host, Printers: printers,
	}
	var out agentapi.RegisterResponse // Token is present only on the first registration
	if err := a.post(ctx, agentapi.PathRegister, payload, &out); err != nil {
		if isUnauthorized(err) {
			a.setStatus(phaseAuthError, err)
			a.log.Error("server rejected agent credential; re-enroll with a new token", "err", err)
		} else {
			a.setStatus(phaseError, err)
		}
		return err
	}
	if out.Token != "" && out.Token != a.token() {
		// Bootstrap credential exchanged for the durable one: persist it now.
		if err := a.persistToken(out.Token); err != nil {
			a.log.Error("received a new credential but cannot persist it", "err", err)
			return err
		}
		if a.cfgPath != "" {
			a.log.Info("agent credential exchanged and saved", "config", a.cfgPath)
		}
	}
	now := time.Now()
	a.mu.Lock()
	a.registered = true
	a.status.LastRegister = &now
	a.connectedLocked()
	a.mu.Unlock()
	// Hot-plugged printers must be registered before they request work.
	if a.local != nil {
		for _, p := range printers {
			a.startQueueWorker(ctx, p.PrinterID)
		}
	}
	a.log.Info("registered with server", "agent_id", a.cfg.AgentID, "printers", len(printers))
	return nil
}

// A successful server request does not mean a local printer is available.
func (a *agent) connectedLocked() {
	a.status.Phase, a.status.LastError = phaseConnected, ""
	if len(a.printers) == 0 {
		a.status.Phase = phaseNoPrinters
	}
}

func (a *agent) heartbeat(ctx context.Context) {
	// Copy the printer list under RLock so USB status I/O never blocks setStatus,
	// persistToken, or addBackend.
	a.mu.RLock()
	printers := make([]*localPrinter, 0, len(a.printers))
	for _, p := range a.printers {
		printers = append(printers, p)
	}
	a.mu.RUnlock()

	statuses := make(map[string]agentapi.Status, len(printers))
	for _, p := range printers {
		// Never interrupt or block an in-flight print job with a heartbeat status probe.
		stctx, ok := p.startProbe(ctx)
		if !ok {
			statuses[p.PrinterID] = agentapi.Status{
				State:      printer.StatePrinting,
				ObservedAt: time.Now().UTC(),
				Detail:     "print job in progress",
			}
			continue
		}
		st, err := p.sink.Status(stctx)
		interrupted := errors.Is(stctx.Err(), context.Canceled)
		p.endProbe()
		if interrupted {
			continue // Preempted polls say nothing about device health.
		}
		if err != nil {
			st = agentapi.Status{State: printer.StateOffline, ObservedAt: time.Now().UTC(), Detail: err.Error()}
		}
		statuses[p.PrinterID] = st
	}

	a.mu.Lock()
	for id, st := range statuses {
		if p := a.printers[id]; p != nil {
			p.status = st
		}
	}
	a.mu.Unlock()

	payload := agentapi.HeartbeatRequest{AgentID: a.cfg.AgentID, Status: statuses}
	if err := a.post(ctx, agentapi.PathHeartbeat, payload, nil); err != nil {
		if isUnauthorized(err) {
			a.log.Error("heartbeat rejected; re-enroll with a new token", "err", err)
			a.setStatus(phaseAuthError, err)
		} else {
			a.log.Warn("heartbeat failed", "err", err)
			a.setStatus(phaseError, err)
		}
		return
	}
	now := time.Now()
	a.mu.Lock()
	a.status.LastHeartbeat = &now
	a.connectedLocked()
	a.mu.Unlock()
}

// Never use a pending enrollment token or a rejected credential on a listener.
func (a *agent) dispatchToken() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if !a.registered {
		return ""
	}
	return a.cfg.Token
}

func (a *agent) token() string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.cfg.Token
}

func (a *agent) persistToken(tok string) error {
	a.mu.RLock()
	cfgCopy := a.cfg
	a.mu.RUnlock()
	cfgCopy.Token = tok
	if a.cfgPath != "" {
		if err := cfgCopy.save(a.cfgPath); err != nil {
			return err
		}
	}
	a.mu.Lock()
	a.registered = false
	a.cfg.Token = tok
	a.mu.Unlock()
	return nil
}

// maybeRefreshToken checks the current token's remaining lifetime via GET /api/v1/auth/me
// and, when within renewBefore of expiry, exchanges it safely:
//  1. POST /api/v1/agents/token/refresh (old token stays valid until acked)
//  2. Atomic save to agent.json
//  3. Switch active token in memory
//  4. POST /api/v1/agents/token/ack with the new token to retire the old one
func (a *agent) maybeRefreshToken(ctx context.Context, renewBefore time.Duration) error {
	var me agentapi.AuthMeResponse
	if err := a.get(ctx, agentapi.PathAuthMe, &me); err != nil {
		return err
	}
	if me.NeverExpires || me.Kind != "agent" {
		return nil
	}
	remaining := time.Duration(me.ExpiresInSeconds) * time.Second
	if remaining > renewBefore {
		return nil
	}

	var refreshed agentapi.TokenRefreshResponse
	if err := a.post(ctx, agentapi.PathTokenRefresh, nil, &refreshed); err != nil {
		return err
	}
	if refreshed.Token == "" {
		return errors.New("server returned empty refreshed token")
	}
	if err := a.persistToken(refreshed.Token); err != nil {
		return fmt.Errorf("save refreshed token: %w", err)
	}
	a.log.Info("agent credential auto-refreshed", "token_id", refreshed.TokenID, "expires_at", refreshed.ExpiresAt)

	// Rotate the live dispatch keys along with the bearer token.
	if err := a.register(ctx); err != nil {
		a.log.Warn("dispatch key refresh deferred to next registration", "err", err)
	}
	if refreshed.OldTokenID != "" {
		if err := a.post(ctx, agentapi.PathTokenAck, agentapi.TokenAckRequest{OldTokenID: refreshed.OldTokenID}, nil); err != nil {
			a.log.Warn("could not retire previous agent token (new token is active)", "old_token_id", refreshed.OldTokenID, "err", err)
		}
	}
	return nil
}

type httpStatusError struct {
	path string
	code int
	body string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("%s -> %d: %s", e.path, e.code, e.body)
}

func isUnauthorized(err error) bool {
	var he *httpStatusError
	return errors.As(err, &he) && (he.code == http.StatusUnauthorized || he.code == http.StatusForbidden)
}

func (a *agent) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.ServerURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	resp, err := a.cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return &httpStatusError{path: path, code: resp.StatusCode, body: readAllLimited(resp)}
	}
	if out != nil {
		return jsonUnmarshal(resp.Body, out)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (a *agent) post(ctx context.Context, path string, payload any, out any) error {
	var bodyReader io.Reader
	if payload != nil {
		body, err := jsonMarshal(payload)
		if err != nil {
			return err
		}
		bodyReader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.cfg.ServerURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+a.token())
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if path == agentapi.PathHeartbeat {
		a.log.Debug("heartbeat response", "http", resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return &httpStatusError{path: path, code: resp.StatusCode, body: readAllLimited(resp)}
	}
	if out != nil {
		if path == agentapi.QueuePath {
			if resp.StatusCode != 200 {
				return fmt.Errorf("queue sync HTTP %d", resp.StatusCode)
			}
			raw, err := io.ReadAll(io.LimitReader(resp.Body, 46<<20))
			if err != nil {
				return err
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return err
			}
			a.queueConnected.Do(func() { a.log.Info("outbound queue synchronized", "http", resp.StatusCode) })
			return nil
		}
		return jsonUnmarshal(resp.Body, out)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return nil
}

func (a *agent) shutdown() {
	a.mu.Lock()
	printers := make([]*localPrinter, 0, len(a.printers))
	for id, p := range a.printers {
		printers = append(printers, p)
		delete(a.printers, id)
	}
	a.mu.Unlock()

	for _, p := range printers {
		if p.ln != nil {
			_ = p.ln.Close()
		}
	}
	a.acceptWG.Wait()

	a.connMu.Lock()
	for c := range a.conns {
		_ = c.Close()
	}
	a.connMu.Unlock()

	a.connsWG.Wait()

	for _, p := range printers {
		if p.sink != nil {
			_ = p.sink.Close()
		}
	}
}

func newAgent(cfg Config, cfgPath string, log *slog.Logger) (*agent, error) {
	cfg.defaults()
	if err := cfg.validate(runtime.GOOS); err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("agent has no credential: re-run with -enroll <token>")
	}
	if _, err := url.Parse(cfg.ServerURL); err != nil {
		return nil, fmt.Errorf("server_url %q: %w", cfg.ServerURL, err)
	}
	cli := &http.Client{Timeout: 20 * time.Second}
	if runtime.GOOS == "windows" {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.MaxConnsPerHost = 1
		tr.MaxIdleConnsPerHost = 1
		cli.Transport = tr
		cli.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return &agent{
		cfg:     cfg,
		cfgPath: cfgPath,
		log:     log,
		cli:     cli,
		status:  agentStatus{Phase: phaseStarting},
	}, nil
}
