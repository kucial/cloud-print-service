package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/render"
	"github.com/kucial/cloud-print-service/pkg/render/rasteropts"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"golang.org/x/image/font/gofont/gobold"
	"golang.org/x/image/font/gofont/goregular"
)

// CI uses redistributable test faces. Set CPS_RASTER_FONT_DIR to verify the
// actual site fonts locally, without distributing them with the server.
func sampleFonts(t *testing.T) *render.FontLibrary {
	t.Helper()
	var lib *render.FontLibrary
	var err error
	if dir := os.Getenv("CPS_RASTER_FONT_DIR"); dir != "" {
		lib, err = render.NewFontLibrary([]render.FontSpec{
			{ID: "arial", Label: "Arial", Path: filepath.Join(dir, "Arial.ttf"), PrinterNames: []string{"E:ARIAL.TTF"}},
			{ID: "tahoma", Label: "Tahoma", Path: filepath.Join(dir, "Tahoma.ttf"), PrinterNames: []string{"E:TAHOMA.TTF"}},
		}, "")
	} else {
		lib, err = render.NewFontLibraryFromBytes([]render.InMemoryFont{
			{ID: "arial", Label: "Arial", Data: goregular.TTF, PrinterNames: []string{"E:ARIAL.TTF"}},
			{ID: "tahoma", Label: "Tahoma", Data: gobold.TTF, PrinterNames: []string{"E:TAHOMA.TTF"}},
		}, "")
	}
	if err != nil {
		t.Fatal(err)
	}
	return lib
}

