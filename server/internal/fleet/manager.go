package fleet

import (
	"context"
	"hash/fnv"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/driver"
	"github.com/kucial/cloud-print-service/server/internal/observ"
)

// Manager owns every printer's driver and cached status.
//
// Status reads never touch a printer socket: the HTTP API always serves the cache,
// so a hung TCP write can never block an ERP request.
type Manager struct {
	log          *slog.Logger
	bus          *observ.Bus
	pollInterval time.Duration
	staleAfter   time.Duration
	dialTimeout  time.Duration
	writeTimeout time.Duration
	readTimeout  time.Duration

	mu       sync.RWMutex
	printers map[string]*Printer
	reg      *Registry

	// polls is the pollers' lifetime: the manager's, not the caller's. A printer added
	// while serving a request (adopted, edited) must outlive that request.
	polls     context.Context
	stopPolls context.CancelFunc
}

// Registry exposes the fleet data model (sources, provenance, candidates).
func (m *Manager) Registry() *Registry { return m.reg }

// Sync reconciles live drivers with the registry: adds new printers, refreshes changed
// specs, and closes drivers for printers that no longer exist. Safe to call at any time;
// this is how an agent's USB printers appear without a server restart. New printers
// are polled for the manager's lifetime, whatever ctx is.
func (m *Manager) Sync(ctx context.Context) error {
	var toggled []*Printer
	// Closing a replaced driver can wait on a pending query. Never hold the
	// fleet lock across that I/O when an agent rotates its credential.
	var retired []driver.Driver
	defer func() {
		for _, d := range retired {
			_ = d.Close()
		}
	}()
	m.mu.Lock()
	wanted := m.reg.winners()
	seen := make(map[string]bool, len(wanted))
	for _, c := range wanted {
		spec := c.printer
		seen[spec.PrinterID] = true
		existing, ok := m.printers[spec.PrinterID]
		if ok {
			existing.mu.Lock()
			wasEnabled := existing.spec.Enabled
			// A moved endpoint or a changed driver needs a fresh driver; the old one
			// would keep writing to the previous address.
			if existing.spec.Host != spec.Host || existing.spec.Port != spec.Port || existing.spec.Driver != spec.Driver ||
				existing.spec.Path != spec.Path || existing.spec.QueueAgent != spec.QueueAgent ||
				existing.agentKey != c.agentKey || existing.agentManaged != (c.source == SourceAgent) {
				d, err := m.build(c)
				if err == nil {
					old := existing.drv
					existing.drv = d.drv
					existing.agentKey, existing.agentManaged = d.agentKey, d.agentManaged
					existing.spec = spec
					retired = append(retired, old)
				} else {
					m.log.Error("cannot rebuild driver after the endpoint moved", "printer_id", spec.PrinterID, "err", err)
				}
			} else {
				existing.spec = spec
			}
			if wasEnabled != spec.Enabled {
				toggled = append(toggled, existing)
			}
			existing.mu.Unlock()
			continue
		}
		p, err := m.build(c)
		if err != nil {
			m.mu.Unlock()
			return err
		}
		pctx, pcancel := context.WithCancel(m.polls)
		p.pollCancel = pcancel
		m.printers[spec.PrinterID] = p
		go m.pollOne(pctx, p)
	}
	for id, p := range m.printers {
		if !seen[id] {
			if p.pollCancel != nil {
				p.pollCancel()
			}
			retired = append(retired, p.driver())
			delete(m.printers, id)
			m.log.Info("printer removed from fleet", "printer_id", id)
		}
	}
	m.mu.Unlock()
	for _, p := range toggled {
		p.publishStatus(p.Cached())
	}
	return nil
}

// ApplyStatus records a status observation pushed by an agent for a printer this manager
// owns. Agent-reported status wins over the socket poller because it comes from the
// device itself (USB) rather than a proxy.
func (m *Manager) ApplyStatus(printerID string, st domain.Status) {
	m.mu.RLock()
	p, ok := m.printers[printerID]
	m.mu.RUnlock()
	if !ok {
		return
	}
	if st.ObservedAt.IsZero() {
		// A report without a timestamp is still a real observation; stamp it so freshness
		// and the stale flag keep working.
		st.ObservedAt = time.Now().UTC()
	}
	p.mu.Lock()
	if st.ObservedAt.After(p.status.ObservedAt) {
		st.LastJob = p.status.LastJob
		p.status = st
	} else {
		st = p.status // an older report never overwrites a newer observation
	}
	p.mu.Unlock()
	p.publishStatus(st)
}

