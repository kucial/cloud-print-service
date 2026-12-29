// Package api exposes the HTTP surface consumed by ERP/WMS and operator tooling.
package httpapi

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/pkg/render"
	"github.com/kucial/cloud-print-service/pkg/render/rasteropts"
	"github.com/kucial/cloud-print-service/server/internal/discovery"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

type Server struct {
	// streamsDone ends every open event stream (see StopStreams).
	streamsDone chan struct{}
	stopOnce    sync.Once

	mgr            *fleet.Manager
	jobs           *job.Service
	bus            *observ.Bus
	log            *slog.Logger
	met            *observ.Registry
	auth           *Auth
	tokens         *token.Service
	agents         *fleet.AgentRegistry
	web            WebConfig
	fonts          *render.FontLibrary
	previews       atomic.Pointer[previewCache]
	previewSlots   chan struct{}
	disco          *discovery.Service
	agentTTL       time.Duration
	agentEnrollTTL time.Duration

	maxBatch   int
	maxPayload int64
	startedAt  time.Time
	version    string
}

// New builds the API server. auth may be nil in tests to disable authentication.
func New(mgr *fleet.Manager, js *job.Service, b *observ.Bus, auth *Auth, tok *token.Service,
	log *slog.Logger, met *observ.Registry, maxBatch int, maxPayload int64) *Server {
	return &Server{mgr: mgr, jobs: js, bus: b, auth: auth, tokens: tok, log: log, met: met,
		maxBatch: maxBatch, maxPayload: maxPayload, startedAt: time.Now(),
		previewSlots: make(chan struct{}, 2),
		streamsDone:  make(chan struct{})}
}

// StopStreams ends every open event stream. http.Server.Shutdown waits for handlers to
// return but never cancels them, and an event stream never returns on its own: with a
// panel open, shutdown would sit out its whole grace period (and docker stop would kill
// the process first). Register it with RegisterOnShutdown; clients reconnect anyway.
func (s *Server) StopStreams() {
	s.stopOnce.Do(func() { close(s.streamsDone) })
}

