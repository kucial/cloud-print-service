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
	samples, err := s.testFontSamples([]string{"arial", "tahoma"}, g)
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
	fonts := sampleFonts(t)
	s, svc, _ := queueHarnessConfig(t, job.Config{Rasterize: fonts.Rasterize, MaxPayloadSize: 16384, QueueTTL: time.Minute})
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
	resp, out := do(t, ts, "POST", testURL+"arial&font_id=tahoma", opsKey, "")
	if resp.StatusCode != 202 {
		t.Fatal(out)
	}
	testJob, err := svc.Get(t.Context(), "ops", out["job_id"].(string))
	if err != nil || strings.Count(testJob.Payload, "^GFA,") != 2 || !strings.Contains(testJob.Payload, "X+0  Y+0") {
		t.Fatal(err, "alignment samples or offset missing")
	}

	const zpl = "^XA^FO60,50^A@N,24,24,E:ARIAL.TTF^FDChina,USA.123^FS^XZ"
	const body = `{"printer_id":"z","copies":2,"external_id":"test-raster","font_mode":"rasterize","zpl":"` + zpl + `"}`
	resp, out = do(t, ts, "POST", "/api/v1/jobs", erpKey, body)
	if resp.StatusCode != 202 {
		t.Fatal(out)
	}
	j, err := svc.Get(t.Context(), "erp", out["job_id"].(string))
	if err != nil || !strings.Contains(j.Payload, "^FO60,50^GFA,") || !strings.Contains(j.Payload, "^PQ2") || strings.Contains(j.Payload, "ARIAL") {
		t.Fatal(err, "wrong job payload")
	}
	if _, replay := do(t, ts, "POST", "/api/v1/jobs", erpKey, body); replay["job_id"] != out["job_id"] {
		t.Fatal(replay)
	}
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, strings.Replace(body, "rasterize", "native", 1)); resp.StatusCode != 409 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, strings.Replace(body, "24,24", "240,240", 1)); resp.StatusCode != 409 {
		t.Fatal(resp.StatusCode)
	}
	if resp, _ := do(t, ts, "POST", "/api/v1/jobs", erpKey, strings.NewReplacer("24,24", "240,240", "test-raster", "large").Replace(body)); resp.StatusCode != 422 {
		t.Fatal(resp.StatusCode)
	}

	// Raw requests and individual batch items share the job transformation.
	rawReq := httptest.NewRequest("POST", "/api/v1/jobs/raw?printer_id=z&external_id=raw&font_mode=rasterize", strings.NewReader(zpl))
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
	if err != nil || !strings.Contains(rawJob.Payload, "^GFA,") {
		t.Fatal("raw job not rasterized", err)
	}
	batch := `{"items":[` + strings.Replace(body, "test-raster", "batch-a", 1) + `,{"printer_id":"z","external_id":"batch-b","zpl":"` + zpl + `"}]}`
	resp, out = do(t, ts, "POST", "/api/v1/jobs/batch", erpKey, batch)
	if resp.StatusCode != 202 || out["accepted"] != float64(2) {
		t.Fatal(out)
	}
	for i, item := range out["items"].([]any) {
		job, err := svc.Get(t.Context(), "erp", item.(map[string]any)["job_id"].(string))
		if err != nil || (i == 0 && job.Payload != j.Payload) || (i == 1 && job.Payload != zpl) {
			t.Fatal("batch item mode mismatch", i, err)
		}
	}

	// Preview uses the same dots, before printer offsets and quantities.
	preview := httptest.NewRecorder()
	r := httptest.NewRequest("POST", "/api/v1/preview", strings.NewReader(`{"zpl":"`+zpl+`","font_mode":"rasterize"}`))
	r.Header.Set("Authorization", "Bearer "+erpKey)
	s.Handler().ServeHTTP(preview, r)
	raw, err := fonts.Rasterize(t.Context(), zpl)
	if err != nil {
		t.Fatal(err)
	}
	expected, err := render.NewZebrash().Render(t.Context(), raw, render.Options{})
	if err != nil || preview.Code != 200 || !bytes.Equal(preview.Body.Bytes(), expected.Data) {
		t.Fatalf("preview mismatch: %d %v", preview.Code, err)
	}
}