// Printer is one managed device: declared spec + driver + cached status.
type Printer struct {
	agentKey     [32]byte
	agentManaged bool
	spec         domain.Printer
	drv          driver.Driver
	mgr          *Manager

	queueDepth atomic.Int64

	mu         sync.RWMutex
	status     domain.Status
	polling    atomic.Bool // exactly one poller per printer, ever
	pollCancel context.CancelFunc

	fontsTriedAt   atomic.Int64 // unix nanos of the last font-list attempt
	formatsLearned atomic.Bool  // the printer's own format list has been recorded
}

type ManagerOpts struct {
	PollInterval time.Duration
	StaleAfter   time.Duration
	DialTimeout  time.Duration
	WriteTimeout time.Duration
	ReadTimeout  time.Duration
}

// NewManager builds a manager from a declared fleet. Config is just another source, so
// the resulting behaviour matches the registry path exactly.
func NewManager(specs []domain.Printer, log *observ.Log, b *observ.Bus, o ManagerOpts) (*Manager, error) {
	reg := NewRegistry()
	if err := reg.UpsertMany(SourceConfig, "", specs); err != nil {
		return nil, err
	}
	m, err := NewManagerWithRegistry(reg, log, b, o)
	if err != nil {
		return nil, err
	}
	return m, m.Sync(context.Background())
}

// NewManagerWithRegistry builds a manager backed by a Registry, so printers can be added
// and removed at runtime (agents, adopted discoveries) instead of only at boot.
func NewManagerWithRegistry(reg *Registry, log *observ.Log, b *observ.Bus, o ManagerOpts) (*Manager, error) {
	if o.PollInterval <= 0 {
		o.PollInterval = 15 * time.Second
	}
	if o.StaleAfter <= 0 {
		o.StaleAfter = 3 * o.PollInterval
	}
	polls, stop := context.WithCancel(context.Background())
	m := &Manager{
		polls:        polls,
		stopPolls:    stop,
		log:          log,
		bus:          b,
		pollInterval: o.PollInterval,
		staleAfter:   o.StaleAfter,
		dialTimeout:  o.DialTimeout,
		writeTimeout: o.WriteTimeout,
		readTimeout:  o.ReadTimeout,
		printers:     make(map[string]*Printer),
		reg:          reg,
	}
	return m, nil
}

func (m *Manager) build(c claim) (*Printer, error) {
	spec := c.printer
	// Kind and formats always have a value in the fleet, whichever way the printer came
	// in (config, agent, discovery), so nothing downstream guesses from the driver.
	if spec.Kind == "" {
		spec.Kind = printer.KindForDriver(spec.Driver)
	}
	if len(spec.Formats) == 0 {
		spec.Formats = printer.DefaultFormats(spec.Driver)
	}
	var drv driver.Driver = queuedDriver{}
	if spec.QueueAgent == "" {
		var err error
		drv, err = driver.New(spec, driver.Options{Agent: c.source == SourceAgent, AgentKey: c.agentKey, DialTimeout: m.dialTimeout, WriteTimeout: m.writeTimeout, ReadTimeout: m.readTimeout})
		if err != nil {
			return nil, err
		}
	}
	p := &Printer{agentManaged: c.source == SourceAgent, agentKey: c.agentKey, spec: spec, drv: drv, mgr: m}
	p.status = domain.Status{State: domain.StateUnknown, Detail: "not polled yet"}
	return p, nil
}

func (m *Manager) Get(id string) (*Printer, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	p, ok := m.printers[id]
	return p, ok
}

func (m *Manager) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.printers)
}

// Views returns live views of all printers, optionally filtered.
type Filter struct {
	Site      string
	Source    string // only printers whose winning claim comes from this source
	Model     string
	PaperSize string // e.g. "4x6", "4x2", "2x1", "100x150"
	Enabled   *bool
	Usable    *bool
}

func (m *Manager) List(f Filter) []domain.Printer {
	m.mu.RLock()
	out := make([]domain.Printer, 0, len(m.printers))
	for _, p := range m.printers {
		out = append(out, p.View())
	}
	m.mu.RUnlock()

	res := out[:0]
	for _, p := range out {
		if f.Site != "" && p.Site != f.Site {
			continue
		}
		if f.Model != "" && p.Model != f.Model {
			continue
		}
		if f.PaperSize != "" && !p.MatchesPaperSize(f.PaperSize) {
			continue
		}
		if f.Enabled != nil && p.Enabled != *f.Enabled {
			continue
		}
		if f.Usable != nil && p.Usable != *f.Usable {
			continue
		}
		res = append(res, p)
	}
	return res
}