// Handler returns the fully wired http.Handler.
func (s *Server) Handler() http.Handler {
	apiMux := http.NewServeMux()

	// --- fleet visibility -------------------------------------------------
	apiMux.HandleFunc("GET /api/v1/printers", RequireBusiness(s.listPrinters))
	apiMux.HandleFunc("GET /api/v1/printers/status", RequireBusiness(s.bulkStatus))
	apiMux.HandleFunc("GET /api/v1/printers/{printer_id}", RequireBusiness(s.getPrinter))
	apiMux.HandleFunc("PATCH /api/v1/printers/{printer_id}", RequireAdmin(s.updatePrinter))
	apiMux.HandleFunc("GET /api/v1/printers/{printer_id}/status", RequireBusiness(s.getPrinterStatus))
	apiMux.HandleFunc("GET /api/v1/printers/{printer_id}/jobs", RequireBusiness(s.listPrinterJobs))
	apiMux.HandleFunc("POST /api/v1/printers/{printer_id}/test", RequireAdmin(s.testPrint))
	apiMux.HandleFunc("POST /api/v1/printers/{printer_id}/identify", RequireAdmin(s.identify))
	apiMux.HandleFunc("GET /api/v1/printers/{printer_id}/diagnostics", RequireAdmin(s.diagnostics))
	apiMux.HandleFunc("POST /api/v1/printers/{printer_id}/maintenance", RequireAdmin(s.maintenance))
	apiMux.HandleFunc("POST /api/v1/printers/probe", RequireAdmin(s.probeAll))

	// --- dispatch ---------------------------------------------------------
	apiMux.HandleFunc("POST /api/v1/jobs", RequireBusiness(s.submitJob))
	apiMux.HandleFunc("POST /api/v1/jobs/raw", RequireBusiness(s.submitRawJob))
	apiMux.HandleFunc("POST /api/v1/jobs/batch", RequireBusiness(s.submitBatch))
	apiMux.HandleFunc("GET /api/v1/jobs", RequireBusiness(s.listJobs))
	apiMux.HandleFunc("GET /api/v1/jobs/status", RequireBusiness(s.bulkJobStatus))
	apiMux.HandleFunc("POST /api/v1/jobs/status", RequireBusiness(s.bulkJobStatus))
	apiMux.HandleFunc("GET /api/v1/jobs/{job_id}", RequireBusiness(s.getJob))
	apiMux.HandleFunc("POST /api/v1/jobs/{job_id}/cancel", RequireBusiness(s.cancelJob))
	apiMux.HandleFunc("POST /api/v1/jobs/{job_id}/resolve", RequireBusiness(s.resolveJob))
	apiMux.HandleFunc("GET /api/v1/jobs/{job_id}/attempts", RequireBusiness(s.getJobAttempts))

	// --- preview (business + admin) ---------------------------------------
	apiMux.HandleFunc("POST /api/v1/preview", RequireBusiness(s.previewZPL))

	// --- events -----------------------------------------------------------
	apiMux.HandleFunc("GET /api/v1/events", RequireBusiness(s.events))

	// --- auth self-check (any authenticated token) ------------------------
	apiMux.HandleFunc("GET /api/v1/auth/me", s.authMe)

	// --- token administration (admin only) --------------------------------
	apiMux.HandleFunc("POST /api/v1/admin/tokens", RequireAdmin(s.issueToken))
	apiMux.HandleFunc("GET /api/v1/admin/tokens", RequireAdmin(s.listTokens))
	apiMux.HandleFunc("DELETE /api/v1/admin/tokens/{token_id}", RequireAdmin(s.revokeToken))
	apiMux.HandleFunc("POST /api/v1/admin/tokens/{token_id}/rotate", RequireAdmin(s.rotateToken))
	apiMux.HandleFunc("DELETE /api/v1/admin/tokens/{token_id}/purge", RequireAdmin(s.deleteToken))
	apiMux.HandleFunc("GET /api/v1/admin/fonts", RequireAdmin(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"items": s.fonts.RasterFonts()})
	}))
	apiMux.HandleFunc("POST /api/v1/admin/preview", RequireAdmin(s.previewZPL))
	apiMux.HandleFunc("POST /api/v1/admin/printers/{printer_id}/preview", RequireAdmin(s.previewDocument))
	apiMux.HandleFunc("GET /api/v1/admin/debug/summary", RequireAdmin(s.debugSummary))

	// --- agent (edge) surface: scope-limited, never dispatches ----------------------
	s.queueRoutes(apiMux)
	apiMux.HandleFunc("POST /api/v1/agents/register", RequireAgent(s.agentRegister))
	apiMux.HandleFunc("POST /api/v1/agents/heartbeat", RequireAgent(s.agentHeartbeat))
	apiMux.HandleFunc("POST /api/v1/agents/token/refresh", RequireAgent(s.agentTokenRefresh))
	apiMux.HandleFunc("POST /api/v1/agents/token/ack", RequireAgent(s.agentTokenAck))
	apiMux.HandleFunc("POST /api/v1/agents/{agent_id}/printers/{printer_id}/status", RequireAgent(s.agentPrinterStatus))
	apiMux.HandleFunc("GET /api/v1/agents", RequireAdmin(s.listAgents))
	apiMux.HandleFunc("POST /api/v1/admin/agents/enroll", RequireEnroll(s.enrollAgent))
	apiMux.HandleFunc("DELETE /api/v1/agents/{agent_id}", RequireAdmin(s.deleteAgent))

	// --- discovery: candidates until a human adopts them ---------------------------
	apiMux.HandleFunc("GET /api/v1/admin/discovery", RequireAdmin(s.discoveryStatus))
	apiMux.HandleFunc("POST /api/v1/admin/discovery/scan", RequireAdmin(s.scanDiscovery))
	apiMux.HandleFunc("GET /api/v1/admin/discovery/candidates", RequireAdmin(s.listCandidates))
	apiMux.HandleFunc("POST /api/v1/admin/discovery/candidates/{device_key}/adopt", RequireAdmin(s.adoptCandidate))
	apiMux.HandleFunc("POST /api/v1/admin/discovery/candidates/{device_key}/dismiss", RequireAdmin(s.dismissCandidate))

	// --- ops: unauthenticated, carries no business data -------------------
	opsMux := http.NewServeMux()
	opsMux.HandleFunc("GET /healthz", s.healthz)
	opsMux.HandleFunc("GET /readyz", s.readyz)
	opsMux.HandleFunc("GET /metrics", s.metrics)

	root := http.NewServeMux()
	if s.auth != nil {
		// Every /api/v1 route requires a bearer key; ops routes stay open.
		root.Handle("/api/v1/", s.auth.Middleware(apiMux))
	} else {
		root.Handle("/api/v1/", apiMux)
	}
	root.Handle("/", opsMux)

	// OpenAPI documentation: interactive web preview + raw JSON/YAML specs
	s.mountOpenAPI(root)

	// Operator panel: embedded assets, same origin as the API, no separate deploy.
	if s.web.Enabled {
		wh, err := newWebHandler(s.web)
		if err != nil {
			return logRequests(s.log, errorHandler(err))
		}
		wh.mount(root)
	}
	return logRequests(s.log, root)
}

// ---------------------------------------------------------------- printers

// SetAgentTTL sets the lifetime of exchanged agent credentials (default 1 year).
func (s *Server) SetAgentTTL(d time.Duration)       { s.agentTTL = d }
func (s *Server) SetAgentEnrollTTL(d time.Duration) { s.agentEnrollTTL = d }

// SetAgents wires the edge-agent surface (registration, heartbeat, status).
func (s *Server) SetAgents(a *fleet.AgentRegistry) { s.agents = a }

// SetWebConfig enables the embedded operator panel (see WebConfig).
func (s *Server) SetWebConfig(cfg WebConfig) { s.web = cfg }

// SetVersion stamps the server build version reported by /healthz, /readyz, /metrics,
// and /api/v1/admin/debug/summary.
func (s *Server) SetVersion(v string) { s.version = v }

func (s *Server) serverVersion() string {
	if s.version != "" {
		return s.version
	}
	return "dev"
}

func errorHandler(err error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, http.StatusInternalServerError, "panel_unavailable", err.Error())
	})
}

