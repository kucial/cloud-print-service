package httpapi

import (
	"net/http"
	"runtime"
	"time"

	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/fleet"
	"github.com/kucial/cloud-print-service/server/internal/store"
)

// debugSummary returns a redacted, read-only operational snapshot for production
// troubleshooting and bug reports. It never includes tokens, API keys, or job payloads.
func (s *Server) debugSummary(w http.ResponseWriter, r *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	printers := s.mgr.List(fleet.Filter{})
	usable := 0
	type printerBrief struct {
		PrinterID    string        `json:"printer_id"`
		Name         string        `json:"name,omitempty"`
		Site         string        `json:"site,omitempty"`
		Model        string        `json:"model,omitempty"`
		Driver       string        `json:"driver"`
		Kind         string        `json:"kind"`
		Enabled      bool          `json:"enabled"`
		Usable       bool          `json:"usable"`
		QueueDepth   int           `json:"queue_depth"`
		DeviceID1284 string        `json:"device_id_1284,omitempty"`
		Formats      any           `json:"formats,omitempty"`
		Capabilities []string      `json:"capabilities,omitempty"`
		Status       domain.Status `json:"status"`
	}
	pList := make([]printerBrief, 0, len(printers))
	for _, p := range printers {
		if p.Usable {
			usable++
		}
		pList = append(pList, printerBrief{
			PrinterID:    p.PrinterID,
			Name:         p.Name,
			Site:         p.Site,
			Model:        p.Model,
			Driver:       p.Driver,
			Kind:         string(p.Kind),
			Enabled:      p.Enabled,
			Usable:       p.Usable,
			QueueDepth:   p.QueueDepth,
			DeviceID1284: p.DeviceID1284,
			Formats:      p.Formats,
			Capabilities: p.Capabilities,
			Status:       p.Status,
		})
	}

	type issueJob struct {
		ID           string            `json:"id"`
		ClientID     string            `json:"client_id"`
		PrinterID    string            `json:"printer_id"`
		ExternalID   string            `json:"external_id,omitempty"`
		State        domain.JobState   `json:"state"`
		Format       string            `json:"format,omitempty"`
		SourceFormat string            `json:"source_format,omitempty"`
		Bytes        int               `json:"bytes"`
		Attempts     int               `json:"attempts"`
		PartialWrite bool              `json:"partial_write,omitempty"`
		LastError    string            `json:"last_error,omitempty"`
		StateDetail  string            `json:"state_detail,omitempty"`
		RequestID    string            `json:"request_id,omitempty"`
		QueuedAt     time.Time         `json:"queued_at"`
		FinishedAt   *time.Time        `json:"finished_at,omitempty"`
		Meta         map[string]string `json:"meta,omitempty"`
	}
	issues := []issueJob{}
	for _, st := range []domain.JobState{domain.JobSentUnknown, domain.JobFailed} {
		jobs, err := s.jobs.Store().ListJobs(r.Context(), store.Filter{
			State: string(st),
			Limit: 10,
		})
		if err != nil {
			continue
		}
		for _, j := range jobs {
			issues = append(issues, issueJob{
				ID:           j.ID,
				ClientID:     j.ClientID,
				PrinterID:    j.PrinterID,
				ExternalID:   j.ExternalID,
				State:        j.State,
				Format:       string(j.Format),
				SourceFormat: string(j.SourceFormat),
				Bytes:        j.Bytes,
				Attempts:     j.Attempts,
				PartialWrite: j.PartialWrite,
				LastError:    j.LastError,
				StateDetail:  j.StateDetail,
				RequestID:    j.Meta["request_id"],
				QueuedAt:     j.QueuedAt,
				FinishedAt:   j.FinishedAt,
				Meta:         j.Meta,
			})
		}
	}

	storeStats, _ := s.jobs.Store().Stats(r.Context())

	out := map[string]any{
		"generated_at": time.Now().UTC(),
		"version":      s.serverVersion(),
		"go_version":   runtime.Version(),
		"os":           runtime.GOOS,
		"arch":         runtime.GOARCH,
		"uptime_s":     int(time.Since(s.startedAt).Seconds()),
		"runtime": map[string]any{
			"goroutines":  runtime.NumGoroutine(),
			"alloc_bytes": ms.Alloc,
			"sys_bytes":   ms.Sys,
			"num_gc":      ms.NumGC,
		},
		"store": storeStats,
		"fleet": map[string]any{
			"total":    len(pList),
			"usable":   usable,
			"printers": pList,
		},
		"recent_issues": issues,
	}
	if s.agents != nil {
		agents := s.agents.List()
		out["agents"] = map[string]any{
			"total":   len(agents),
			"healthy": s.agents.Healthy(60 * time.Second),
			"items":   agents,
		}
	}
	if r.URL.Query().Get("include_metrics") == "1" {
		out["metrics"] = s.met.Render()
	}
	writeJSON(w, http.StatusOK, out)
}