// ViewsByIDs returns only the requested printers (missing ids are skipped).
func (m *Manager) ViewsByIDs(ids []string) []domain.Printer {
	out := make([]domain.Printer, 0, len(ids))
	for _, id := range ids {
		if p, ok := m.Get(id); ok {
			out = append(out, p.View())
		}
	}
	return out
}

func (p *Printer) Spec() domain.Printer {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spec
}

// ID reads the spec under the lock: Sync rewrites it when a source re-reports a printer.
func (p *Printer) ID() string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spec.PrinterID
}

func (p *Printer) Enabled() bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.spec.Enabled
}

func (p *Printer) SetQueueDepth(n int) { p.queueDepth.Store(int64(n)) }

func (p *Printer) QueueDepth() int { return int(p.queueDepth.Load()) }

// Cached returns the last observed status, marked stale if it is too old.
func (p *Printer) Cached() domain.Status {
	p.mu.RLock()
	st := p.status
	p.mu.RUnlock()
	if !st.ObservedAt.IsZero() && time.Since(st.ObservedAt) > p.mgr.staleAfter {
		st.Stale = true
	}
	return st
}

// driver returns the live driver. Sync may rebuild it when a printer moves endpoints, so
// every access goes through this one place.
func (p *Printer) driver() driver.Driver {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.drv
}

// A queued printer has no socket. Bind the restriction to the driver itself
// so concurrent registry updates cannot separate a mode check from a dial.
// It deliberately implements none of the optional direct-driver interfaces.
type queuedDriver struct{}

func (queuedDriver) Send(context.Context, []byte) (int, error) {
	return 0, driver.ErrNotSupported
}
func (queuedDriver) Status(context.Context) (domain.Status, error) {
	return domain.Status{State: domain.StateUnknown, ObservedAt: time.Now().UTC(),
		Detail: "Queued on agent. Status comes from its heartbeat."}, nil
}
func (queuedDriver) Cancel(context.Context) error { return driver.ErrNotSupported }
func (queuedDriver) Identify(context.Context) (map[string]string, error) {
	return nil, driver.ErrNotSupported
}
func (queuedDriver) Close() error { return nil }

// Send dispatches bytes. Returns bytes flushed; err with n>0 means no retry.
func (p *Printer) Send(ctx context.Context, data []byte) (int, error) {
	return p.driver().Send(ctx, data)
}

// Dispatch sends one document: whole, with its format and copies, to a printer that
// takes documents (IPP); as bytes to any other. Bytes follows the Send contract.
func (p *Printer) Dispatch(ctx context.Context, doc driver.Doc) (driver.Sent, error) {
	d := p.driver()
	if ds, ok := d.(driver.DocumentSender); ok {
		return ds.SendDocument(ctx, doc)
	}
	n, err := d.Send(ctx, doc.Data)
	return driver.Sent{Bytes: n}, err
}

// Track asks the printer what became of a sent document. ok is false when the
// printer keeps no jobs of its own (raw-socket printers).
func (p *Printer) Track(ctx context.Context, sent driver.Sent) (t driver.Tracked, ok bool, err error) {
	jt, isTracker := p.driver().(driver.JobTracker)
	if !isTracker || sent.Ref == "" {
		return driver.Tracked{}, false, nil
	}
	t, err = jt.Track(ctx, sent)
	return t, true, err
}

func (p *Printer) Status(ctx context.Context) (domain.Status, error) {
	return p.driver().Status(ctx)
}

func (p *Printer) Cancel(ctx context.Context) error {
	return p.driver().Cancel(ctx)
}

func (p *Printer) Identify(ctx context.Context) (map[string]string, error) {
	return p.driver().Identify(ctx)
}

// TakesCopies reports whether the printer takes copies as a job attribute (IPP)
// rather than as repeated bytes.
func (p *Printer) TakesCopies() bool {
	// RAW spooler submissions require copies encoded in the document.
	if p.Spec().Driver == printer.DriverWinSpool {
		return false
	}
	_, ok := p.driver().(driver.DocumentSender)
	return ok
}

// Capabilities names what this printer can do beyond printing (driver.Capabilities).
// A queued printer reports only test_print: diagnostics and maintenance need a direct
// printer channel, which a local-queue agent deliberately does not expose.
func (p *Printer) Capabilities() []string {
	return driver.Capabilities(p.driver())
}

func (p *Printer) labelTools() (driver.LabelTools, error) {
	if lt, ok := p.driver().(driver.LabelTools); ok {
		return lt, nil
	}
	return nil, driver.ErrNotSupported
}