func (s *Server) listPrinters(w http.ResponseWriter, r *http.Request) {
	f := fleet.Filter{
		Site:      r.URL.Query().Get("site"),
		Model:     r.URL.Query().Get("model"),
		PaperSize: r.URL.Query().Get("paper_size"),
	}
	if v := r.URL.Query().Get("enabled"); v != "" {
		b := v == "true" || v == "1"
		f.Enabled = &b
	}
	if v := r.URL.Query().Get("usable"); v != "" {
		b := v == "true" || v == "1"
		f.Usable = &b
	}
	items := s.mgr.List(f)
	s.refreshGauges(items)
	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"count": len(items),
	})
}

// bulkStatus is the warehouse-dashboard endpoint: one round trip for the whole fleet.
func (s *Server) bulkStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ids := splitCSV(q.Get("ids"))
	var items []domain.Printer
	if len(ids) > 0 {
		items = s.mgr.ViewsByIDs(ids)
	} else {
		items = s.mgr.List(fleet.Filter{
			Site:      q.Get("site"),
			Model:     q.Get("model"),
			PaperSize: q.Get("paper_size"),
		})
	}
	s.refreshGauges(items)

	usable, blocked := 0, 0
	for _, p := range items {
		if p.Usable {
			usable++
		} else {
			blocked++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":       items,
		"count":       len(items),
		"usable":      usable,
		"not_usable":  blocked,
		"observed_at": time.Now().UTC(),
	})
}

