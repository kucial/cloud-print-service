package job

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/pkg/render/rasteropts"
	"github.com/kucial/cloud-print-service/server/internal/convert"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/driver"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
)

var (
	ErrPrinterNotFound   = errors.New("printer not found")
	ErrPrinterDisabled   = errors.New("printer disabled")
	ErrPrinterNotUsable  = errors.New("printer is not usable")
	ErrQueueFull         = errors.New("printer queue is full")
	ErrInvalidRequest    = errors.New("invalid request")
	ErrNotCancellable    = errors.New("job can no longer be cancelled")
	ErrJobNotFound       = errors.New("job not found")
	ErrPayloadTooLarge   = errors.New("payload exceeds maximum allowed size")
	ErrPayloadEmpty      = errors.New("payload is empty")
	ErrMissingPayload    = errors.New("zpl or payload_base64 is required")
	ErrDuplicatePayload  = errors.New("provide either zpl or payload_base64, not both")
	ErrInvalidBase64     = errors.New("payload_base64 is not valid base64")
	ErrMissingPrinterID  = errors.New("printer_id is required")
	ErrMissingExternalID = errors.New("external_id (or Idempotency-Key) is required for safe retries")
	ErrInvalidCopies     = errors.New("copies out of allowed range")
	ErrInvalidPageCopies = errors.New("invalid page_copies")
	ErrCopiesConflict    = errors.New("copies conflicts with the label's own quantity (^PQ)")
	ErrCopiesUnreadable  = errors.New("copies cannot be applied to this ZPL")
	ErrInvalidPriority   = errors.New("priority must be normal|high")
	ErrFontMode          = errors.New("invalid font mode")
	ErrRasterize         = errors.New("font rasterization failed")
	ErrInvalidFormat     = errors.New("unknown format")
	ErrFormatUnsupported = errors.New("printer does not accept this format")
	ErrUnreadable        = errors.New("document cannot be read")
	ErrPDFToolsMissing   = errors.New("this server cannot convert PDF (poppler-utils is not installed)")
)

// RasterSettings resolves the same defaults for printing, previews and test labels.
func (s *Service) RasterSettings(mode string, override *rasteropts.Options) (rasteropts.Settings, error) {
	if mode != "rasterize" {
		if override != nil {
			return rasteropts.Settings{}, fmt.Errorf("rasterize options require font_mode=rasterize")
		}
		return rasteropts.Settings{}, nil
	}
	var defaults *rasteropts.Options
	if s != nil {
		defaults = s.cfg.RasterDefaults
	}
	base, err := (rasteropts.Settings{}).With(defaults)
	if err != nil {
		return rasteropts.Settings{}, err
	}
	return base.With(override)
}

// SubmitRequest is the API-level request to dispatch one label.
type SubmitRequest struct {
	ClientID       string
	PrinterID      string
	ExternalID     string
	IdempotencyKey string
	ZPL            string // raw label, used when PayloadBase64 is empty
	PayloadBase64  string
	// Payload is the document as bytes, for callers inside the server (test pages).
	Payload []byte
	// Format names what the payload is (zpl, escpos, pdf, png, …); empty means zpl, the
	// only format there was before receipt and office printers.
	Format     string
	Rasterize  *rasteropts.Options
	FontMode   string // native (default) or rasterize registered ZPL fonts
	Copies     int
	PageCopies []int // targeted copies per format page, e.g. [4, 1] for 4 full cartons + 1 tail carton
	Priority   string
	BizRef     string
	Meta       map[string]string
	RequestID  string // optional HTTP X-Request-ID for end-to-end log correlation
}

type Config struct {
	RasterDefaults *rasteropts.Options
	Rasterize      func(context.Context, string, rasteropts.Settings) (string, error)
	QueueSize      int
	MaxAttempts    int
	ConfirmTimeout time.Duration
	QueueTTL       time.Duration
	BaseBackoff    time.Duration
	// SettleFor bounds the wait for printing to start. Idle alone never confirms a job.
	SettleFor time.Duration
	// TrackTimeout is how long CPS follows a job on a printer that keeps its own jobs
	// (IPP) before calling it sent_unknown. Office printers queue and warm up, so it
	// is far longer than ConfirmTimeout. Default 10m.
	TrackTimeout   time.Duration
	MaxPayloadSize int64
	MaxCopies      int
	// Convert turns PDF and images into what a printer takes. Its zero value converts
	// images only (no poppler).
	Convert convert.Converter
	// RejectWhenNotUsable refuses dispatch to a printer whose cached status shows a
	// consumable/error condition. Off by default: the caller usually prefers to try and
	// see, and can filter on `usable` itself. Turn it on when a failed print is worse
	// than a rejected dispatch for that site.
	RejectWhenNotUsable bool
}

type workerHandle struct {
	cancel context.CancelFunc
	stop   chan struct{}
}

// Service owns dispatch. One worker goroutine per printer gives FIFO ordering per
// device and independent failure domains per device.
type Service struct {
	queueMu sync.Mutex
	cfg     Config
	st      store.Store
	mgr     *fleet.Manager
	bus     *observ.Bus
	log     *slog.Logger
	met     *observ.Registry

	mu      sync.Mutex
	queues  map[string]chan string
	running map[string]*workerHandle
	wg      sync.WaitGroup
}

