package job

import (
	"context"
	"fmt"
	"strings"

	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/store"
)

// FailOnAgentLost fails the queued jobs of every printer the departed agent owned.
//
// Design: a queue that keeps backing up to a dead agent is invisible work — it looks like
// "jobs are queued" when in fact they will never print until the agent returns. Failing
// them loudly with a clear reason lets the caller decide to resubmit elsewhere, which is
// the correct response to a dead packing PC.
func (s *Service) FailOnAgentLost(ctx context.Context, printerIDs []string, reason string) int {
	if len(printerIDs) == 0 {
		return 0
	}
	if reason == "" {
		reason = "agent lost"
	}
	reason = strings.TrimSpace(reason)
	failed := 0
	for _, printerID := range printerIDs {
		jobs, err := s.st.ListJobs(ctx, store.Filter{
			PrinterID: printerID,
			State:     string(domain.JobQueued),
		})
		if err != nil {
			s.log.Error("cannot list queued jobs for agent loss", "printer_id", printerID, "err", err)
			continue
		}
		for i := range jobs {
			j := &jobs[i]
			if s.failQueued(ctx, j, fmt.Sprintf("%s: printer %s is unreachable", reason, j.PrinterID)) {
				s.met.Inc("cps_jobs_failed_agent_loss_total", "printer_id", j.PrinterID)
				failed++
			}
		}
	}
	if failed > 0 {
		s.log.Warn("queued jobs failed because the agent is gone", "jobs", failed, "reason", reason)
	}
	return failed
}

// FailOnAgentUnhealthy is the softer variant: it marks the jobs that can still be requeued
// as failed with a hint, without touching jobs that are currently printing.
func (s *Service) FailOnAgentUnhealthy(ctx context.Context, printerIDs []string) int {
	return s.FailOnAgentLost(ctx, printerIDs, "agent is not heart-beating")
}