func (s *Server) getPrinter(w http.ResponseWriter, r *http.Request) {
	p, ok := s.mgr.Get(r.PathValue("printer_id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "printer_not_found", "unknown printer "+r.PathValue("printer_id"))
		return
	}
	writeJSON(w, http.StatusOK, p.View())
}

func (s *Server) updatePrinter(w http.ResponseWriter, r *http.Request) {
	printerID := r.PathValue("printer_id")
	var patch fleet.MetadataPatch
	if err := decodeJSON(r, &patch); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	p, err := s.mgr.Registry().UpdateMetadata(printerID, patch)
	if err != nil {
		writeErr(w, http.StatusNotFound, "printer_not_found", err.Error())
		return
	}
	_ = s.mgr.Sync(r.Context())
	live, ok := s.mgr.Get(printerID)
	if ok && live != nil {
		writeJSON(w, http.StatusOK, live.View())
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) getPrinterStatus(w http.ResponseWriter, r *http.Request) {
	p, ok := s.mgr.Get(r.PathValue("printer_id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "printer_not_found", "unknown printer "+r.PathValue("printer_id"))
		return
	}
	v := p.View()
	writeJSON(w, http.StatusOK, map[string]any{
		"printer_id":  v.PrinterID,
		"status":      v.Status,
		"usable":      v.Usable,
		"queue_depth": v.QueueDepth,
	})
}

func (s *Server) listPrinterJobs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("printer_id")
	if _, ok := s.mgr.Get(id); !ok {
		writeErr(w, http.StatusNotFound, "printer_not_found", "unknown printer "+id)
		return
	}
	limit := clampLimit(intParam(r, "limit", 20), 20, 500)
	jobs, err := s.jobs.List(r.Context(), store.Filter{
		ClientID: ClientFrom(r.Context()).ID, PrinterID: id,
		Limit: limit,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": jobs, "count": len(jobs)})
}

// Raw submissions and test labels carry the same options in the query.
func rasterQuery(r *http.Request) (*rasteropts.Options, error) {
	q := r.URL.Query()
	var opts rasteropts.Options
	for _, key := range []string{"supersampling", "threshold", "hinting"} {
		values, ok := q[key]
		if !ok {
			continue
		}
		if len(values) != 1 {
			return nil, fmt.Errorf("supply %s once", key)
		}
		if key == "hinting" {
			opts.Hinting = &values[0]
			continue
		}
		v, err := strconv.Atoi(values[0])
		if err != nil {
			return nil, fmt.Errorf("%s must be an integer", key)
		}
		if key == "supersampling" {
			opts.Supersampling = &v
		} else {
			opts.Threshold = &v
		}
	}
	if opts == (rasteropts.Options{}) {
		return nil, nil
	}
	return &opts, nil
}

func (s *Server) testPrint(w http.ResponseWriter, r *http.Request) {
	p, ok := s.mgr.Get(r.PathValue("printer_id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "printer_not_found", "unknown printer "+r.PathValue("printer_id"))
		return
	}
	mode, ids := r.URL.Query().Get("font_mode"), r.URL.Query()["font_id"]
	raster := mode == "rasterize"
	spec := p.Spec()
	zpl := spec.Kind == printer.KindLabel && slices.Contains(spec.Formats, printer.FormatZPL)
	validNative := (mode == "" || mode == "native") && len(ids) == 0
	validRaster := raster && zpl && len(ids) >= 1 && len(ids) <= 2
	if !validNative && !validRaster {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "use native or rasterize with one or two font_id values on a ZPL printer")
		return
	}
	override, err := rasterQuery(r)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	settings, err := s.jobs.RasterSettings(mode, override)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	external := r.URL.Query().Get("external_id")
	if external == "" {
		external = fmt.Sprintf("test-%s-%d", p.ID(), time.Now().Unix())
	}
	req := job.SubmitRequest{ClientID: ClientFrom(r.Context()).ID, PrinterID: p.ID(),
		ExternalID: external, BizRef: "test", Priority: "high"}
	var page map[string]any
	switch p.Spec().Kind {
	case printer.KindReceipt:
		data, cols := testReceiptESCPOS(p.Spec().Name, p.ID(), p.Spec().MediaWidthMM, time.Now())
		req.Payload, req.Format = data, string(printer.FormatESCPOS)
		page = map[string]any{"kind": "receipt", "columns": cols}
	case printer.KindLabel:
		formats := p.Spec().Formats
		if slices.Contains(formats, printer.FormatEPL) && !slices.Contains(formats, printer.FormatZPL) {
			req.Format = string(printer.FormatEPL)
			req.Payload = testLabelEPL(time.Now())
			page = map[string]any{"kind": "label", "language": "epl"}
			break
		}
		geo := testLabelSize(r.Context(), p)
		cjk := testLabelFont(r.Context(), p)
		samples, err := s.testFontSamples(ids, geo, settings)
		if err != nil {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
			return
		}
		req.ZPL = testLabelZPL(p.Spec().Name, p.ID(), geo, cjk, time.Now(), samples...)
		if req.ZPL == "" {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "insufficient space for raster samples below barcode")
			return
		}
		page = map[string]any{"kind": "label", "language": "zpl", "width_mm": geo.WidthMM, "height_mm": geo.HeightMM,
			"dpi": printer.DPIFromDPMM(geo.DPMM), "size_source": geo.Source,
			"cjk_font": cjk.Font, "cjk_note": cjk.Note}
		if raster {
			page["font_mode"] = mode
			page["font_ids"] = ids
			page["rasterize"] = settings
		}
	case printer.KindDocument:
		// An inkjet that takes only ESC/P-R gets the PDF page, rendered for it by the
		// converter (which needs poppler on the server).
		inkjet := slices.Contains(p.Spec().Formats, printer.FormatESCPR)
		if !slices.Contains(p.Spec().Formats, printer.FormatPDF) && !inkjet {
			if !slices.Contains(p.Spec().Formats, printer.FormatPCL) {
				writeErr(w, http.StatusConflict, "not_supported_by_printer",
					fmt.Sprintf("the test page is PDF or PCL and this printer takes %v", p.Spec().Formats))
				return
			}
			req.Payload, req.Format = testPagePCL(p.Spec().Name, p.ID(), time.Now()), string(printer.FormatPCL)
			page = map[string]any{"kind": "document", "paper": "A4", "language": "pcl"}
			break
		}
		var formats []string
		for _, f := range p.Spec().Formats {
			formats = append(formats, string(f))
		}
		data, err := testPagePDF(p.Spec().Name, p.ID(), formats, time.Now())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		req.Payload, req.Format = data, string(printer.FormatPDF)
		page = map[string]any{"kind": "document", "paper": "A4"}
	default:
		writeErr(w, http.StatusConflict, "not_supported_by_printer",
			fmt.Sprintf("no test page for %s printers yet", p.Spec().Kind))
		return
	}
	j, replayed, err := s.jobs.Submit(r.Context(), req)
	if err != nil {
		s.writeJobErr(w, err)
		return
	}
	if !replayed {
		s.recordPrintJobs(r, 1)
	}
	out := jobAccepted(j, replayed)
	out["label"] = page // kept as "label" for clients written against label printers
	writeJSON(w, http.StatusAccepted, out)
}

func (s *Server) identify(w http.ResponseWriter, r *http.Request) {
	p, ok := s.mgr.Get(r.PathValue("printer_id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "printer_not_found", "unknown printer "+r.PathValue("printer_id"))
		return
	}
	ctx, cancel := contextWithTimeout(r, 5*time.Second)
	defer cancel()
	info, err := p.Identify(ctx)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"printer_id": p.ID(), "info": info, "error": err.Error()})
		return
	}

	// Update printer metadata with ~HI hardware-verified resolution and CJK font
	patch := fleet.MetadataPatch{}
	if dpiStr, ok := info["dpi"]; ok {
		if dpiVal, err := strconv.Atoi(dpiStr); err == nil && dpiVal > 0 {
			dpiHI := true
			resSrc := "hi"
			patch.DPI = &dpiVal
			patch.DPIResolvedFromHI = &dpiHI
			patch.ResolutionSource = &resSrc
			if dpmmStr, ok := info["dpmm"]; ok {
				if dpmmVal, err := strconv.ParseFloat(dpmmStr, 64); err == nil && dpmmVal > 0 {
					patch.DPMM = &dpmmVal
				}
			}
		}
	}
	if font, ok := info["cjk_font"]; ok && font != "" {
		fontHI := true
		fontSrc := "hi"
		cjkSupp := true
		patch.CJKFont = &font
		patch.CJKSupported = &cjkSupp
		patch.FontResolvedFromHI = &fontHI
		patch.FontSource = &fontSrc
	}
	if patch.DPI != nil || patch.CJKFont != nil {
		_, _ = s.mgr.Registry().UpdateMetadata(p.ID(), patch)
		_ = s.mgr.Sync(r.Context())
	}

	writeJSON(w, http.StatusOK, map[string]any{"printer_id": p.ID(), "info": info})
}

func (s *Server) probeAll(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := contextWithTimeout(r, 15*time.Second)
	defer cancel()
	s.mgr.ProbeAll(ctx)
	writeJSON(w, http.StatusOK, map[string]any{"probed": s.mgr.Len(), "at": time.Now().UTC()})
}

// ------------------------------------------------------------------- jobs

type submitBody struct {
	FontMode      string              `json:"font_mode"`
	Rasterize     *rasteropts.Options `json:"rasterize"`
	PrinterID     string              `json:"printer_id"`
	ExternalID    string              `json:"external_id"`
	ZPL           string              `json:"zpl"`
	PayloadBase64 string              `json:"payload_base64"`
	Format        string              `json:"format"` // zpl (default), escpos, pdf, png, …
	Copies        int                 `json:"copies"`
	PageCopies    []int               `json:"page_copies"`
	Priority      string              `json:"priority"`
	BizRef        string              `json:"biz_ref"`
	Meta          map[string]string   `json:"meta"`
}

func (s *Server) submitJob(w http.ResponseWriter, r *http.Request) {
	var b submitBody
	if err := decodeJSON(r, &b); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	s.dispatch(w, r, job.SubmitRequest{
		ClientID:       ClientFrom(r.Context()).ID,
		PrinterID:      b.PrinterID,
		ExternalID:     b.ExternalID,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		ZPL:            b.ZPL,
		PayloadBase64:  b.PayloadBase64,
		FontMode:       b.FontMode,
		Rasterize:      b.Rasterize,
		Format:         b.Format,
		Copies:         b.Copies,
		PageCopies:     b.PageCopies,
		Priority:       b.Priority,
		BizRef:         b.BizRef,
		Meta:           b.Meta,
		RequestID:      RequestIDFrom(r.Context()),
	})
}

// submitRawJob takes the document as the request body, to avoid base64 for large
// payloads. The format comes from ?format=, else from the Content-Type (application/pdf,
// image/png, image/jpeg); octet-stream and text/plain without ?format= mean ZPL.
func (s *Server) submitRawJob(w http.ResponseWriter, r *http.Request) {
	format := r.URL.Query().Get("format")
	ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	switch ct = strings.TrimSpace(strings.ToLower(ct)); ct {
	case "", "application/octet-stream", "text/plain":
	default:
		f, ok := printer.ParseFormat(ct)
		if !ok {
			writeErr(w, http.StatusUnsupportedMediaType, "invalid_request",
				"expected application/octet-stream (with ?format=), text/plain, application/pdf, image/png or image/jpeg")
			return
		}
		if format == "" {
			format = string(f)
		}
	}
	var rdr io.Reader = r.Body
	if s.maxPayload > 0 {
		rdr = io.LimitReader(r.Body, s.maxPayload+1)
	}
	body, err := io.ReadAll(rdr)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid_request", "cannot read body: "+err.Error())
		return
	}
	if s.maxPayload > 0 && int64(len(body)) > s.maxPayload {
		writeErr(w, http.StatusUnprocessableEntity, "payload_too_large",
			fmt.Sprintf("payload exceeds %d bytes", s.maxPayload))
		return
	}
	override, err := rasterQuery(r)
	if err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	q := r.URL.Query()
	s.dispatch(w, r, job.SubmitRequest{
		ClientID:       ClientFrom(r.Context()).ID,
		PrinterID:      q.Get("printer_id"),
		ExternalID:     q.Get("external_id"),
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		ZPL:            string(body),
		FontMode:       q.Get("font_mode"),
		Rasterize:      override,
		Format:         format,
		Copies:         intParam(r, "copies", 1),
		Priority:       q.Get("priority"),
		BizRef:         q.Get("biz_ref"),
		RequestID:      RequestIDFrom(r.Context()),
	})
}

