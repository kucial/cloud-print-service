// Package store persists jobs, attempts and operator edits to printers.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kucial/cloud-print-service/server/internal/domain"
)

var (
	// ErrNotFound is returned for unknown job ids, including another client's jobs
	// (we answer 404 rather than 403 so we never leak existence across clients).
	ErrNotFound = errors.New("job not found")
	// ErrConflict is returned when a replayed job carries a different payload.
	ErrConflict = errors.New("idempotency conflict")
	// ErrStateMismatch is returned when a conditional state transition finds the job
	// in a different state than expected.
	ErrStateMismatch = errors.New("job state changed")
)

// Filter is the query shape for List.
type Filter struct {
	// BeforeID and Search apply to newest-first history, not ordered ID lookups.
	BeforeID     string
	Search       string
	OldestFirst  bool
	MetadataOnly bool
	QueueAgent   string
	ClientID     string
	PrinterID    string
	State        string
	ExternalID   string
	IDs          []string
	From         *time.Time
	To           *time.Time
	Limit        int
}

// Stats summarizes store size and row counts for /metrics and support diagnostics.
type Stats struct {
	Driver        string         `json:"driver"`
	Path          string         `json:"path,omitempty"`
	SizeBytes     int64          `json:"size_bytes"`
	JobsTotal     int64          `json:"jobs_total"`
	AttemptsTotal int64          `json:"attempts_total"`
	ByState       map[string]int `json:"by_state"`
}

// Store is the persistence boundary. SQLite (one file) is the default; Memory is for
// tests and demos and loses everything on restart.
type Store interface {
	QueuePaused(context.Context, string) (bool, error)
	SetQueuePaused(context.Context, string, bool) error
	CreateJob(ctx context.Context, j *domain.Job) error
	GetJob(ctx context.Context, id string) (*domain.Job, error)
	GetByExternal(ctx context.Context, clientID, externalID string) (*domain.Job, error)
	UpdateJob(ctx context.Context, j *domain.Job) error
	// UpdateSpoolerStatus writes only the two observation fields while the job is spooled.
	UpdateSpoolerStatus(ctx context.Context, j *domain.Job) error
	// TransitionJob updates j only if its persisted state still equals expectedState.
	TransitionJob(ctx context.Context, j *domain.Job, expectedState domain.JobState) error
	// DeleteJob removes an uncommitted job (e.g. when enqueueing fails with ErrQueueFull).
	DeleteJob(ctx context.Context, id string) error
	ListJobs(ctx context.Context, f Filter) ([]domain.Job, error)
	JobClients(context.Context) ([]string, error)
	AddAttempt(ctx context.Context, a *domain.Attempt) error
	Attempts(ctx context.Context, jobID string) ([]domain.Attempt, error)
	// RequeueUnfinished is called at boot: anything left `sending` cannot be proven
	// unwritten, so it is closed without replay.
	RequeueUnfinished(ctx context.Context) (int, error)
	Ping(ctx context.Context) error
	Stats(ctx context.Context) (Stats, error)
	Close() error

	// Operator edits to printers (panel/PATCH), so they survive restarts and agents
	// re-registering. Stored as an opaque JSON patch; the fleet owns its shape.
	PrinterOverrides(ctx context.Context) (map[string]json.RawMessage, error)
	SavePrinterOverride(ctx context.Context, printerID string, patch json.RawMessage) error
}

// MemoryStore is a process-local store: correct for MVP/demo, restart loses history.
type MemoryStore struct {
	paused    map[string]bool
	mu        sync.RWMutex
	jobs      map[string]*domain.Job
	byExt     map[string]string // "clientID\x00externalID" -> job id
	attempts  map[string][]domain.Attempt
	overrides map[string]json.RawMessage
	seq       int64
}

func (s *MemoryStore) QueuePaused(ctx context.Context, id string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.paused[id], nil
}
func (s *MemoryStore) SetQueuePaused(ctx context.Context, id string, v bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused == nil {
		s.paused = map[string]bool{}
	}
	s.paused[id] = v
	return nil
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		jobs:      map[string]*domain.Job{},
		byExt:     map[string]string{},
		attempts:  map[string][]domain.Attempt{},
		overrides: map[string]json.RawMessage{},
	}
}

func extKey(clientID, externalID string) string { return clientID + "\x00" + externalID }