func NewService(cfg Config, st store.Store, mgr *fleet.Manager, b *observ.Bus, log *slog.Logger, met *observ.Registry) *Service {
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 50
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = 3
	}
	if cfg.ConfirmTimeout <= 0 {
		cfg.ConfirmTimeout = 10 * time.Second
	}
	if cfg.QueueTTL <= 0 {
		cfg.QueueTTL = 5 * time.Minute
	}
	if cfg.BaseBackoff <= 0 {
		cfg.BaseBackoff = 500 * time.Millisecond
	}
	if cfg.TrackTimeout <= 0 {
		cfg.TrackTimeout = 10 * time.Minute
	}
	if cfg.SettleFor <= 0 {
		cfg.SettleFor = time.Second
	}
	if cfg.MaxPayloadSize < 0 {
		cfg.MaxPayloadSize = 0 // 0 means unlimited
	}
	if cfg.MaxCopies <= 0 {
		cfg.MaxCopies = 1000
	}
	return &Service{
		cfg: cfg, st: st, mgr: mgr, bus: b, log: log, met: met,
		queues:  map[string]chan string{},
		running: map[string]*workerHandle{},
	}
}

// Start re-queues jobs that were mid-flight when the process died.
func (s *Service) Start(ctx context.Context) error {
	n, err := s.st.RequeueUnfinished(ctx)
	if err != nil {
		return fmt.Errorf("requeue unfinished jobs: %w", err)
	}
	if n > 0 {
		s.log.Warn("interrupted jobs closed without replay after restart", "count", n)
	}
	s.replayQueued(ctx)
	return nil
}

// replayQueued re-dispatches jobs that were accepted but never started. Safe because a
// `queued` job provably sent zero bytes.
func (s *Service) replayQueued(ctx context.Context) {
	jobs, err := s.st.ListJobs(ctx, store.Filter{State: string(domain.JobQueued)})
	if err != nil {
		s.log.Error("cannot list queued jobs to replay", "err", err)
		return
	}
	// ListJobs is newest first; replay oldest first so each printer keeps its FIFO
	// order. Jobs past the queue TTL are expired at dispatch, not here.
	sort.SliceStable(jobs, func(a, b int) bool { return jobs[a].QueuedAt.Before(jobs[b].QueuedAt) })
	for i := range jobs {
		if err := s.enqueue(ctx, &jobs[i]); err != nil {
			s.log.Error("requeue failed", "job_id", jobs[i].ID, "err", err)
		}
	}
}

func (s *Service) Store() store.Store { return s.st }

// Converter is what the service converts documents with (for previews).
func (s *Service) Converter() convert.Converter { return s.cfg.Convert }