func (s *Server) submitBatch(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Items []submitBody `json:"items"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	if len(body.Items) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "items must not be empty")
		return
	}
	if len(body.Items) > s.maxBatch {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request",
			fmt.Sprintf("batch is larger than %d items", s.maxBatch))
		return
	}
	// Per-item independent outcome: one bad label must not sink the batch.
	results := make([]any, 0, len(body.Items))
	accepted := 0
	var created int64
	for i, it := range body.Items {
		j, replayed, err := s.jobs.Submit(r.Context(), job.SubmitRequest{
			ClientID:       ClientFrom(r.Context()).ID,
			PrinterID:      it.PrinterID,
			ExternalID:     it.ExternalID,
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
			ZPL:            it.ZPL,
			PayloadBase64:  it.PayloadBase64,
			FontMode:       it.FontMode,
			Rasterize:      it.Rasterize,
			Format:         it.Format,
			Copies:         it.Copies,
			PageCopies:     it.PageCopies,
			Priority:       it.Priority,
			BizRef:         it.BizRef,
			Meta:           it.Meta,
			RequestID:      RequestIDFrom(r.Context()),
		})
		switch {
		case err != nil:
			results = append(results, map[string]any{"index": i, "accepted": false, "error": errString(err)})
		default:
			accepted++
			if !replayed {
				created++
			}
			results = append(results, map[string]any{
				"index": i, "accepted": true, "replayed": replayed,
				"job_id": j.ID, "state": j.State, "printer_id": j.PrinterID,
			})
		}
	}
	s.recordPrintJobs(r, created)
	status := http.StatusOK
	if accepted > 0 {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{
		"accepted": accepted, "rejected": len(body.Items) - accepted, "items": results,
	})
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request, req job.SubmitRequest) {
	j, replayed, err := s.jobs.Submit(r.Context(), req)
	if err != nil {
		s.writeJobErr(w, err)
		return
	}
	status := http.StatusAccepted
	if replayed {
		status = http.StatusOK // nothing new happened; tell the caller clearly
	} else {
		s.recordPrintJobs(r, 1)
	}
	writeJSON(w, status, jobAccepted(j, replayed))
}

func (s *Server) getJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.jobs.Get(r.Context(), ClientFrom(r.Context()).ID, r.PathValue("job_id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "job_not_found", "unknown job "+r.PathValue("job_id"))
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) getJobAttempts(w http.ResponseWriter, r *http.Request) {
	viewer := ClientFrom(r.Context())
	clientID := viewer.ID
	if r.URL.Query().Get("scope") == "visible" && viewer.IsAdmin() {
		clientID = ""
	}
	at, err := s.jobs.Attempts(r.Context(), clientID, r.PathValue("job_id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "job_not_found", "unknown job "+r.PathValue("job_id"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": at, "count": len(at)})
}

func (s *Server) cancelJob(w http.ResponseWriter, r *http.Request) {
	j, err := s.jobs.Cancel(r.Context(), ClientFrom(r.Context()).ID, r.PathValue("job_id"))
	if err != nil {
		if errors.Is(err, job.ErrNotCancellable) {
			writeErr(w, http.StatusConflict, "not_cancellable", err.Error())
			return
		}
		writeErr(w, http.StatusNotFound, "job_not_found", err.Error())
		return
	}
	if j.State == domain.JobCancelPending {
		writeJSON(w, http.StatusAccepted, j)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) resolveJob(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Resolution string `json:"resolution"` // "printed" | "failed"
		Note       string `json:"note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	clientID := ClientFrom(r.Context()).ID
	if ClientFrom(r.Context()).Role == "admin" {
		clientID = "" // admin can resolve any client's job
	}
	j, err := s.jobs.Resolve(r.Context(), clientID, r.PathValue("job_id"), domain.JobState(body.Resolution), body.Note)
	if err != nil {
		if errors.Is(err, job.ErrJobNotFound) || errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "job_not_found", err.Error())
			return
		}
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, j)
}