func cloneJob(j *domain.Job) *domain.Job {
	if j == nil {
		return nil
	}
	cp := *j
	if len(j.PageCopies) > 0 {
		cp.PageCopies = append([]int(nil), j.PageCopies...)
	}
	if j.Meta != nil {
		cp.Meta = make(map[string]string, len(j.Meta))
		for k, v := range j.Meta {
			cp.Meta[k] = v
		}
	}
	return &cp
}

func (s *MemoryStore) CreateJob(ctx context.Context, j *domain.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j.ID == "" {
		s.seq++
		j.ID = fmt.Sprintf("job_%d", s.seq)
	}
	if _, ok := s.jobs[j.ID]; ok {
		return fmt.Errorf("job %s already exists", j.ID)
	}
	if j.ExternalID != "" {
		k := extKey(j.ClientID, j.ExternalID)
		if _, ok := s.byExt[k]; ok {
			return fmt.Errorf("external_id %q already used by this client", j.ExternalID)
		}
		s.byExt[k] = j.ID
	}
	s.jobs[j.ID] = cloneJob(j)
	return nil
}

func (s *MemoryStore) GetJob(ctx context.Context, id string) (*domain.Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	j, ok := s.jobs[id]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneJob(j), nil
}

func (s *MemoryStore) GetByExternal(ctx context.Context, clientID, externalID string) (*domain.Job, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.byExt[extKey(clientID, externalID)]
	if !ok {
		return nil, ErrNotFound
	}
	return cloneJob(s.jobs[id]), nil
}

func (s *MemoryStore) UpdateJob(ctx context.Context, j *domain.Job) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.jobs[j.ID]; !ok {
		return ErrNotFound
	}
	s.jobs[j.ID] = cloneJob(j)
	return nil
}

func (s *MemoryStore) UpdateSpoolerStatus(ctx context.Context, j *domain.Job) error {
	if j.SpoolerUpdatedAt == nil || !j.SpoolerStatus.Valid() || j.SpoolerJobID == 0 {
		return ErrStateMismatch
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.jobs[j.ID]
	if cur == nil || cur.State != domain.JobSpooled || cur.SpoolerJobID != j.SpoolerJobID {
		return ErrStateMismatch
	}
	cur.SpoolerStatus, cur.SpoolerUpdatedAt = j.SpoolerStatus, j.SpoolerUpdatedAt
	return nil
}

func (s *MemoryStore) TransitionJob(ctx context.Context, j *domain.Job, expectedState domain.JobState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.jobs[j.ID]
	if !ok {
		return ErrNotFound
	}
	if cur.State != expectedState {
		return ErrStateMismatch
	}
	s.jobs[j.ID] = cloneJob(j)
	return nil
}

func (s *MemoryStore) DeleteJob(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.jobs[id]
	if !ok {
		return ErrNotFound
	}
	if cur.ExternalID != "" {
		k := extKey(cur.ClientID, cur.ExternalID)
		if s.byExt[k] == id {
			delete(s.byExt, k)
		}
	}
	delete(s.jobs, id)
	delete(s.attempts, id)
	return nil
}

// JobClients includes historical clients even if their tokens have expired.
func (s *MemoryStore) JobClients(ctx context.Context) ([]string, error) {
	s.mu.RLock()
	unique := make(map[string]bool)
	for _, j := range s.jobs {
		unique[j.ClientID] = true
	}
	s.mu.RUnlock()
	ids := make([]string, 0, len(unique))
	for id := range unique {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

func (s *MemoryStore) ListJobs(ctx context.Context, f Filter) ([]domain.Job, error) {
	s.mu.RLock()
	out := []domain.Job{}

	if len(f.IDs) > 0 {
		for _, id := range f.IDs {
			id = strings.TrimSpace(id)
			if id == "" {
				continue
			}
			j, ok := s.jobs[id]
			if !ok {
				continue
			}
			if f.QueueAgent != "" && j.QueueAgent != f.QueueAgent {
				continue
			}
			if f.ClientID != "" && j.ClientID != f.ClientID {
				continue
			}
			if f.PrinterID != "" && j.PrinterID != f.PrinterID {
				continue
			}
			if f.State != "" && string(j.State) != f.State {
				continue
			}
			if f.ExternalID != "" && j.ExternalID != f.ExternalID {
				continue
			}
			if f.From != nil && j.QueuedAt.Before(*f.From) {
				continue
			}
			if f.To != nil && j.QueuedAt.After(*f.To) {
				continue
			}
			out = append(out, *cloneJob(j))
		}
		s.mu.RUnlock()
		if f.Limit > 0 && len(out) > f.Limit {
			out = out[:f.Limit]
		}
		return out, nil
	}

	before := s.jobs[f.BeforeID]
	if f.BeforeID != "" && (before == nil || f.ClientID != "" && before.ClientID != f.ClientID) {
		s.mu.RUnlock()
		return out, nil
	}
	needle := strings.ToLower(f.Search)
	for _, j := range s.jobs {
		if f.QueueAgent != "" && j.QueueAgent != f.QueueAgent {
			continue
		}
		if f.ClientID != "" && j.ClientID != f.ClientID {
			continue
		}
		if f.PrinterID != "" && j.PrinterID != f.PrinterID {
			continue
		}
		if f.State != "" && string(j.State) != f.State {
			continue
		}
		if f.ExternalID != "" && j.ExternalID != f.ExternalID {
			continue
		}
		if f.From != nil && j.QueuedAt.Before(*f.From) {
			continue
		}
		if f.To != nil && j.QueuedAt.After(*f.To) {
			continue
		}
		if before != nil && (j.QueuedAt.After(before.QueuedAt) || j.QueuedAt.Equal(before.QueuedAt) && j.ID >= before.ID) {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(j.ID), needle) &&
			!strings.Contains(strings.ToLower(j.ExternalID), needle) &&
			!strings.Contains(strings.ToLower(j.PrinterID), needle) &&
			!strings.Contains(strings.ToLower(j.BizRef), needle) {
			continue
		}
		out = append(out, *cloneJob(j))
	}
	s.mu.RUnlock()

	sort.Slice(out, func(a, b int) bool {
		if out[a].QueuedAt.Equal(out[b].QueuedAt) {
			if f.OldestFirst {
				return out[a].ID < out[b].ID
			}
			return out[a].ID > out[b].ID
		}
		if f.OldestFirst {
			return out[a].QueuedAt.Before(out[b].QueuedAt)
		}
		return out[a].QueuedAt.After(out[b].QueuedAt)
	})
	if f.MetadataOnly {
		for i := range out {
			out[i].Payload = ""
		}
	}
	if f.Limit > 0 && len(out) > f.Limit {
		out = out[:f.Limit]
	}
	return out, nil
}

func (s *MemoryStore) AddAttempt(ctx context.Context, a *domain.Attempt) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	a.ID = s.seq
	cp := *a
	s.attempts[a.JobID] = append(s.attempts[a.JobID], cp)
	return nil
}

func (s *MemoryStore) Attempts(ctx context.Context, jobID string) ([]domain.Attempt, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]domain.Attempt(nil), s.attempts[jobID]...), nil
}

