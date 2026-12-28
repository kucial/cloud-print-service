package job

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/store"
)

func TestQueueCancellationRace(t *testing.T) {
	h := newHarness(t, domain.Printer{PrinterID: "p", Driver: printer.DriverZebra, QueueAgent: "agent", Enabled: true})
	ctx := context.Background()
	s := h.svc
	for range 100 {
		j := &domain.Job{ClientID: "alice", PrinterID: "p", QueueAgent: "agent", State: domain.JobAgentQueued}
		if err := h.st.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Cancel(ctx, "bob", j.ID); !errors.Is(err, store.ErrNotFound) {
			t.Fatal("cross tenant")
		}
		var wg sync.WaitGroup
		var granted bool
		var cancelErr, claimErr error
		wg.Add(2)
		go func() { defer wg.Done(); granted, _, claimErr = s.ClaimLocal(ctx, "agent", "p", j.ID) }()
		go func() { defer wg.Done(); _, cancelErr = s.Cancel(ctx, "alice", j.ID) }()
		wg.Wait()
		if claimErr != nil || granted == (cancelErr == nil) {
			t.Fatal(granted, cancelErr, claimErr)
		}
		again, uncertain, err := s.ClaimLocal(ctx, "agent", "p", j.ID)
		if err != nil || again || uncertain != granted {
			t.Fatal("duplicate grant", err)
		}
	}
}
func TestHundredPausedJobsCancelOne(t *testing.T) {
	h := newHarness(t, domain.Printer{PrinterID: "p", Driver: printer.DriverWinSpool, QueueAgent: "pc", Enabled: true})
	ctx := context.Background()
	s := h.svc
	if err := s.PauseLocal(ctx, "pc", true); err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for i := 0; i < 100; i++ {
		j := &domain.Job{ClientID: "erp", PrinterID: "p", QueueAgent: "pc", WindowsSpooler: true, State: domain.JobQueued, QueuedAt: time.Now().Add(time.Duration(i) * time.Millisecond)}
		if err := s.st.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	for _, id := range ids {
		next, err := s.NextLocal(ctx, "pc", "p", 1024)
		if err != nil || next == nil || next.ID != id {
			t.Fatal("FIFO", id, err)
		}
		if ok, err := s.AcceptLocal(ctx, "pc", "p", id); err != nil || !ok {
			t.Fatal(err)
		}
		if grant, _, err := s.ClaimLocal(ctx, "pc", "p", id); grant || err != nil {
			t.Fatal("paused", err)
		}
	}
	if _, err := s.CancelLocal(ctx, "pc", ids[49], "ops", "wrong label"); err != nil {
		t.Fatal(err)
	}
	if err := s.LocalReceipt(ctx, "pc", "p", ids[49], domain.JobCancelled, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.PauseLocal(ctx, "pc", false); err != nil {
		t.Fatal(err)
	}
	grants := 0
	for _, id := range ids {
		grant, _, err := s.ClaimLocal(ctx, "pc", "p", id)
		if err != nil || grant == (id == ids[49]) {
			t.Fatal(id, err)
		}
		if grant {
			grants++
			if err := s.LocalReceipt(ctx, "pc", "p", id, domain.JobSpooled, uint32(grants)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if grants != 99 {
		t.Fatal(grants)
	}
}

func TestQueuePauseRecovery(t *testing.T) {
	h := newHarness(t, domain.Printer{PrinterID: "p", Driver: printer.DriverZebra, QueueAgent: "agent", Enabled: true})
	ctx := context.Background()
	s := h.svc
	file := filepath.Join(t.TempDir(), "server.db")
	open := func() *store.SQLiteStore {
		db, err := store.OpenSQLite(ctx, file)
		if err != nil {
			t.Fatal(err)
		}
		s.st = db
		return db
	}
	db := open()
	if err := s.PauseLocal(ctx, "agent", true); err != nil {
		t.Fatal(err)
	}
	j := &domain.Job{ClientID: "alice", PrinterID: "p", QueueAgent: "agent", State: domain.JobAgentQueued, Payload: "abc"}
	if err := db.CreateJob(ctx, j); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	defer db.Close()
	list, paused, err := s.LocalQueue(ctx, "agent")
	if err != nil || !paused || len(list) != 1 || list[0].Payload != "" {
		t.Fatal(err, list, paused)
	}
	if granted, _, err := s.ClaimLocal(ctx, "agent", "p", j.ID); granted || err != nil {
		t.Fatal(granted, err)
	}
	for range 2 {
		if _, err := s.CancelLocal(ctx, "agent", j.ID, "admin", "wrong item"); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := s.LocalReceipt(ctx, "agent", "p", j.ID, domain.JobCancelled, 0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.LocalJob(ctx, "agent", j.ID)
	if err != nil || got.State != domain.JobCancelled || got.CancelActor != "admin" {
		t.Fatal(got, err)
	}
}

func TestLocalReceiptBackendAndLostAck(t *testing.T) {
	h := newHarness(t, mockPrinter("p", nil))
	ctx := t.Context()
	for _, tc := range []struct {
		name    string
		spool   bool
		format  printer.Format
		invalid domain.JobState
		winID   uint32
	}{
		{"spooler cannot confirm output", true, "zpl", domain.JobPrinted, 0},
		{"spooler needs job ID", true, "zpl", domain.JobSpooled, 0},
		{"USB cannot spool", false, "zpl", domain.JobSpooled, 123},
		{"USB cannot claim Windows ID", false, "zpl", domain.JobSentUnknown, 42},
		{"receipt protocol", false, "escpos", domain.JobPrinted, 0},
		{"inkjet protocol", false, "escpr", domain.JobPrinted, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := &domain.Job{ClientID: "erp", ExternalID: tc.name, PrinterID: "p", QueueAgent: "pc", State: domain.JobDispatching, WindowsSpooler: tc.spool, Format: tc.format}
			if err := h.st.CreateJob(ctx, j); err != nil {
				t.Fatal(err)
			}
			report := func(state domain.JobState, win uint32) error {
				return h.svc.LocalReceipt(ctx, "pc", "p", j.ID, state, win)
			}
			if err := report(tc.invalid, tc.winID); !errors.Is(err, store.ErrStateMismatch) {
				t.Fatalf("accepted incompatible receipt: %v", err)
			}
			var win uint32
			if tc.spool {
				win = 33
			}
			if err := report(domain.JobSentUnknown, win); err != nil {
				t.Fatal(err)
			}
			if _, err := h.svc.Resolve(ctx, "erp", j.ID, domain.JobFailed, "verified"); err != nil {
				t.Fatal(err)
			}
			if err := report(domain.JobSentUnknown, win); err != nil {
				t.Fatal(err)
			}
			got, err := h.st.GetJob(ctx, j.ID)
			if err != nil || got.State != domain.JobFailed || got.Meta["resolution_note"] != "verified" {
				t.Fatal(got, err)
			}
		})
	}
}

func TestSpoolerResolutionRace(t *testing.T) {
	h := newHarness(t, mockPrinter("p", nil))
	ctx := t.Context()
	for range 20 {
		j := &domain.Job{ClientID: "erp", PrinterID: "p", QueueAgent: "pc", WindowsSpooler: true, SpoolerJobID: 7, State: domain.JobSpooled}
		if err := h.st.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
		if _, err := h.svc.Resolve(ctx, "other", j.ID, domain.JobPrinted, ""); !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var observeErr, resolveErr error
		wg.Go(func() { observeErr = h.svc.LocalSpoolerStatus(ctx, "pc", "p", j.ID, 7, "paused") })
		wg.Go(func() {
			_, resolveErr = h.svc.Resolve(ctx, "erp", j.ID, domain.JobFailed, "queue cleared and output checked")
		})
		wg.Wait()
		if resolveErr != nil || (observeErr != nil && !errors.Is(observeErr, store.ErrStateMismatch)) {
			t.Fatal(observeErr, resolveErr)
		}
		if err := h.svc.LocalReceipt(ctx, "pc", "p", j.ID, domain.JobSpooled, 7); err != nil {
			t.Fatal(err)
		}
		got, err := h.st.GetJob(ctx, j.ID)
		if err != nil || got.State != domain.JobFailed || got.SpoolerJobID != 7 || got.Meta["resolved_by"] != "operator" || (observeErr == nil && got.SpoolerStatus != "paused") {
			t.Fatal(got, err)
		}
	}
}