func (s *Server) listJobs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	viewer := ClientFrom(r.Context())
	f := store.Filter{
		ClientID:     viewer.ID,
		MetadataOnly: true,
		PrinterID:    q.Get("printer_id"),
		State:        q.Get("state"),
		ExternalID:   q.Get("external_id"),
		Limit:        clampLimit(intParam(r, "limit", 50), 50, 500),
	}
	// The operator panel opts into a paged history. Ordinary /jobs
	// requests, even from an admin key, keep their client scope.
	scope := q.Get("scope")
	if scope != "" && scope != "visible" {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "unknown job scope")
		return
	}
	paged := scope == "visible"
	if paged {
		if q.Get("ids") != "" {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "ordered ids cannot be paged")
			return
		}
		if viewer.IsAdmin() {
			f.ClientID = q.Get("client_id")
		} else if cid := q.Get("client_id"); cid != "" && cid != viewer.ID {
			writeErr(w, http.StatusForbidden, "forbidden", "cannot view another client's jobs")
			return
		}
		f.Limit = min(f.Limit, 100) + 1
		f.BeforeID = q.Get("before")
		f.Search = strings.TrimSpace(q.Get("q"))
	}
	if idsStr := q.Get("ids"); idsStr != "" {
		f.IDs = splitCSV(idsStr)
		if f.Limit < len(f.IDs) {
			f.Limit = len(f.IDs)
		}
	}
	var err error
	if f.From, err = timeParam(q.Get("from")); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "invalid from timestamp: "+err.Error())
		return
	}
	if f.To, err = timeParam(q.Get("to")); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_request", "invalid to timestamp: "+err.Error())
		return
	}
	items, err := s.jobs.List(r.Context(), f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	res := map[string]any{}
	if paged {
		res["viewer_client_id"] = viewer.ID
		if len(items) == f.Limit {
			items = items[:len(items)-1]
			res["next_before"] = items[len(items)-1].ID
		}
		if viewer.IsAdmin() {
			clients, err := s.jobs.Store().JobClients(r.Context())
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
				return
			}
			res["client_ids"] = clients
		}
	}
	res["items"], res["count"] = items, len(items)
	if len(f.IDs) > 0 {
		summary := map[string]int{
			"queued": 0, "sending": 0, "printed": 0, "spooled": 0, "sent_unknown": 0, "failed": 0, "cancelled": 0,
		}
		for _, j := range items {
			summary[string(j.State)]++
		}
		res["summary"] = summary
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) bulkJobStatus(w http.ResponseWriter, r *http.Request) {
	var ids []string
	if r.Method == http.MethodPost {
		var body struct {
			IDs []string `json:"ids"`
		}
		if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_request", err.Error())
			return
		} else if err == nil && len(body.IDs) > 0 {
			ids = body.IDs
		}
	}
	if len(ids) == 0 {
		ids = splitCSV(r.URL.Query().Get("ids"))
	}
	limit := len(ids)
	if limit < 100 {
		limit = 100
	}
	f := store.Filter{
		ClientID: ClientFrom(r.Context()).ID,
		IDs:      ids,
		Limit:    limit,
	}
	items, err := s.jobs.List(r.Context(), f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	summary := map[string]int{
		"queued": 0, "sending": 0, "printed": 0, "spooled": 0, "sent_unknown": 0, "failed": 0, "cancelled": 0,
	}
	for _, j := range items {
		summary[string(j.State)]++
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"items":   items,
		"count":   len(items),
		"summary": summary,
	})
}