// Submit validates, deduplicates and enqueues a job. The bool result reports a replay:
// the caller got an existing job back instead of a new label.
func (s *Service) Submit(ctx context.Context, req SubmitRequest) (*domain.Job, bool, error) {
	payload, err := resolvePayload(req, s.cfg.MaxPayloadSize)
	if err != nil {
		return nil, false, err
	}
	if req.PrinterID == "" {
		return nil, false, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrMissingPrinterID)
	}
	p, ok := s.mgr.Get(req.PrinterID)
	if !ok {
		return nil, false, fmt.Errorf("%w: %s", ErrPrinterNotFound, req.PrinterID)
	}
	if !p.Enabled() {
		return nil, false, fmt.Errorf("%w: %s", ErrPrinterDisabled, req.PrinterID)
	}
	if s.cfg.RejectWhenNotUsable {
		if v := p.View(); !v.Usable {
			return nil, false, fmt.Errorf("%w: %s is %s", ErrPrinterNotUsable, req.PrinterID, v.Status.State)
		}
	}
	externalID := strings.TrimSpace(req.ExternalID)
	if externalID == "" {
		// Without a business key a blind retry would print a duplicate label, so the
		// caller must opt in explicitly via Idempotency-Key.
		externalID = strings.TrimSpace(req.IdempotencyKey)
		if externalID == "" {
			return nil, false, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrMissingExternalID)
		}
	}
	src, format, err := s.resolveFormat(req.Format, p.Spec())
	if err != nil {
		return nil, false, err
	}
	settings, err := s.RasterSettings(req.FontMode, req.Rasterize)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrFontMode, err)
	}
	raster := req.FontMode == "rasterize"
	if (req.FontMode != "" && req.FontMode != "native" && !raster) || (raster && (src != printer.FormatZPL || format != printer.FormatZPL)) {
		return nil, false, fmt.Errorf("%w: %w: use native or rasterize (ZPL only)", ErrInvalidRequest, ErrFontMode)
	}
	if len(req.PageCopies) > 0 && src != printer.FormatZPL {
		return nil, false, fmt.Errorf("%w: %w: page_copies works on ZPL pages only", ErrInvalidRequest, ErrInvalidPageCopies)
	}
	copies := req.Copies
	maxCopies := s.cfg.MaxCopies
	if maxCopies <= 0 {
		maxCopies = 1000
	}
	if len(req.PageCopies) > 0 {
		transformed, totalLabels, err := driver.ApplyPageCopies(string(payload), req.PageCopies)
		if err != nil {
			return nil, false, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrInvalidPageCopies, err)
		}
		if totalLabels == 0 {
			return nil, false, fmt.Errorf("%w: %w: total labels across pages cannot be zero", ErrInvalidRequest, ErrInvalidPageCopies)
		}
		maxTotal := maxCopies * 5
		if maxTotal < 5000 {
			maxTotal = 5000
		}
		if totalLabels > maxTotal {
			return nil, false, fmt.Errorf("%w: %w: total copies across pages exceeds limit (%d)", ErrInvalidRequest, ErrInvalidPageCopies, maxTotal)
		}
		payload = []byte(transformed)
		copies = totalLabels
	} else {
		if copies == 0 {
			copies = 1
		}
		if copies < 1 || copies > maxCopies {
			return nil, false, fmt.Errorf("%w: %w (got %d, allowed 1..%d)", ErrInvalidRequest, ErrInvalidCopies, copies, maxCopies)
		}
	}
	priority := req.Priority
	if priority == "" {
		priority = "normal"
	}
	if priority != "normal" && priority != "high" {
		return nil, false, fmt.Errorf("%w: %w (must be normal|high)", ErrInvalidRequest, ErrInvalidPriority)
	}

	h := sha256.New()
	h.Write(payload)
	if len(req.PageCopies) > 0 {
		h.Write([]byte(fmt.Sprintf(":page_copies=%v", req.PageCopies)))
	}
	sum := h.Sum(nil)
	if raster {
		// Keep old hashes for requests without overrides. Server defaults
		// can change between the original submission and a replay.
		tag := []byte("font_mode=rasterize:")
		if req.Rasterize != nil && *req.Rasterize != (rasteropts.Options{}) {
			options, _ := json.Marshal(req.Rasterize)
			tag = append(tag, options...)
		}
		digest := sha256.Sum256(append(tag, sum...))
		sum = digest[:]
	}

	// A ZPL label sent as is gets its copies as ^PQ — after reading what it already
	// says: a label that sets its own quantity, or ZPL CPS cannot read reliably, is
	// refused rather than printed a guessed number of times.
	if src == printer.FormatZPL && format == printer.FormatZPL && len(req.PageCopies) == 0 && copies > 1 {
		applied, _, err := driver.ApplyCopiesZPL(string(payload), copies)
		switch {
		case errors.Is(err, driver.ErrCopiesConflict):
			return nil, false, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrCopiesConflict, err)
		case err != nil:
			return nil, false, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrCopiesUnreadable, err)
		}
		payload = []byte(applied)
	}

	// Converted once, here: the stored payload is exactly what the printer gets, and the
	// idempotency hash above stays on what the client sent.
	if format != src {
		convStart := time.Now()
		inBytes := len(payload)
		res, err := s.cfg.Convert.Convert(ctx, payload, src, format, p.Spec(), copies)
		convDur := time.Since(convStart)
		s.met.Observe("cps_convert_seconds", convDur.Seconds(), "src", string(src), "dst", string(format))
		if err != nil {
			s.met.Inc("cps_convert_total", "src", string(src), "dst", string(format), "result", "error")
			s.log.Warn("document conversion failed",
				"printer_id", req.PrinterID, "src", string(src), "dst", string(format),
				"in_bytes", inBytes, "ms", convDur.Milliseconds(), "request_id", req.RequestID, "err", err)
		} else {
			s.met.Inc("cps_convert_total", "src", string(src), "dst", string(format), "result", "ok")
			s.log.Info("document converted",
				"printer_id", req.PrinterID, "src", string(src), "dst", string(format),
				"in_bytes", inBytes, "out_bytes", len(res.Data), "ms", convDur.Milliseconds(), "request_id", req.RequestID)
		}
		switch {
		case errors.Is(err, convert.ErrNoPDFTools):
			return nil, false, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrPDFToolsMissing)
		case errors.Is(err, convert.ErrBadDocument):
			return nil, false, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrUnreadable, err)
		case err != nil:
			return nil, false, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrFormatUnsupported, err)
		}
		payload = res.Data
		if s.cfg.MaxPayloadSize > 0 && int64(len(payload)) > s.cfg.MaxPayloadSize {
			return nil, false, fmt.Errorf("%w: %w (%s as %s is %d bytes, max allowed is %d bytes)",
				ErrInvalidRequest, ErrPayloadTooLarge, src, format, len(payload), s.cfg.MaxPayloadSize)
		}
	}

	payloadSHA := hex.EncodeToString(sum)
	// Idempotency: same (client, external_id) => same job, no second label.
	if existing, err := s.st.GetByExternal(ctx, req.ClientID, externalID); err == nil {
		if err := checkIdempotency(existing, externalID, payloadSHA, copies); err != nil {
			return nil, false, err
		}
		return existing, true, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, false, err
	}

	if raster {
		if s.cfg.Rasterize == nil {
			return nil, false, fmt.Errorf("%w: %w: no fonts configured", ErrInvalidRequest, ErrRasterize)
		}
		result, err := s.cfg.Rasterize(ctx, string(payload), settings)
		if err != nil {
			return nil, false, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrRasterize, err)
		}
		payload = []byte(result)
	}

	// Apply CPS-side software print offset for ZPL labels without touching printer NVRAM.
	if format == printer.FormatZPL {
		spec := p.Spec()
		if spec.OffsetXMM != 0 || spec.OffsetYMM != 0 {
			dpmm := spec.DPMM
			if dpmm <= 0 && spec.DPI > 0 {
				dpmm = float64(spec.DPI) / 25.4
			}
			if dpmm <= 0 {
				dpmm = 8
			}
			dx := int(math.Round(spec.OffsetXMM * dpmm))
			dy := int(math.Round(spec.OffsetYMM * dpmm))
			payload = []byte(driver.ApplyOffsetZPL(string(payload), dx, dy))
		}
	}

	// A ZPL label carries its own quantity (^PQ), and a driver that takes copies as a
	// job attribute (IPP) gets the number; for anything else — an ESC/POS receipt —
	// copies means sending the document that many times.
	if format != printer.FormatZPL && copies > 1 && !p.TakesCopies() {
		payload = bytes.Repeat(payload, copies)
		if s.cfg.MaxPayloadSize > 0 && int64(len(payload)) > s.cfg.MaxPayloadSize {
			return nil, false, fmt.Errorf("%w: %w (%d copies make %d bytes, max allowed is %d bytes)",
				ErrInvalidRequest, ErrPayloadTooLarge, copies, len(payload), s.cfg.MaxPayloadSize)
		}
	}

	if raster && s.cfg.MaxPayloadSize > 0 && int64(len(payload)) > s.cfg.MaxPayloadSize {
		return nil, false, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrPayloadTooLarge)
	}
	// Bound the server-side backlog as well as the agent's on-disk FIFO.
	spec := p.Spec()
	if owner := spec.QueueAgent; owner != "" {
		if len(payload) > 32<<20 {
			return nil, false, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrPayloadTooLarge)
		}
		s.queueMu.Lock()
		defer s.queueMu.Unlock()
		waiting, err := s.st.ListJobs(ctx, store.Filter{QueueAgent: owner, PrinterID: req.PrinterID, State: string(domain.JobQueued), Limit: s.cfg.QueueSize, MetadataOnly: true})
		if err != nil {
			return nil, false, err
		}
		if len(waiting) >= s.cfg.QueueSize {
			return nil, false, ErrQueueFull
		}
	}
	var meta map[string]string
	if len(req.Meta) > 0 || req.RequestID != "" {
		meta = make(map[string]string, len(req.Meta)+1)
		for k, v := range req.Meta {
			meta[k] = v
		}
		if req.RequestID != "" {
			if _, exists := meta["request_id"]; !exists {
				meta["request_id"] = req.RequestID
			}
		}
	}

	job := &domain.Job{
		ClientID:       req.ClientID,
		ExternalID:     externalID,
		PrinterID:      req.PrinterID,
		QueueAgent:     spec.QueueAgent,
		WindowsSpooler: spec.Driver == printer.DriverWinSpool,
		State:          domain.JobQueued,
		StateDetail:    "Job accepted and queued in per-printer FIFO queue",
		StatusMessage:  "Queued for dispatch",
		Payload:        string(payload),
		Bytes:          len(payload),
		PayloadSHA:     payloadSHA,
		Format:         format,
		SourceFormat:   sourceIfConverted(src, format),
		Copies:         copies,
		PageCopies:     req.PageCopies,
		Priority:       priority,
		BizRef:         req.BizRef,
		Meta:           meta,
		IdempotencyKey: req.IdempotencyKey,
		QueuedAt:       time.Now().UTC(),
	}
	if job.QueueAgent != "" {
		job.ID = "job_" + rand.Text()
	} // Independent of store sequence resets on restored servers.
	if err := s.st.CreateJob(ctx, job); err != nil {
		// Lost a race with a concurrent submit: check payload/copies before replaying.
		if existing, gerr := s.st.GetByExternal(ctx, req.ClientID, externalID); gerr == nil {
			if cerr := checkIdempotency(existing, externalID, payloadSHA, copies); cerr != nil {
				return nil, false, cerr
			}
			return existing, true, nil
		}
		return nil, false, err
	}
	// Announce acceptance before the worker can start, so subscribers never see
	// `sending` before `queued`.
	s.transition(job, domain.JobQueued, "")
	if err := s.enqueue(ctx, job); err != nil {
		// Release the uncommitted job so the caller can safely retry with the same
		// external_id after 503 Retry-After without hitting a permanently failed replay.
		pctx, cancel := persistCtx(ctx)
		_ = s.st.DeleteJob(pctx, job.ID)
		cancel()
		return nil, false, err
	}
	s.met.Inc("cps_jobs_submitted_total", "printer_id", job.PrinterID, "client_id", job.ClientID)
	return job, false, nil
}

