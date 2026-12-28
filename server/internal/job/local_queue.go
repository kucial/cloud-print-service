package job

import (
	"context"
	"time"

	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/observ"
	"github.com/kucial/cloud-print-service/server/internal/store"
)

// Serialize pause and dispatch grants. The job CAS also protects cancellation
// against other server workers. Never issue a second grant after a lost reply.
func (s *Service) PauseLocal(ctx context.Context, id string, paused bool) error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	return s.st.SetQueuePaused(ctx, id, paused)
}
func (s *Service) LocalQueue(ctx context.Context, id string) ([]domain.Job, bool, error) {
	paused, err := s.st.QueuePaused(ctx, id)
	if err != nil {
		return nil, false, err
	}
	jobs := []domain.Job{}
	for _, state := range []domain.JobState{domain.JobQueued, domain.JobAgentQueued, domain.JobCancelPending, domain.JobDispatching} {
		rows, err := s.st.ListJobs(ctx, store.Filter{MetadataOnly: true, QueueAgent: id, State: string(state)})
		if err != nil {
			return nil, false, err
		}
		for i := range rows {
			rows[i].Payload = ""
		}
		jobs = append(jobs, rows...)
	}
	return jobs, paused, nil
}
func (s *Service) LocalJob(ctx context.Context, agent, id string) (*domain.Job, error) {
	j, err := s.st.GetJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if agent == "" || j.QueueAgent != agent {
		return nil, store.ErrNotFound
	}
	return j, nil
}
func (s *Service) localTransition(ctx context.Context, j *domain.Job, state domain.JobState, detail string) error {
	old := j.State
	j.State = state
	j.StateDetail = detail
	j.StatusMessage = detail
	if state.Terminal() {
		now := time.Now().UTC()
		j.FinishedAt = &now
	}
	if err := s.st.TransitionJob(ctx, j, old); err != nil {
		return err
	}
	s.transition(j, state, detail)
	return nil
}
func (s *Service) CancelLocal(ctx context.Context, agent, id, actor, reason string) (*domain.Job, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	j, err := s.LocalJob(ctx, agent, id)
	if err != nil {
		return nil, err
	}
	switch j.State {
	case domain.JobCancelPending, domain.JobCancelled:
		return j, nil
	case domain.JobQueued:
		j.CancelActor = actor
		j.CancelReason = reason
		return j, s.localTransition(ctx, j, domain.JobCancelled, "Cancelled before agent acceptance")
	case domain.JobAgentQueued:
		j.CancelActor = actor
		j.CancelReason = reason
		return j, s.localTransition(ctx, j, domain.JobCancelPending, "Dispatch blocked; waiting for agent cancellation receipt")
	default:
		return j, ErrNotCancellable
	}
}
func (s *Service) LocalCancellations(ctx context.Context, agent, printer string) ([]string, error) {
	jobs, err := s.st.ListJobs(ctx, store.Filter{MetadataOnly: true, QueueAgent: agent, PrinterID: printer, State: string(domain.JobCancelPending)})
	var ids []string
	for _, j := range jobs {
		ids = append(ids, j.ID)
	}
	return ids, err
}

// Re-registration can reuse an ID. Never route a stored job to another
// backend, even if both printers understand the same document format.
func (s *Service) localTargetMatches(j *domain.Job) bool {
	p, ok := s.mgr.Get(j.PrinterID)
	if !ok {
		return false
	}
	spec := p.Spec()
	return spec.Enabled && spec.QueueAgent == j.QueueAgent &&
		(spec.Driver == printer.DriverWinSpool) == j.WindowsSpooler
}