// HostConfig reads the printer's configuration dump (^HH).
func (p *Printer) HostConfig(ctx context.Context) (string, error) {
	lt, err := p.labelTools()
	if err != nil {
		return "", err
	}
	return lt.HostConfig(ctx)
}

// HostDirectory lists the printer's stored objects (^HW).
func (p *Printer) HostDirectory(ctx context.Context) (string, error) {
	lt, err := p.labelTools()
	if err != nil {
		return "", err
	}
	return lt.HostDirectory(ctx)
}

// Control sends a maintenance command to the printer.
func (p *Printer) Control(ctx context.Context, cmd string) error {
	lt, err := p.labelTools()
	if err != nil {
		return err
	}
	return lt.Control(ctx, cmd)
}

func (p *Printer) Close() { _ = p.driver().Close() }

// NoteJob records the last job seen on this printer, so a dashboard opened after the fact
// still shows which document produced the current state.
func (p *Printer) NoteJob(jobID string, state domain.JobState) {
	p.mu.Lock()
	p.status.LastJob = &domain.JobRef{JobID: jobID, State: state, At: time.Now().UTC()}
	p.mu.Unlock()
}

// View renders the cached status plus usability into the API representation.
func (p *Printer) View() domain.Printer {
	v := p.Spec()
	v.Capabilities = p.Capabilities()
	v.Status = p.Cached()
	v.QueueDepth = p.QueueDepth()
	if !v.Enabled {
		v.Usable = false
	} else {
		st := v.Status
		// Usable requires positive evidence: enabled, observed at least once, fresh,
		// and not in a consumable/error state. "unknown" is never reported as usable.
		v.Usable = !st.ObservedAt.IsZero() && !st.State.BlocksUse() && !st.Stale
	}
	return v
}

func (p *Printer) publishStatus(st domain.Status) {
	id := p.ID()
	if id == "" {
		return
	}
	p.mgr.bus.Publish(observ.Event{
		Topic: "printer.status",
		Data: map[string]any{
			"printer_id":  id,
			"state":       st.State,
			"raw":         st.Raw,
			"detail":      st.Detail,
			"observed_at": st.ObservedAt,
			"stale":       false,
			"usable":      p.View().Usable,
		},
	})
}

func (p *Printer) probe(ctx context.Context) {
	// An agent-managed printer is probed by the agent itself, on the device: there is no
	// point dialling the agent's TCP port for status, and doing so would race the agent's
	// own (more accurate) report. If the agent stops heart-beating the cached status simply
	// goes stale, which is how an operator sees "that packing PC is gone".
	if src := p.mgr.sourceOf(p.ID()); src == SourceAgent {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, p.mgr.pollInterval)
	defer cancel()

	st, err := p.Status(probeCtx)
	if err != nil {
		st.State = domain.StateOffline
		if st.Detail == "" {
			st.Detail = err.Error()
		}
		if st.ObservedAt.IsZero() {
			st.ObservedAt = time.Now().UTC()
		}
		// Keep the last good reading visible for troubleshooting.
		p.mu.Lock()
		if p.status.ObservedAt.After(st.ObservedAt) {
			p.mu.Unlock()
			return
		}
		if prev := p.status; !prev.ObservedAt.IsZero() && prev.State != domain.StateUnknown && prev.Raw != "" {
			st.Raw = prev.Raw
		}
		st.LastJob = p.status.LastJob
		p.status = st
		p.mu.Unlock()
		p.mgr.log.Warn("printer status probe failed", "printer_id", p.ID(), "err", err)
		p.publishStatus(st)
		return
	}
	if st.ObservedAt.IsZero() {
		st.ObservedAt = time.Now().UTC()
	}
	p.mu.Lock()
	if p.status.ObservedAt.After(st.ObservedAt) {
		p.mu.Unlock()
		return
	}
	changed := p.status.State != st.State
	// The status probe says nothing about which job ran last; keep that pointer so a
	// dashboard opened after the fact still shows the responsible document.
	st.LastJob = p.status.LastJob
	p.status = st
	p.mu.Unlock()
	if changed {
		p.mgr.log.Info("printer state changed", "printer_id", p.ID(), "state", st.State)
	}
	p.publishStatus(st)
}

// StartPolling makes sure every printer is polled, and stops all polling when ctx
// ends. Printers already polled (Sync starts pollers) keep their one poller.
func (m *Manager) StartPolling(ctx context.Context) {
	context.AfterFunc(ctx, m.stopPolls)
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.printers {
		go m.pollOne(m.polls, p)
	}
}