func (s *MemoryStore) RequeueUnfinished(ctx context.Context) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	now := time.Now().UTC()
	for _, j := range s.jobs {
		if j.State != domain.JobSending {
			continue
		}
		closeInterruptedJob(j, now)
		n++
	}
	return n, nil
}

func (s *MemoryStore) PrinterOverrides(ctx context.Context) (map[string]json.RawMessage, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]json.RawMessage, len(s.overrides))
	for k, v := range s.overrides {
		out[k] = append(json.RawMessage(nil), v...)
	}
	return out, nil
}

func (s *MemoryStore) SavePrinterOverride(ctx context.Context, printerID string, patch json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.overrides[printerID] = append(json.RawMessage(nil), patch...)
	return nil
}

func (s *MemoryStore) Ping(ctx context.Context) error { return nil }

func (s *MemoryStore) Stats(ctx context.Context) (Stats, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	byState := map[string]int{}
	var payloadBytes int64
	for _, j := range s.jobs {
		byState[string(j.State)]++
		payloadBytes += int64(len(j.Payload))
	}
	var attempts int64
	for _, list := range s.attempts {
		attempts += int64(len(list))
	}
	return Stats{
		Driver:        "memory",
		SizeBytes:     payloadBytes,
		JobsTotal:     int64(len(s.jobs)),
		AttemptsTotal: attempts,
		ByState:       byState,
	}, nil
}

func (s *MemoryStore) Close() error { return nil }

// Recovery cannot reconstruct a lost acknowledgement, even if the queue is now idle.
func closeInterruptedJob(j *domain.Job, now time.Time) {
	j.FinishedAt = &now
	if j.WindowsSpooler {
		j.State = domain.JobFailed
		j.SubmissionUncertain = true
		j.LastError = "CPS restarted during Windows submission. Output may still occur."
		j.StateDetail = j.LastError
		j.StatusMessage = "Check the Windows queue and output before retrying."
		return
	}
	j.State = domain.JobSentUnknown
	j.LastError = "cps restarted while the job was in flight; printed state unknown"
}