func checkIdempotency(existing *domain.Job, externalID, payloadSHA string, copies int) error {
	if existing.PayloadSHA != payloadSHA {
		return fmt.Errorf("%w: external_id %q was already used with a different payload", store.ErrConflict, externalID)
	}
	if existing.Copies != copies {
		// Same document, different number: replaying the old job would silently
		// print the wrong count.
		return fmt.Errorf("%w: external_id %q was already used with copies=%d", store.ErrConflict, externalID, existing.Copies)
	}
	return nil
}

func persistCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
}

// resolveFormat names the payload's format (src) and the format it goes to the
// printer in: the same when the printer takes it, else what it can be converted to.
func (s *Service) resolveFormat(name string, spec domain.Printer) (src, target printer.Format, err error) {
	src = printer.FormatZPL
	if strings.TrimSpace(name) != "" {
		f, ok := printer.ParseFormat(name)
		if !ok {
			return "", "", fmt.Errorf("%w: %w %q", ErrInvalidRequest, ErrInvalidFormat, name)
		}
		src = f
	}
	if slices.Contains(spec.Formats, src) {
		return src, src, nil
	}
	if t, ok := s.cfg.Convert.Target(src, spec); ok {
		return src, t, nil
	}
	if src == printer.FormatPDF && s.cfg.Convert.PDFToPPM == "" {
		// Say why when the only thing missing is poppler on this server, not a printer
		// that could never print a PDF.
		withTools := convert.Converter{PDFToPPM: "pdftoppm", PDFToPS: "pdftops"}
		if _, ok := withTools.Target(src, spec); ok {
			return "", "", fmt.Errorf("%w: %w", ErrInvalidRequest, ErrPDFToolsMissing)
		}
	}
	return "", "", fmt.Errorf("%w: %w: %s (it takes %v)", ErrInvalidRequest, ErrFormatUnsupported, src, spec.Formats)
}

func sourceIfConverted(src, sent printer.Format) printer.Format {
	if src == sent {
		return ""
	}
	return src
}

func resolvePayload(req SubmitRequest, max int64) ([]byte, error) {
	var payload []byte
	switch {
	case req.Payload != nil && (req.PayloadBase64 != "" || req.ZPL != ""):
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrDuplicatePayload)
	case req.Payload != nil:
		payload = req.Payload
	case req.PayloadBase64 != "" && req.ZPL != "":
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrDuplicatePayload)
	case req.PayloadBase64 != "":
		b, err := base64.StdEncoding.DecodeString(req.PayloadBase64)
		if err != nil {
			return nil, fmt.Errorf("%w: %w: %v", ErrInvalidRequest, ErrInvalidBase64, err)
		}
		payload = b
	case req.ZPL != "":
		payload = []byte(req.ZPL)
	default:
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrMissingPayload)
	}
	if len(payload) == 0 {
		return nil, fmt.Errorf("%w: %w", ErrInvalidRequest, ErrPayloadEmpty)
	}
	if max > 0 && int64(len(payload)) > max {
		return nil, fmt.Errorf("%w: %w (%d bytes, max allowed is %d bytes)", ErrInvalidRequest, ErrPayloadTooLarge, len(payload), max)
	}
	return payload, nil
}

