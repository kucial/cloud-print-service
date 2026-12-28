package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

type spoolObserver func(ctx context.Context, token, id string, winID uint32) printer.SpoolerStatus

var observeWindows spoolObserver

// JOB_INFO_1.Status is a bitmask. Prefer actionable faults to generic activity.
// Windows PRINTED and COMPLETE only describe the spooler's view of the job.
func spoolStatus(flags uint32) printer.SpoolerStatus {
	switch {
	case flags&0x100 != 0: // DELETED
		return printer.SpoolDeleted
	case flags&0x4 != 0: // DELETING
		return printer.SpoolDeleting
	case flags&0x40 != 0: // PAPEROUT
		return printer.SpoolPaperOut
	case flags&0x20 != 0: // OFFLINE
		return printer.SpoolOffline
	case flags&(0x2|0x200|0x400) != 0: // ERROR, BLOCKED_DEVQ, USER_INTERVENTION
		return printer.SpoolError
	case flags&0x1 != 0: // PAUSED
		return printer.SpoolPaused
	case flags&(0x80|0x1000) != 0: // PRINTED, COMPLETE
		return printer.SpoolCompleted
	case flags&0x10 != 0: // PRINTING
		return printer.SpoolPrinting
	case flags&0x8 != 0: // SPOOLING
		return printer.SpoolSpooling
	default:
		return printer.SpoolQueued
	}
}

// Queue-local IDs can be reused. Never relay information about a different document.
func matchingSpoolStatus(id, title string, flags uint32) printer.SpoolerStatus {
	if title == "" {
		return printer.SpoolUnavailable
	}
	if title != "CPS "+id {
		return printer.SpoolRemoved
	}
	return spoolStatus(flags)
}

func (a *agent) monitorSpooler(ctx context.Context) {
	for ctx.Err() == nil {
		a.mu.RLock()
		ready := a.registered && a.cfg.Token != ""
		a.mu.RUnlock()
		delay := 500 * time.Millisecond
		if ready {
			more, err := a.observeNext(ctx, observeWindows)
			if err != nil && ctx.Err() == nil {
				a.log.Warn("spooler observation failed", "err", err)
				delay = 3 * time.Second
			} else if more {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// A single worker serializes observations. Only acknowledged receipts are
// eligible. No database transaction or printer slot is held during I/O.
func (a *agent) observeNext(ctx context.Context, observe spoolObserver) (bool, error) {
	db := a.local.db
	in := agentapi.SpoolerUpdate{AgentID: a.cfg.AgentID}
	var token string
	var reported printer.SpoolerStatus
	var expired bool
	err := db.QueryRowContext(ctx, `SELECT w.id,w.token,w.reported,w.pending,q.printer,q.win,w.expires<=unixepoch()
 FROM spool_watch w JOIN queue q ON q.id=w.id
 WHERE q.done>0 AND q.state='spooled' AND w.due<=unixepoch()
 ORDER BY w.due,q.seq LIMIT 1`).Scan(&in.ID, &token, &reported, &in.Status, &in.PrinterID, &in.JobID, &expired)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	finish := func() (bool, error) {
		_, err := db.ExecContext(ctx, "DELETE FROM spool_watch WHERE id=?", in.ID)
		return true, err
	}
	if expired {
		return finish()
	}
	if in.Status == "" {
		in.Status = observe(ctx, token, in.ID, in.JobID)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	delay := 2
	if in.Status == printer.SpoolUnavailable {
		delay = 15
	}
	if in.Status != reported {
		// Keep an unacknowledged observation across restarts and lost replies.
		// In particular, completion may be followed by immediate removal.
		if _, err := db.ExecContext(ctx, "UPDATE spool_watch SET pending=?,due=unixepoch()+10 WHERE id=?", in.Status, in.ID); err != nil {
			return false, err
		}
		sub, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := a.post(sub, agentapi.SpoolerStatusPath, in, nil)
		cancel()
		if err != nil {
			var e *httpStatusError
			if errors.As(err, &e) && (e.code == 409 || e.code == 404 || e.code == 422) {
				// Resolved or expired job, or a server without this endpoint.
				return finish()
			}
			return true, err
		}
		if in.Status.Final() {
			return finish()
		}
	}
	_, err = db.ExecContext(ctx, "UPDATE spool_watch SET reported=?,pending='',due=unixepoch()+? WHERE id=?", in.Status, delay, in.ID)
	return true, err
}