// pollOne probes a printer immediately and then on the poll interval, staggered by id so
// a fleet of printers does not query in lockstep.
//
// Exactly one poller per printer is permitted: two pollers sharing a driver's status
// socket interleave queries and read each other's replies, which shows up as a fleet
// that is "offline" for no reason. The polling flag makes every extra start a no-op.
// fontRetry is how long to wait before asking a printer for its fonts again after a
// failed attempt.
const fontRetry = 10 * time.Minute

// learnFonts asks a reachable printer once for its stored fonts (^HW) and records them,
// so the API can tell business systems which fonts — CJK included — each printer has
// without anyone declaring it. Agent printers are asked through the agent.
func (m *Manager) learnFonts(ctx context.Context, p *Printer) {
	if p.Spec().AvailableFonts != nil {
		return
	}
	if _, err := p.labelTools(); err != nil {
		return // only label printers store fonts
	}
	if st := p.View().Status.State; st == domain.StateOffline || st == domain.StateUnknown || st == "" {
		return
	}
	last := p.fontsTriedAt.Load()
	if last != 0 && time.Since(time.Unix(0, last)) < fontRetry {
		return
	}
	p.fontsTriedAt.Store(time.Now().UnixNano())

	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	raw, err := p.HostDirectory(qctx)
	cancel()
	if err != nil {
		m.log.Debug("cannot read printer fonts yet", "printer_id", p.ID(), "err", err)
		return
	}
	fonts := printer.Fonts(printer.ParseHostDirectory(raw))
	if _, err := m.reg.UpdateMetadata(p.ID(), MetadataPatch{AvailableFonts: &fonts}); err != nil {
		return
	}
	if err := m.Sync(ctx); err != nil {
		m.log.Warn("fonts recorded but sync failed", "printer_id", p.ID(), "err", err)
	}
	m.log.Info("printer fonts recorded", "printer_id", p.ID(), "fonts", len(fonts))
}

func (m *Manager) pollOne(ctx context.Context, p *Printer) {
	if !p.polling.CompareAndSwap(false, true) {
		return
	}
	p.probe(ctx)
	h := fnv.New32a()
	_, _ = h.Write([]byte(p.ID()))
	jitter := time.Duration(uint64(h.Sum32()) % uint64(m.pollInterval))
	t := time.NewTimer(jitter)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		p.probe(ctx)
		m.learnFonts(ctx, p)
		m.learnFormats(ctx, p)
		t.Reset(m.pollInterval)
	}
}

// learnFormats records the formats an IPP printer says it takes, once it is reachable,
// so jobs are checked against the printer rather than a guess. A list declared in the
// config is left alone: an operator may keep a printer to fewer formats on purpose.
func (m *Manager) learnFormats(ctx context.Context, p *Printer) {
	fr, ok := p.driver().(driver.FormatReporter)
	if !ok || p.formatsLearned.Load() || m.sourceOf(p.ID()) == SourceAgent {
		return // an agent reports its printers' formats itself
	}
	if !slices.Equal(p.Spec().Formats, printer.DefaultFormats(p.Spec().Driver)) {
		p.formatsLearned.Store(true)
		return
	}
	if st := p.View().Status.State; st == domain.StateOffline || st == domain.StateUnknown || st == "" {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	formats, err := fr.Formats(qctx)
	cancel()
	if err != nil || len(formats) == 0 {
		return
	}
	p.formatsLearned.Store(true)
	if _, err := m.reg.UpdateMetadata(p.ID(), MetadataPatch{Formats: &formats}); err != nil {
		return
	}
	if err := m.Sync(ctx); err != nil {
		m.log.Warn("formats recorded but sync failed", "printer_id", p.ID(), "err", err)
	}
	m.log.Info("printer formats recorded", "printer_id", p.ID(), "formats", formats)
}

// sourceOf reports which source owns a printer's claim (config wins over agent).
func (m *Manager) sourceOf(printerID string) string {
	prov := m.reg.Provenance(printerID)
	if len(prov) == 0 {
		return ""
	}
	return prov[0]
}

// ProbeAll forces an immediate refresh of every printer (admin/maintenance).
func (m *Manager) ProbeAll(ctx context.Context) {
	m.mu.RLock()
	ps := make([]*Printer, 0, len(m.printers))
	for _, p := range m.printers {
		ps = append(ps, p)
	}
	m.mu.RUnlock()
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func(p *Printer) { defer wg.Done(); p.probe(ctx) }(p)
	}
	wg.Wait()
}

func (m *Manager) Close() {
	m.stopPolls()
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, p := range m.printers {
		p.Close()
	}
}