func (s *Service) enqueue(ctx context.Context, j *domain.Job) error {
	if j.QueueAgent != "" {
		return nil
	} // Pulled directly from the persistent store.
	s.mu.Lock()
	q, ok := s.queues[j.PrinterID]
	if !ok {
		q = make(chan string, s.cfg.QueueSize)
		s.queues[j.PrinterID] = q
	}
	_, hasWorker := s.running[j.PrinterID]
	s.mu.Unlock()

	p, pok := s.mgr.Get(j.PrinterID)
	if pok {
		p.SetQueueDepth(len(q) + 1)
	}

	select {
	case q <- j.ID:
		if p, pok := s.mgr.Get(j.PrinterID); pok {
			p.SetQueueDepth(len(q))
		}
	default:
		if p, pok := s.mgr.Get(j.PrinterID); pok {
			p.SetQueueDepth(len(q))
		}
		s.met.Inc("cps_queue_full_total", "printer_id", j.PrinterID)
		return fmt.Errorf("%w: printer %s has %d queued jobs", ErrQueueFull, j.PrinterID, len(q))
	}

	if !hasWorker {
		s.mu.Lock()
		if _, exists := s.running[j.PrinterID]; !exists {
			wctx, wcancel := context.WithCancel(context.WithoutCancel(ctx))
			h := &workerHandle{cancel: wcancel, stop: make(chan struct{})}
			s.running[j.PrinterID] = h
			s.wg.Add(1)
			go s.worker(wctx, j.PrinterID, q, h)
		}
		s.mu.Unlock()
	}
	return nil
}

func (s *Service) worker(ctx context.Context, printerID string, q chan string, h *workerHandle) {
	defer s.wg.Done()
	defer func() {
		h.cancel()
		s.mu.Lock()
		if cur, ok := s.running[printerID]; ok && cur == h {
			delete(s.running, printerID)
		}
		s.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-h.stop:
			return
		case id := <-q:
			s.executeSafely(ctx, printerID, id)
			if p, ok := s.mgr.Get(printerID); ok {
				p.SetQueueDepth(len(q))
			}
		}
	}
}

// executeSafely runs a job and contains a panic to that job: a driver or store bug
// must never take the printer's worker down and strand the whole queue.
func (s *Service) executeSafely(ctx context.Context, printerID, jobID string) {
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("panic executing job", "printer_id", printerID, "job_id", jobID, "panic", r, "stack", string(debug.Stack()))
			s.met.Inc("cps_dispatch_panics_total", "printer_id", printerID)
			if j, err := s.st.GetJob(context.Background(), jobID); err == nil {
				s.fail(context.Background(), j, fmt.Sprintf("internal panic: %v", r))
			}
		}
	}()
	s.execute(ctx, printerID, jobID)
}

