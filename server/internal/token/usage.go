package token

import (
	"context"
	"time"
)

// Usage accumulates successful authentications for one issued token.
type Usage struct {
	Count      int64
	LastUsedAt time.Time
}

func (u Usage) add(other Usage) Usage {
	u.Count += other.Count
	if other.LastUsedAt.After(u.LastUsedAt) {
		u.LastUsedAt = other.LastUsedAt
	}
	return u
}

func (u Usage) apply(t *Token) {
	t.Uses += u.Count
	if u.Count > 0 && (t.LastUsedAt == nil || u.LastUsedAt.After(*t.LastUsedAt)) {
		t.LastUsedAt = &u.LastUsedAt
	}
}

// FlushUsage persists one interval of request statistics. Get and List see
// either the pending counts or the committed counts, never both. Verify can
// continue accumulating new uses while the previous batch is being written.
func (s *Service) FlushUsage(ctx context.Context) error {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.usageMu.Lock()
	if len(s.pending) == 0 {
		s.usageMu.Unlock()
		return nil
	}
	batch := s.pending
	s.pending = make(map[string]Usage)
	s.usageMu.Unlock()

	if err := s.store.AddUsage(ctx, batch); err != nil {
		s.usageMu.Lock()
		for id, u := range batch {
			s.pending[id] = s.pending[id].add(u)
		}
		s.usageMu.Unlock()
		return err
	}
	return nil
}
