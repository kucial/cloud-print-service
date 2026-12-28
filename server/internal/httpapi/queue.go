package httpapi

import (
	"errors"
	"net/http"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/job"
	"github.com/kucial/cloud-print-service/server/internal/store"
	"github.com/kucial/cloud-print-service/server/internal/token"
)

func (s *Server) queueRoutes(m *http.ServeMux) {
	m.HandleFunc("POST "+agentapi.QueuePath, RequireAgent(s.queueSync))
	m.HandleFunc("POST "+agentapi.SpoolerStatusPath, RequireAgent(s.spoolerStatus))
	const base = "/api/v1/admin/agents/{agent_id}/queue"
	for _, suffix := range []string{"", "/stats", "/{job_id}"} {
		m.HandleFunc("GET "+base+suffix, RequireAdmin(s.adminQueue))
	}
	for _, suffix := range []string{"/pause", "/resume", "/{job_id}/cancel"} {
		m.HandleFunc("POST "+base+suffix, RequireAdmin(s.adminQueue))
	}
}
func (s *Server) adminQueue(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("agent_id")
	jid := r.PathValue("job_id")
	actor := ClientFrom(ctx).ID
	if jid != "" {
		var j *domain.Job
		var err error
		if r.Method == "GET" {
			j, err = s.jobs.LocalJob(ctx, id, jid)
		} else {
			var body struct {
				Reason string `json:"reason"`
			}
			if r.ContentLength != 0 && (decodeJSON(r, &body) != nil || len(body.Reason) > 512) {
				writeErr(w, 422, "invalid_request", "Invalid cancellation reason")
				return
			}
			j, err = s.jobs.CancelLocal(ctx, id, jid, actor, body.Reason)
			s.log.Info("queue.cancel", "agent", id, "actor", actor, "job_id", jid, "reason", body.Reason, "error", err)
		}
		switch {
		case errors.Is(err, store.ErrNotFound):
			writeErr(w, 404, "job_not_found", "Job not found")
		case errors.Is(err, job.ErrNotCancellable) || errors.Is(err, store.ErrStateMismatch):
			writeErr(w, 409, "not_cancellable", "Dispatch started or state changed")
		case err != nil:
			writeErr(w, 500, "queue_error", "Queue storage unavailable")
		case j.State == domain.JobCancelPending && r.Method == "POST":
			writeJSON(w, 202, j)
		default:
			writeJSON(w, 200, j)
		}
		return
	}
	if r.Method == "POST" {
		paused := r.Pattern == "POST /api/v1/admin/agents/{agent_id}/queue/pause"
		if err := s.jobs.PauseLocal(ctx, id, paused); err != nil {
			writeErr(w, 500, "queue_error", "Cannot save pause state")
			return
		}
		s.log.Info("queue.pause", "agent", id, "actor", actor, "paused", paused)
		writeJSON(w, 200, map[string]any{"agent_id": id, "paused": paused})
		return
	}
	list, paused, err := s.jobs.LocalQueue(ctx, id)
	if err != nil {
		writeErr(w, 500, "queue_error", "Queue storage unavailable")
		return
	}
	counts := map[domain.JobState]int{}
	var bytes int64
	for _, j := range list {
		counts[j.State]++
		bytes += int64(j.Bytes)
	}
	out := map[string]any{"agent_id": id, "paused": paused, "counts": counts, "count": len(list), "bytes": bytes}
	if r.PathValue("job_id") == "" && r.Pattern != "GET /api/v1/admin/agents/{agent_id}/queue/stats" {
		out["items"] = list
	}
	writeJSON(w, 200, out)
}
func (s *Server) queueSync(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cl := ClientFrom(ctx)
	var in agentapi.QueueSync
	if decodeJSON(r, &in) != nil || len(in.Pending) > 1 || len(in.Results) > 64 || in.Capacity < 0 || in.Capacity > agentapi.MaxSpoolBytes {
		writeErr(w, 422, "invalid_request", "Invalid queue sync")
		return
	}
	a, p := in.AgentID, in.PrinterID
	if cl.Kind != token.KindAgent || !agentAuthorized(cl, a) {
		writeErr(w, 403, "forbidden", "Agent credential required")
		return
	}
	pr, ok := s.mgr.Get(p)
	active := ok && pr.Spec().QueueAgent == a
	if !active {
		// Unplugged devices can still have durable receipts or cancellations
		// after a restart. Only reconcile this agent's own jobs. Never deliver
		// or grant anything until it registers the printer again.
		if s.agents == nil || p == "" || in.Capacity != 0 || in.Claim != "" {
			writeErr(w, 409, "not_registered", "Register queue first")
			return
		}
		if _, registered := s.agents.Get(a); !registered {
			writeErr(w, 409, "not_registered", "Register agent first")
			return
		}
	}
	var out agentapi.QueueDecision
	fail := func() { writeErr(w, 409, "queue_conflict", "Queue state or ownership mismatch") }
	for _, v := range in.Results {
		if err := s.jobs.LocalReceipt(ctx, a, p, v.ID, domain.JobState(v.State), v.JobID); err != nil {
			fail()
			return
		}
		out.Ack = append(out.Ack, v.ID)
	}
	ids, err := s.jobs.LocalCancellations(ctx, a, p)
	if err != nil {
		fail()
		return
	}
	out.Cancel = ids
	for _, id := range in.Pending {
		accepted, err := s.jobs.AcceptLocal(ctx, a, p, id)
		if err != nil {
			fail()
			return
		}
		if accepted {
			out.Stored = append(out.Stored, id)
		} else {
			out.Cancel = append(out.Cancel, id)
		}
	}
	if active && pr.Enabled() && in.Claim != "" {
		granted, uncertain, err := s.jobs.ClaimLocal(ctx, a, p, in.Claim)
		if err != nil {
			fail()
			return
		}
		if granted {
			out.Granted = in.Claim
			s.recordPrintJobs(r, 1)
		}
		if uncertain {
			out.Uncertain = in.Claim
		}
	}
	// Keep the single-use grant separate from a potentially 32 MiB
	// download whose timeout would leave the granted job uncertain.
	if active && out.Granted == "" && pr.Enabled() && in.Capacity > 0 {
		j, err := s.jobs.NextLocal(ctx, a, p, in.Capacity)
		if err != nil {
			fail()
			return
		}
		if j != nil {
			out.Delivery = &agentapi.Delivery{ID: j.ID, Format: string(j.Format), Data: []byte(j.Payload)}
		}
	}
	writeJSON(w, 200, out)
}

func (s *Server) spoolerStatus(w http.ResponseWriter, r *http.Request) {
	var in agentapi.SpoolerUpdate
	if decodeJSON(r, &in) != nil || in.ID == "" || in.PrinterID == "" || in.AgentID == "" {
		writeErr(w, 422, "invalid_request", "Invalid spooler update")
		return
	}
	cl := ClientFrom(r.Context())
	if cl.Kind != token.KindAgent || !agentAuthorized(cl, in.AgentID) {
		writeErr(w, 403, "forbidden", "Agent credential required")
		return
	}
	err := s.jobs.LocalSpoolerStatus(r.Context(), in.AgentID, in.PrinterID, in.ID, in.JobID, in.Status)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, job.ErrInvalidRequest):
		writeErr(w, 422, "invalid_request", "Invalid spooler ID or status")
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrStateMismatch):
		writeErr(w, 409, "queue_conflict", "Job no longer tracked or ownership mismatch")
	default:
		writeErr(w, 500, "internal_error", "Cannot record spooler status")
	}
}