// execute runs one job to a terminal state, retrying only failures that provably
// produced zero bytes on the driver.
func (s *Service) execute(ctx context.Context, printerID, jobID string) {
	loadCtx, cancel := persistCtx(ctx)
	defer cancel()
	j, err := s.st.GetJob(loadCtx, jobID)
	if err != nil {
		return
	}
	if j.State != domain.JobQueued {
		return // cancelled or failed before we got to it
	}
	if time.Since(j.QueuedAt) > s.cfg.QueueTTL {
		s.failQueued(loadCtx, j, "queued_too_long: job waited "+time.Since(j.QueuedAt).Truncate(time.Second).String()+" before dispatch")
		return
	}
	p, ok := s.mgr.Get(printerID)
	if !ok {
		s.failQueued(loadCtx, j, "printer "+printerID+" is no longer registered")
		return
	}

	if j.QueueAgent != "" {
		return
	}
	if j.QueueAgent != p.Spec().QueueAgent || j.WindowsSpooler != (p.Spec().Driver == printer.DriverWinSpool) {
		s.failQueued(loadCtx, j, "printer backend changed while queued")
		return
	}
	j.State = domain.JobSending
	j.StateDetail = "Worker is transmitting the document to the printer"
	j.StatusMessage = "Transmitting to printer"
	j.Attempts = 0
	// Persist before touching the printer: the boot reaper resolves anything left in
	// `sending`, and TransitionJob ensures a job cancelled concurrently never prints.
	if err := s.st.TransitionJob(loadCtx, j, domain.JobQueued); err != nil {
		if !errors.Is(err, store.ErrStateMismatch) && !errors.Is(err, store.ErrNotFound) {
			s.log.Error("failed to mark job sending; aborting dispatch", "job_id", j.ID, "err", err)
		}
		return
	}
	s.transition(j, domain.JobSending, "")

	payload := []byte(j.Payload)
	doc := driver.Doc{Data: payload, Format: j.Format, Copies: 1, Name: j.ID}
	if p.TakesCopies() {
		doc.Copies = j.Copies // otherwise the copies are already in the payload (or ^PQ)
	}
	var lastErr string
	var sent driver.Sent
	sendOK := false

	for attempt := 1; attempt <= s.cfg.MaxAttempts; attempt++ {
		if ctx.Err() != nil {
			return // shutting down: leave as sending; boot reaper resolves it
		}
		at := &domain.Attempt{JobID: j.ID, AttemptNo: attempt, StartedAt: time.Now().UTC()}
		sendCtx, sendCancel := context.WithTimeout(ctx, s.cfg.ConfirmTimeout)
		res, sendErr := p.Dispatch(sendCtx, doc)
		sendCancel()
		n := res.Bytes
		j.Attempts = attempt
		fin := time.Now().UTC()
		at.FinishedAt = &fin
		at.BytesSent = n

		switch {
		case sendErr == nil:
			at.Result = "ok"
			if res.SpoolError != "" {
				at.Result = "unconfirmed"
				at.Error = res.SpoolError
			} else if res.SpoolerJobID != 0 {
				at.Result = "spooled"
			}
			pctx, pcancel := persistCtx(ctx)
			_ = s.st.AddAttempt(pctx, at)
			pcancel()
			sendOK = true
			sent = res
			lastErr = ""

		case errors.Is(sendErr, driver.ErrRejected):
			// The printer answered "no" (e.g. a format it cannot print): nothing
			// printed, and the same document will be refused again.
			at.Result = "rejected"
			at.Error = sendErr.Error()
			pctx, pcancel := persistCtx(ctx)
			_ = s.st.AddAttempt(pctx, at)
			s.met.Inc("cps_dispatch_failures_total", "reason", "rejected", "printer_id", printerID)
			s.fail(pctx, j, sendErr.Error())
			pcancel()
			return

		case n > 0:
			// Ambiguous: part of a label reached the driver. Never auto-retry.
			at.Result = "partial_write"
			at.Error = sendErr.Error()
			pctx, pcancel := persistCtx(ctx)
			_ = s.st.AddAttempt(pctx, at)
			j.PartialWrite = true
			j.LastError = sendErr.Error()
			now := time.Now().UTC()
			j.SentAt = &now
			s.finish(pctx, j, domain.JobFailed)
			pcancel()
			s.met.Inc("cps_dispatch_failures_total", "reason", "partial_write", "printer_id", printerID)
			return

		default:
			// Zero bytes on the printer: retrying is safe.
			at.Result = "write_error"
			at.Error = sendErr.Error()
			pctx, pcancel := persistCtx(ctx)
			_ = s.st.AddAttempt(pctx, at)
			pcancel()
			lastErr = sendErr.Error()
			if attempt == s.cfg.MaxAttempts {
				break
			}
			s.log.Warn("dispatch failed, retrying", "job_id", j.ID, "printer_id", printerID,
				"attempt", attempt, "err", sendErr)
			s.met.Inc("cps_dispatch_failures_total", "reason", "write_error", "printer_id", printerID)
			if !sleepCtx(ctx, backoff(s.cfg.BaseBackoff, attempt)) {
				return
			}
		}
		if sendOK {
			break
		}
	}

	if !sendOK {
		pctx, pcancel := persistCtx(ctx)
		s.fail(pctx, j, lastErr)
		pcancel()
		return
	}

	now := time.Now().UTC()
	j.SentAt = &now
	s.met.Observe("cps_dispatch_seconds", time.Since(j.QueuedAt).Seconds(), "printer_id", printerID)

	if j.WindowsSpooler || sent.SpoolerJobID != 0 || sent.SpoolError != "" {
		pctx, pcancel := persistCtx(ctx)
		defer pcancel()
		j.SpoolerJobID = sent.SpoolerJobID
		if sent.SpoolError != "" || sent.SpoolerJobID == 0 {
			j.SubmissionUncertain = true
			j.LastError = sent.SpoolError
			if j.LastError == "" {
				j.LastError = "Missing Windows job ID"
			}
			s.finishWith(pctx, j, domain.JobFailed, j.LastError, "Submission unconfirmed. Check the Windows queue and output before retrying.")
			return
		}
		s.finishWith(pctx, j, domain.JobSpooled, fmt.Sprintf("Windows spooler accepted job %d (%d bytes). Physical output is unknown.", sent.SpoolerJobID, sent.Bytes), "Accepted by Windows Print Spooler")
		return
	}
	// Bytes are on the wire. From here on CPS must not create a second label.
	confirmStart := time.Now()
	confirmed, failure, tracked := s.track(ctx, j, p, sent)
	unconfirmed := ""
	if !tracked {
		confirmed, unconfirmed = s.confirm(ctx, p)
	}
	s.met.Observe("cps_confirm_seconds", time.Since(confirmStart).Seconds(), "printer_id", printerID)
	if confirmed {
		detail := "Printer status changed from printing to idle after dispatch"
		message := "Printer reported printing followed by idle"
		if tracked {
			detail = "Confirmed by the printer's own job record: " + strings.TrimPrefix(j.StateDetail, "Printer reports ")
			message = "Printer reported job completion"
		}
		pctx, pcancel := persistCtx(ctx)
		s.finishWith(pctx, j, domain.JobPrinted, detail, message)
		pcancel()
		return
	}
	if failure != "" {
		// The printer itself says the job ended without printing (cancelled at the
		// panel, aborted on an error): a definite failure, not an unknown.
		j.LastError = failure
		pctx, pcancel := persistCtx(ctx)
		s.finish(pctx, j, domain.JobFailed)
		pcancel()
		return
	}
	j.LastError = unconfirmed
	if tracked {
		j.LastError = "printer job completion could not be verified"
	}
	pctx, pcancel := persistCtx(ctx)
	// The send attempt was recorded at dispatch. Missing confirmation is a job outcome.
	s.met.Inc("cps_sent_unknown_total", "printer_id", printerID)
	s.log.Error("job sent but unconfirmed — needs human check", "job_id", j.ID, "printer_id", printerID, "bytes", sent.Bytes)
	s.finishWith(pctx, j, domain.JobSentUnknown, j.LastError+". Check output before resubmitting.", "Sent. "+j.LastError+". Manual check required.")
	pcancel()
}