func TestRasterAlignment(t *testing.T) {
	s := &Server{fonts: sampleFonts(t)}

	g := testLabelGeometry{WidthMM: 64, HeightMM: 47, DPMM: 300 / 25.4, Source: "declared"}
	samples, err := s.testFontSamples([]string{"arial", "tahoma"}, g, rasteropts.Settings{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 3, 51, 20, 0, time.UTC)
	zpl := testLabelZPL("ZDesigner 105SL 300DPI", "win-usb-19J152400112", g, testLabelCJK{}, now, samples...)
	if strings.Count(zpl, "^GFA,") != 2 || !strings.Contains(zpl, "^FDArial^FS") || !strings.Contains(zpl, "^FDTahoma^FS") || strings.Contains(zpl, "Built-in fonts") {
		t.Fatal("expected only custom samples")
	}
	img, err := render.NewZebrash().Render(t.Context(), zpl, render.Options{WidthMM: 756.0 / 12, HeightMM: 555.0 / 12, DPMM: 12})
	if err != nil {
		t.Fatal(err)
	}
	if dir := os.Getenv("CPS_RASTER_PREVIEW_DIR"); dir != "" {
		if err := os.WriteFile(filepath.Join(dir, "cps-arial-tahoma-x0.png"), img.Data, 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRasterRequests(t *testing.T) {
	for _, hinting := range []string{"full", "truetype"} {
		t.Run(hinting, func(t *testing.T) { testRasterRequests(t, hinting) })
	}
}

func testRasterRequests(t *testing.T, hinting string) {
	fonts := sampleFonts(t)
	defaults := &rasteropts.Options{Supersampling: new(2), Threshold: new(170), Hinting: new(hinting)}
	s, svc, _ := queueHarnessConfig(t, job.Config{RasterDefaults: defaults, Rasterize: fonts.RasterizeWithSettings, MaxPayloadSize: 16384, QueueTTL: time.Minute})
	s.SetFontLibrary(fonts)
	s.SetRenderer(render.WithFonts(render.NewZebrash(), fonts))
	p := mockSpec("z", nil)
	p.MediaWidthMM, p.MediaHeightMM, p.DPMM = 64, 47, 12
	if err := s.mgr.Registry().Upsert(fleet.SourceConfig, "", p); err != nil {
		t.Fatal(err)
	}
	if err := s.mgr.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	if resp, _ := do(t, ts, "GET", "/api/v1/admin/fonts", erpKey, ""); resp.StatusCode != 403 {
		t.Fatal(resp.StatusCode)
	}
	if resp, out := do(t, ts, "GET", "/api/v1/admin/fonts", opsKey, ""); resp.StatusCode != 200 || len(out["items"].([]any)) != 2 {
		t.Fatal(out)
	}
	const testURL = "/api/v1/printers/z/test?font_mode=rasterize&font_id="
	if resp, _ := do(t, ts, "POST", testURL+"unknown", opsKey, ""); resp.StatusCode != 422 {
		t.Fatal(resp.StatusCode)
	}
	resp, out := do(t, ts, "POST", testURL+"arial&font_id=tahoma&threshold=110", opsKey, "")
	if resp.StatusCode != 202 {
		t.Fatal(out)
	}
	testJob, err := svc.Get(t.Context(), "ops", out["job_id"].(string))
	if err != nil || strings.Count(testJob.Payload, "^GFA,") != 2 || !strings.Contains(testJob.Payload, "X+0  Y+0") {
		t.Fatal(err, "alignment samples or offset missing")
	}

	want := rasteropts.Settings{Supersampling: 2, Threshold: 110, Hinting: hinting}
	sample, _, _, err := fonts.FontSampleWithSettings("arial", fontSampleText, 27, want)
	if err != nil || !strings.Contains(testJob.Payload, sample) {
		t.Fatal("alignment label settings", err)
	}

	const zpl = "^XA^FO60,50^A@N,24,24,E:ARIAL.TTF^FDChina,USA.123^FS^FO60,95^A@N,24,24,E:TAHOMA.TTF^FB503,1,0,C^FDCentered^FS^XZ"
	if hinting == "full" {
		// A per-job override must reach the queue even on a metric-only server.
		const override = `{"printer_id":"z","external_id":"tt","font_mode":"rasterize","rasterize":{"hinting":"truetype"},"zpl":"` + zpl + `"}`
		resp, accepted := do(t, ts, "POST", "/api/v1/jobs", erpKey, override)
		if resp.StatusCode != 202 {
			t.Fatal(accepted)
		}
		j, err := svc.Get(t.Context(), "erp", accepted["job_id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		expected, err := fonts.RasterizeWithSettings(t.Context(), zpl, rasteropts.Settings{Supersampling: 2, Threshold: 170, Hinting: "truetype"})
		if err != nil || j.Payload != expected {
			t.Fatal("hinting override mismatch", err)
		}
	}
	const body = `{"printer_id":"z","copies":2,"external_id":"test-raster","rasterize":{"threshold":110},"font_mode":"rasterize","zpl":"` + zpl + `"}`
	resp, out = do(t, ts, "POST", "/api/v1/jobs", erpKey, body)
	if resp.StatusCode != 202 {
		t.Fatal(out)
	}
	j, err := svc.Get(t.Context(), "erp", out["job_id"].(string))
	if err != nil || !strings.Contains(j.Payload, "^FO60,50^GFA,") || !strings.Contains(j.Payload, "^PQ2") ||
		strings.Contains(j.Payload, "ARIAL") || strings.Contains(j.Payload, "^FB") ||
		strings.Count(j.Payload, "^GFA,") != 2 || strings.Contains(j.Payload, "^FO60,95") {
		t.Fatal(err, "wrong job payload")
	}
	if _, replay := do(t, ts, "POST", "/api/v1/jobs", erpKey, body); replay["job_id"] != out["job_id"] {
		t.Fatal(replay)
	}
	for _, invalid := range []string{
		strings.Replace(body, `"font_mode":"rasterize"`, `"font_mode":"native"`, 1),
		strings.Replace(body, "110", "0", 1),
		strings.Replace(body, "110", "256", 1),
		strings.Replace(body, `"threshold":110`, `"supersampling":3`, 1),
		strings.Replace(body, `"threshold":110`, `"hinting":"invalid"`, 1),
	} {
		if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, invalid); resp.StatusCode != 422 {
			t.Fatal(invalid, resp.StatusCode)
		}
	}
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, strings.Replace(body, "110", "111", 1)); resp.StatusCode != 409 {
		t.Fatal("changed raster options", resp.StatusCode)
	}
	noOverride := strings.Replace(body, `"rasterize":{"threshold":110},`, "", 1)
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, strings.Replace(noOverride, "rasterize", "native", 1)); resp.StatusCode != 409 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, strings.Replace(body, "24,24", "240,240", 1)); resp.StatusCode != 409 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, strings.NewReplacer("24,24", "240,240", "test-raster", "large").Replace(body)); resp.StatusCode != 422 {
		t.Fatal(resp.StatusCode)
	}

	overflow := strings.NewReplacer("test-raster", "overflow", "^FB503", "^FB40").Replace(body)
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, overflow); resp.StatusCode != 422 {
		t.Fatal(resp.StatusCode)
	}
	if _, err := svc.Store().GetByExternal(t.Context(), "erp", "overflow"); err == nil {
		t.Fatal("overflow was queued")
	}

	// Raw requests and individual batch items share the job transformation.
	rawReq := httptest.NewRequest("POST", "/api/v1/jobs/raw?printer_id=z&external_id=raw&font_mode=rasterize&threshold=110", strings.NewReader(zpl))
	rawReq.Header.Set("Authorization", "Bearer "+erpKey)
	rawResp := httptest.NewRecorder()
	s.Handler().ServeHTTP(rawResp, rawReq)
	var accepted struct {
		ID string `json:"job_id"`
	}
	if rawResp.Code != 202 || json.Unmarshal(rawResp.Body.Bytes(), &accepted) != nil {
		t.Fatal(rawResp.Body.String())
	}
	rawJob, err := svc.Get(t.Context(), "erp", accepted.ID)
	expectedZPL, renderErr := fonts.RasterizeWithSettings(t.Context(), zpl, want)
	if err != nil || renderErr != nil || rawJob.Payload != expectedZPL || !strings.Contains(j.Payload, strings.TrimSuffix(expectedZPL, "^XZ")) {
		t.Fatal("raw job not rasterized", err)
	}
	defaultBody := strings.Replace(noOverride, "test-raster", "defaults", 1)
	defaultZPL, err := fonts.RasterizeWithSettings(t.Context(), zpl, rasteropts.Settings{Supersampling: 2, Threshold: 170, Hinting: hinting})
	if err != nil || defaultZPL == expectedZPL {
		t.Fatal("expected distinct settings", err)
	}
	batch := `{"items":[` + strings.Replace(body, "test-raster", "batch-a", 1) + `,{"printer_id":"z","external_id":"batch-b","zpl":"` + zpl + `"},` + defaultBody + `]}`
	resp, out = do(t, ts, "POST", "/api/v1/jobs/batch", erpKey, batch)
	if resp.StatusCode != 202 || out["accepted"] != float64(3) {
		t.Fatal(out)
	}
	for i, item := range out["items"].([]any) {
		job, err := svc.Get(t.Context(), "erp", item.(map[string]any)["job_id"].(string))
		if err != nil || (i == 0 && job.Payload != j.Payload) || (i == 1 && job.Payload != zpl) || (i == 2 && !strings.Contains(job.Payload, strings.TrimSuffix(defaultZPL, "^XZ"))) {
			t.Fatal("batch item mode mismatch", i, err)
		}
	}

	// Preview uses the same dots, before printer offsets and quantities.
	for _, query := range []string{"threshold=foo", "supersampling=3", "hinting=bad", "threshold=20&threshold=60"} {
		if resp, _ := do(t, ts, "POST", testURL+"arial&"+query, opsKey, ""); resp.StatusCode != 422 {
			t.Fatal(query, resp.StatusCode)
		}
	}
	for _, tc := range []struct{ path, key, extra, want string }{
		{"/api/v1/preview", erpKey, `,"rasterize":{"threshold":110}`, expectedZPL},
		{"/api/v1/admin/preview", opsKey, "", defaultZPL},
	} {
		preview := httptest.NewRecorder()
		r := httptest.NewRequest("POST", tc.path, strings.NewReader(`{"zpl":"`+zpl+`","font_mode":"rasterize"`+tc.extra+`}`))
		r.Header.Set("Authorization", "Bearer "+tc.key)
		s.Handler().ServeHTTP(preview, r)
		expected, err := render.NewZebrash().Render(t.Context(), tc.want, render.Options{})
		if err != nil || preview.Code != 200 || !bytes.Equal(preview.Body.Bytes(), expected.Data) {
			t.Fatalf("preview mismatch: %d %v", preview.Code, err)
		}
	}
}