// ----------------------------------------------------------------- events

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "internal_error", "streaming unsupported")
		return
	}
	q := r.URL.Query()
	topics := map[string]bool{}
	for _, t := range splitCSV(q.Get("topics")) {
		topics[t] = true
	}
	if len(topics) == 0 {
		topics["printer.status"] = true
		topics["job.state"] = true
	}
	printerFilter := map[string]bool{}
	for _, id := range splitCSV(q.Get("printer_ids")) {
		printerFilter[id] = true
	}

	ch, cancel := s.bus.Subscribe(64)
	defer cancel()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "event: ready\ndata: {\"at\":%q}\n\n", time.Now().UTC().Format(time.RFC3339))
	flusher.Flush()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.streamsDone:
			return
		case <-keepalive.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if !topics[ev.Topic] {
				continue
			}
			m, _ := ev.Data.(map[string]any)
			if cl := ClientFrom(r.Context()); !cl.IsAdmin() {
				if cid, _ := m["client_id"].(string); cid != "" && cid != cl.ID {
					continue
				}
			}
			if len(printerFilter) > 0 {
				if pid, _ := m["printer_id"].(string); !printerFilter[pid] {
					continue
				}
			}
			payload, err := json.Marshal(ev.Data)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Topic, payload)
			flusher.Flush()
		}
	}
}

// ------------------------------------------------------------------- ops

func (s *Server) healthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ok",
		"version":  s.serverVersion(),
		"uptime_s": int(time.Since(s.startedAt).Seconds()),
	})
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	if err := s.jobs.Store().Ping(r.Context()); err != nil {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "store unreachable: "+err.Error())
		return
	}
	if s.mgr.Len() == 0 {
		writeErr(w, http.StatusServiceUnavailable, "not_ready", "no printers configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":   "ready",
		"version":  s.serverVersion(),
		"printers": s.mgr.Len(),
	})
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	s.met.Set("cps_build_info", 1, "version", s.serverVersion(), "go", runtime.Version())
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	s.met.Set("cps_go_goroutines", float64(runtime.NumGoroutine()))
	s.met.Set("cps_go_mem_alloc_bytes", float64(ms.Alloc))

	for _, v := range s.mgr.List(fleet.Filter{}) {
		age := 0.0
		if !v.Status.ObservedAt.IsZero() {
			age = time.Since(v.Status.ObservedAt).Seconds()
		}
		s.met.Set("cps_printer_usable", boolGauge(v.Usable), "printer_id", v.PrinterID)
		s.met.Set("cps_queue_depth", float64(v.QueueDepth), "printer_id", v.PrinterID)
		s.met.Set("cps_printer_status_age_seconds", age, "printer_id", v.PrinterID)
	}
	if s.agents != nil {
		agents := s.agents.List()
		s.met.Set("cps_agents_total", float64(len(agents)))
		s.met.Set("cps_agents_healthy", float64(s.agents.Healthy(60*time.Second)))
		for _, ag := range agents {
			age := 0.0
			if !ag.LastSeen.IsZero() {
				age = time.Since(ag.LastSeen).Seconds()
			}
			s.met.Set("cps_agent_heartbeat_age_seconds", age, "agent_id", ag.ID)
		}
	}
	if st, err := s.jobs.Store().Stats(r.Context()); err == nil {
		s.met.Set("cps_store_size_bytes", float64(st.SizeBytes))
		s.met.Set("cps_store_jobs_total", float64(st.JobsTotal))
		s.met.Set("cps_store_attempts_total", float64(st.AttemptsTotal))
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = io.WriteString(w, s.met.Render())
}

func (s *Server) refreshGauges(items []domain.Printer) {
	for _, p := range items {
		s.met.Set("cps_queue_depth", float64(p.QueueDepth), "printer_id", p.PrinterID)
		s.met.Set("cps_printer_usable", boolGauge(p.Usable), "printer_id", p.PrinterID)
	}
}

// ----------------------------------------------------------------- helpers