// track follows the job on a printer that keeps its own job list. tracked is false
// when the printer has none (raw-socket printers): confirm then reads status instead.
// failure is set when the printer reports the job ended without printing.
func (s *Service) track(ctx context.Context, j *domain.Job, p *fleet.Printer, sent driver.Sent) (printed bool, failure string, tracked bool) {
	if sent.Ref == "" {
		return false, "", false // the printer gave no job of its own to follow
	}
	deadline := time.Now().Add(s.cfg.TrackTimeout)
	lastDetail := ""
	for {
		qctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		t, ok, err := p.Track(qctx, sent)
		cancel()
		if !ok {
			return false, "", false
		}
		if err == nil {
			if t.Detail != lastDetail {
				lastDetail = t.Detail
				j.StateDetail = "Printer reports " + t.Detail
				_ = s.st.UpdateJob(context.WithoutCancel(ctx), j)
			}
			if t.Done {
				if t.Printed {
					return true, "", true
				}
				return false, "printer ended the job without printing: " + t.Detail, true
			}
		}
		if time.Now().After(deadline) {
			return false, "", true
		}
		if !sleepCtx(ctx, 500*time.Millisecond) {
			return false, "", true
		}
	}
}

// A fresh printing -> idle transition is evidence for a raw printer. Generic
// busy (e.g. warming up), reachability and idle alone are not confirmation.
func (s *Service) confirm(ctx context.Context, p *fleet.Printer) (bool, string) {
	switch p.Spec().Driver {
	case printer.DriverESCPOS, printer.DriverESCPR:
		return false, "This protocol has no print completion status"
	case printer.DriverIPP:
		return false, "No printer job record available"
	}
	ctx, cancel := context.WithTimeout(ctx, s.cfg.ConfirmTimeout)
	defer cancel()
	settle := time.Now().Add(min(s.cfg.SettleFor, s.cfg.ConfirmTimeout/3))
	printing := false
	for probe := 0; ctx.Err() == nil; probe++ {
		st, err := p.Status(ctx)
		if err != nil || ctx.Err() != nil || st.State == domain.StateUnknown {
			return false, "Printer status unavailable after dispatch"
		}
		switch {
		case st.State == domain.StatePrinting:
			printing = true
		case st.State == domain.StateIdle && printing:
			return true, ""
		case st.State.BlocksUse():
			return false, "Printer reported " + string(st.State) + " after dispatch"
		}
		if !printing && !time.Now().Before(settle) {
			return false, "No printing activity observed after dispatch"
		}
		// Catch short labels even when the first status request overtakes the job.
		delay := min(100*time.Millisecond, max(5*time.Millisecond, s.cfg.ConfirmTimeout/5))
		if !printing {
			if probe < 2 {
				delay = 10 * time.Millisecond
			}
			delay = min(delay, time.Until(settle))
		}
		if !sleepCtx(ctx, delay) {
			break
		}
	}
	return false, "Printer did not confirm completion before the deadline"
}