// NextLocal reads only the oldest waiting payload. No dispatch is possible
// until the agent confirms its local transaction in AcceptLocal.
func (s *Service) NextLocal(ctx context.Context, agent, printer string, capacity int) (*domain.Job, error) {
	rows, err := s.st.ListJobs(ctx, store.Filter{QueueAgent: agent, PrinterID: printer, State: string(domain.JobQueued), OldestFirst: true, Limit: 1})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	j := &rows[0]
	if time.Since(j.QueuedAt) > s.cfg.QueueTTL {
		s.failQueued(ctx, j, "expired before agent accepted job")
		return nil, nil
	}
	if len(j.Payload) > capacity || !s.localTargetMatches(j) {
		return nil, nil
	}
	return j, nil
}
func (s *Service) AcceptLocal(ctx context.Context, agent, printer, id string) (bool, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	j, err := s.LocalJob(ctx, agent, id)
	if err != nil {
		return false, err
	}
	if j.PrinterID != printer {
		return false, store.ErrNotFound
	}
	switch j.State {
	case domain.JobQueued:
		return true, s.localTransition(ctx, j, domain.JobAgentQueued, "Stored in agent queue")
	case domain.JobAgentQueued:
		return true, nil
	default:
		return false, nil
	}
}
func (s *Service) ClaimLocal(ctx context.Context, agent, printer, id string) (bool, bool, error) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	j, err := s.LocalJob(ctx, agent, id)
	if err != nil {
		return false, false, err
	}
	if j.PrinterID != printer {
		return false, false, store.ErrNotFound
	}
	if j.State == domain.JobDispatching {
		return false, true, nil
	}
	if j.State != domain.JobAgentQueued || !s.localTargetMatches(j) {
		return false, false, nil
	}
	paused, err := s.st.QueuePaused(ctx, agent)
	if err != nil || paused {
		return false, false, err
	}
	j.Attempts++
	err = s.localTransition(ctx, j, domain.JobDispatching, "Dispatch authorized")
	return err == nil, false, err
}
func (s *Service) LocalReceipt(ctx context.Context, agent, printerID, id string, state domain.JobState, winID uint32) error {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	j, err := s.LocalJob(ctx, agent, id)
	if err != nil {
		return err
	}
	if j.PrinterID != printerID {
		return store.ErrNotFound
	}
	// Use the backend saved at submission, even if the agent has re-registered.
	noCompletion := j.Format == printer.FormatESCPOS || j.Format == printer.FormatESCPR
	if !j.WindowsSpooler && (winID != 0 || state == domain.JobSpooled) ||
		state == domain.JobSpooled && winID == 0 ||
		state == domain.JobPrinted && (j.WindowsSpooler || noCompletion) {
		return store.ErrStateMismatch
	}
	// A lost ACK can race manual resolution. Acknowledge the original receipt
	// without undoing the operator's decision or blocking later jobs.
	if ((state == domain.JobSentUnknown && j.SubmissionUncertain) ||
		(state == domain.JobSpooled && j.WindowsSpooler && !j.SubmissionUncertain && j.Meta["resolved_by"] == "operator")) &&
		j.SpoolerJobID == winID &&
		(j.State == domain.JobPrinted || j.State == domain.JobFailed) {
		return nil
	}
	if state == domain.JobFailed && j.State == domain.JobQueued && winID == 0 {
		j.LastError = "Agent rejected incompatible or unsafe document before storage"
		return s.localTransition(ctx, j, state, j.LastError)
	}
	if state == domain.JobFailed && j.State == domain.JobCancelled && winID == 0 {
		return nil
	}
	if state == domain.JobCancelled && j.State == domain.JobFailed && winID == 0 {
		return nil
	} // server expired an unacknowledged delivery
	if j.State == state && state.Terminal() && j.SpoolerJobID == winID {
		return nil
	}
	if state == domain.JobCancelled && j.State == domain.JobCancelPending && winID == 0 {
		return s.localTransition(ctx, j, state, "Removed from agent queue before submission")
	}
	if j.State != domain.JobDispatching {
		return store.ErrStateMismatch
	}
	j.SpoolerJobID = winID
	switch state {
	case domain.JobSpooled:
		now := time.Now().UTC()
		j.SentAt = &now
		return s.localTransition(ctx, j, state, "Windows accepted the job. Physical output unknown.")
	case domain.JobPrinted:
		now := time.Now().UTC()
		j.SentAt = &now
		return s.localTransition(ctx, j, state, "Printer reported printing followed by idle after dispatch.")
	case domain.JobSentUnknown:
		now := time.Now().UTC()
		j.SentAt = &now
		j.SubmissionUncertain = true
		if noCompletion && !j.WindowsSpooler {
			return s.localTransition(ctx, j, state, "This printer protocol has no completion status. Check output before resubmitting.")
		}
		return s.localTransition(ctx, j, state, "Dispatch outcome uncertain. Check output before resubmitting.")
	case domain.JobFailed:
		if winID != 0 {
			return store.ErrStateMismatch
		}
		j.LastError = "Agent rejected submission before printing"
		return s.localTransition(ctx, j, state, j.LastError)
	}
	return store.ErrStateMismatch
}

// LocalSpoolerStatus updates only the queue observation. Serialize with receipts
// and resolution so delayed updates cannot overwrite an operator's decision.
func (s *Service) LocalSpoolerStatus(ctx context.Context, agent, printerID, id string, winID uint32, status printer.SpoolerStatus) error {
	if agent == "" || printerID == "" || id == "" || winID == 0 || !status.Valid() {
		return ErrInvalidRequest
	}
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	// Avoid transferring multi-megabyte documents on every status change.
	matches, err := s.st.ListJobs(ctx, store.Filter{IDs: []string{id}, MetadataOnly: true, QueueAgent: agent, PrinterID: printerID, State: string(domain.JobSpooled)})
	if err != nil {
		return err
	}
	if len(matches) != 1 || matches[0].ID != id {
		return store.ErrStateMismatch
	}
	j := &matches[0]
	if !j.WindowsSpooler || j.SpoolerJobID != winID {
		return store.ErrStateMismatch
	}
	if j.SpoolerStatus == status {
		return nil
	}
	if j.SpoolerStatus.Final() {
		return store.ErrStateMismatch
	}
	now := time.Now().UTC()
	j.SpoolerStatus, j.SpoolerUpdatedAt = status, &now
	if err := s.st.UpdateSpoolerStatus(ctx, j); err != nil {
		return err
	}
	s.bus.Publish(observ.Event{Topic: "job.spooler", Data: map[string]any{
		"client_id": j.ClientID, "printer_id": j.PrinterID, "job_id": j.ID, "external_id": j.ExternalID,
		"state": string(j.State), "spooler_job_id": winID, "spooler_status": status, "spooler_updated_at": now,
	}})
	return nil
}