func jobAccepted(j *domain.Job, replayed bool) map[string]any {
	out := map[string]any{
		"job_id":      j.ID,
		"state":       j.State,
		"printer_id":  j.PrinterID,
		"external_id": j.ExternalID,
		"replayed":    replayed,
		"links":       map[string]string{"self": "/api/v1/jobs/" + j.ID},
	}
	if j.WindowsSpooler {
		out["windows_spooler"] = true
		if j.SpoolerJobID != 0 {
			out["spooler_job_id"] = j.SpoolerJobID
			if j.SpoolerStatus != "" {
				out["spooler_status"] = j.SpoolerStatus
				out["spooler_updated_at"] = j.SpoolerUpdatedAt
			}
		}
		if j.SubmissionUncertain {
			out["submission_uncertain"] = true
		}
	}
	return out
}

func (s *Server) writeJobErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, job.ErrPrinterNotFound):
		writeErr(w, http.StatusNotFound, "printer_not_found", err.Error(), nil)
	case errors.Is(err, job.ErrPrinterDisabled):
		writeErr(w, http.StatusConflict, "printer_disabled", err.Error(), nil)
	case errors.Is(err, job.ErrPrinterNotUsable):
		writeErr(w, http.StatusConflict, "printer_not_usable", err.Error(), nil)
	case errors.Is(err, job.ErrQueueFull):
		// Caller may retry later or fail over: this is backpressure, not a bad request.
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusServiceUnavailable, "queue_full", err.Error(), nil)
	case errors.Is(err, store.ErrConflict):
		writeErr(w, http.StatusConflict, "idempotency_conflict", err.Error(), nil)
	case errors.Is(err, job.ErrInvalidRequest):
		reason := jobInvalidReason(err)
		details := map[string]any{"reason": reason}
		if errors.Is(err, job.ErrPayloadTooLarge) {
			if s.maxPayload > 0 {
				details["max_payload_bytes"] = s.maxPayload
			}
		}
		writeErrReason(w, http.StatusUnprocessableEntity, "invalid_request", reason, err.Error(), details)
	default:
		writeErr(w, http.StatusInternalServerError, "internal_error", err.Error(), nil)
	}
}

func jobInvalidReason(err error) string {
	switch {
	case errors.Is(err, job.ErrPayloadTooLarge):
		return "payload_too_large"
	case errors.Is(err, job.ErrPayloadEmpty):
		return "payload_empty"
	case errors.Is(err, job.ErrMissingPayload):
		return "missing_payload"
	case errors.Is(err, job.ErrDuplicatePayload):
		return "duplicate_payload"
	case errors.Is(err, job.ErrInvalidBase64):
		return "invalid_base64"
	case errors.Is(err, job.ErrMissingPrinterID):
		return "missing_printer_id"
	case errors.Is(err, job.ErrMissingExternalID):
		return "missing_external_id"
	case errors.Is(err, job.ErrInvalidCopies):
		return "invalid_copies"
	case errors.Is(err, job.ErrInvalidPageCopies):
		return "invalid_page_copies"
	case errors.Is(err, job.ErrInvalidPriority):
		return "invalid_priority"
	case errors.Is(err, job.ErrFontMode):
		return "invalid_font_mode"
	case errors.Is(err, job.ErrRasterize):
		return "rasterization_failed"
	case errors.Is(err, job.ErrInvalidFormat):
		return "invalid_format"
	case errors.Is(err, job.ErrFormatUnsupported):
		return "format_not_supported"
	case errors.Is(err, job.ErrCopiesConflict):
		return "copies_conflict"
	case errors.Is(err, job.ErrCopiesUnreadable):
		return "copies_not_applicable"
	case errors.Is(err, job.ErrUnreadable):
		return "document_unreadable"
	case errors.Is(err, job.ErrPDFToolsMissing):
		return "pdf_conversion_unavailable"
	default:
		return "invalid_request"
	}
}

type errBody struct {
	Error struct {
		Code    string         `json:"code"`
		Reason  string         `json:"reason,omitempty"`
		Message string         `json:"message"`
		Details map[string]any `json:"details,omitempty"`
	} `json:"error"`
}

func writeErr(w http.ResponseWriter, status int, code, msg string, details ...map[string]any) {
	writeErrReason(w, status, code, "", msg, details...)
}

func writeErrReason(w http.ResponseWriter, status int, code, reason, msg string, details ...map[string]any) {
	var b errBody
	b.Error.Code = code
	b.Error.Reason = reason
	b.Error.Message = msg
	if len(details) > 0 {
		b.Error.Details = details[0]
	}
	writeJSON(w, status, b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func decodeJSON(r *http.Request, dst any) error {
	// Allow large payloads (e.g. CJK TrueType font files in base64 / inline) up to 128 MB.
	dec := json.NewDecoder(io.LimitReader(r.Body, 128<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid JSON body: %w", err)
	}
	return nil
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func intParam(r *http.Request, name string, def int) int {
	if v := r.URL.Query().Get(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func clampLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if max > 0 && n > max {
		return max
	}
	return n
}

func timeParam(s string) (*time.Time, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("bad timestamp %q, want RFC3339", s)
	}
	return &t, nil
}

func boolGauge(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func errString(err error) string { return err.Error() }

func itoa(i int) string { return strconv.Itoa(i) }