func backoff(base time.Duration, attempt int) time.Duration {
	d := base
	for i := 1; i < attempt; i++ {
		d *= 2
	}
	if d > 10*time.Second {
		d = 10 * time.Second
	}
	return d // + jitter: callers that care can add it; keep deterministic for tests
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func (s *Service) fail(ctx context.Context, j *domain.Job, msg string) {
	j.State = domain.JobFailed
	j.LastError = msg
	now := time.Now().UTC()
	j.FinishedAt = &now
	s.finish(ctx, j, domain.JobFailed)
}

func (s *Service) finish(ctx context.Context, j *domain.Job, state domain.JobState) {
	s.finishWith(ctx, j, state, "", "")
}

// finishWith is finish with the state detail and message said by the caller, when it
// knows more than the state does (e.g. the printer itself confirmed the job, or could
// not).
func (s *Service) finishWith(ctx context.Context, j *domain.Job, state domain.JobState, detail, message string) {
	j.State = state
	if state.Terminal() {
		now := time.Now().UTC()
		j.FinishedAt = &now
	}
	switch state {
	case domain.JobSentUnknown:
		j.StateDetail = "Bytes delivered to printer socket but physical confirmation was not received; manual check required to prevent duplicate labels"
		j.StatusMessage = "Unconfirmed physical outcome; manual check required"
	case domain.JobCancelled:
		j.StateDetail = "Job cancelled by operator before transmission began"
		j.StatusMessage = "Cancelled"
	case domain.JobFailed:
		j.StateDetail = "Job failed before completion: " + j.LastError
		j.StatusMessage = "Failed"
	}
	if detail != "" {
		j.StateDetail = detail
	}
	if message != "" {
		j.StatusMessage = message
	}
	if err := s.st.UpdateJob(ctx, j); err != nil {
		s.log.Error("failed to persist job", "job_id", j.ID, "err", err)
	}
	s.transition(j, state, j.LastError)
}

func (s *Service) transition(j *domain.Job, state domain.JobState, msg string) {
	s.met.Inc("cps_jobs_total", "state", string(state), "printer_id", j.PrinterID)
	attrs := []any{
		"event", "job.state", "job_id", j.ID, "client_id", j.ClientID,
		"printer_id", j.PrinterID, "biz_ref", j.BizRef, "state", string(state),
		"attempts", j.Attempts, "bytes", j.Bytes, "msg", msg,
	}
	if reqID := j.Meta["request_id"]; reqID != "" {
		attrs = append(attrs, "request_id", reqID)
	}
	s.log.Info("job.state", attrs...)
	if p, ok := s.mgr.Get(j.PrinterID); ok {
		p.NoteJob(j.ID, state)
	}
	s.bus.Publish(observ.Event{Topic: "job.state", Data: map[string]any{
		"job_id":      j.ID,
		"client_id":   j.ClientID,
		"printer_id":  j.PrinterID,
		"external_id": j.ExternalID,
		"state":       string(state),
		"biz_ref":     j.BizRef,
		"attempts":    j.Attempts,
		"at":          time.Now().UTC(),
	}})
}

// Get returns a job, scoped to the owning client (cross-client access is 404).
func (s *Service) Get(ctx context.Context, clientID, id string) (*domain.Job, error) {
	j, err := s.st.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if clientID != "" && j.ClientID != clientID {
		return nil, store.ErrNotFound
	}
	return j, nil
}

// failQueued transitions a queued job to failed only if it is still queued.
// Returns true if the transition succeeded.
func (s *Service) failQueued(ctx context.Context, j *domain.Job, reason string) bool {
	j.LastError = reason
	j.State = domain.JobFailed
	now := time.Now().UTC()
	j.FinishedAt = &now
	j.StateDetail = "Job failed before completion: " + j.LastError
	j.StatusMessage = "Failed"
	if err := s.st.TransitionJob(ctx, j, domain.JobQueued); err != nil {
		if !errors.Is(err, store.ErrStateMismatch) && !errors.Is(err, store.ErrNotFound) {
			s.log.Error("failed to persist job", "job_id", j.ID, "err", err)
		}
		return false
	}
	s.transition(j, domain.JobFailed, j.LastError)
	return true
}

// Cancel aborts a job that has not yet been written to a driver.
func (s *Service) Cancel(ctx context.Context, clientID, id string) (*domain.Job, error) {
	j, err := s.Get(ctx, clientID, id)
	if err != nil {
		return nil, err
	}
	if j.QueueAgent != "" {
		return s.CancelLocal(ctx, j.QueueAgent, id, clientID, "")
	}
	switch j.State {
	case domain.JobQueued:
		j.State = domain.JobCancelled
		j.StateDetail = "Job cancelled by operator before transmission began"
		j.StatusMessage = "Cancelled"
		now := time.Now().UTC()
		j.FinishedAt = &now
		if err := s.st.TransitionJob(ctx, j, domain.JobQueued); err != nil {
			if errors.Is(err, store.ErrStateMismatch) {
				cur, gerr := s.Get(ctx, clientID, id)
				if gerr != nil {
					return nil, gerr
				}
				return cur, fmt.Errorf("%w: job is %s", ErrNotCancellable, cur.State)
			}
			return nil, err
		}
		s.transition(j, domain.JobCancelled, "")
		return j, nil
	case domain.JobSending:
		if j.WindowsSpooler {
			return j, fmt.Errorf("%w: Windows submission already started", ErrNotCancellable)
		}
		// Best effort: ask the printer to abort, then let the worker settle the state.
		if p, ok := s.mgr.Get(j.PrinterID); ok {
			cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
			_ = p.Cancel(cctx)
			cancel()
		}
		j.LastError = "cancel requested while sending"
		// Only record the cancel note if the worker has not already settled the job.
		_ = s.st.TransitionJob(ctx, j, domain.JobSending)
		return j, nil
	default:
		return j, fmt.Errorf("%w: job is %s", ErrNotCancellable, j.State)
	}
}

// Resolve records a physical check. It never cancels or retries a Windows job.
func (s *Service) Resolve(ctx context.Context, clientID, id string, resolvedState domain.JobState, note string) (*domain.Job, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	j, err := s.Get(ctx, clientID, id)
	if err != nil {
		return nil, err
	}
	previous := j.State
	if previous != domain.JobSentUnknown && previous != domain.JobSpooled {
		return nil, fmt.Errorf("%w: job %s is in state %s; only sent_unknown or spooled jobs can be manually resolved", ErrInvalidRequest, id, j.State)
	}
	if resolvedState != domain.JobPrinted && resolvedState != domain.JobFailed {
		return nil, fmt.Errorf("%w: resolution must be 'printed' or 'failed'", ErrInvalidRequest)
	}

	j.State = resolvedState
	now := time.Now().UTC()
	j.FinishedAt = &now
	if j.Meta == nil {
		j.Meta = map[string]string{}
	}
	if note != "" {
		j.Meta["resolution_note"] = note
	}
	j.Meta["resolved_by"] = "operator"
	if resolvedState == domain.JobPrinted {
		j.StateDetail = "Manually verified and confirmed printed by warehouse operator"
		j.StatusMessage = "Printed (manually verified)"
	} else {
		j.StateDetail = "Manually verified not printed by warehouse operator"
		j.StatusMessage = "Failed (manually resolved)"
		if note != "" {
			j.StateDetail += ": " + note
		}
	}
	if err := s.st.TransitionJob(ctx, j, previous); err != nil {
		return nil, err
	}
	s.transition(j, resolvedState, note)
	s.log.Info("job manually resolved", "previous_state", previous, "job_id", j.ID, "resolved_state", resolvedState, "note", note)
	return j, nil
}

func (s *Service) List(ctx context.Context, f store.Filter) ([]domain.Job, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	return s.st.ListJobs(ctx, f)
}

func (s *Service) Attempts(ctx context.Context, clientID, jobID string) ([]domain.Attempt, error) {
	if _, err := s.Get(ctx, clientID, jobID); err != nil {
		return nil, err
	}
	return s.st.Attempts(ctx, jobID)
}

// StopPrinter signals the worker for a removed printer to exit once any in-flight job
// finishes, and detaches its queue.
func (s *Service) StopPrinter(printerID string) {
	s.mu.Lock()
	h, ok := s.running[printerID]
	delete(s.running, printerID)
	delete(s.queues, printerID)
	s.mu.Unlock()
	if ok {
		close(h.stop)
	}
}

// Stop cancels all workers and waits for in-flight workers to persist final state.
func (s *Service) Stop() {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.running))
	for _, h := range s.running {
		cancels = append(cancels, h.cancel)
	}
	s.mu.Unlock()
	for _, c := range cancels {
		c()
	}
	s.wg.Wait()
}
