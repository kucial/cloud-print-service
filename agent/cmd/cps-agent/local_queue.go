package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	_ "modernc.org/sqlite"
)

type localQueue struct{ db *sql.DB }

type queueOutcome struct {
	State string
	WinID uint32
}

// queuedBackend receives complete documents from the local queue. The queue persists
// the document before dispatch; the backend only decides how it reaches the printer.
type queuedBackend interface {
	Backend
	acceptsFormat(format string) bool
	acceptsDocument(format string, data []byte) bool
	reserve() bool
	release()
	available(ctx context.Context) bool
	submitQueued(ctx context.Context, lp *localPrinter, id, format string, data []byte) queueOutcome
}

const maxLocalBytes = 512 << 20
const maxLocalJobs = 1000

// One database per server and identity. Exclusive locking prevents a second
// agent opening the same queue and treating a live submission as interrupted.
func openLocal(path string, c Config) (*localQueue, error) {
	if path == "" {
		return nil, errors.New("local queue requires a config path")
	}
	dir := filepath.Join(filepath.Dir(path), "queue")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	if err := restrictToOwner(dir); err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte(c.ServerURL + "\x00" + c.AgentID))
	file := filepath.Join(dir, fmt.Sprintf("%x.db", key[:12]))
	f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	f.Close()
	if err = restrictToOwner(file); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(file)+"?_pragma=locking_mode(EXCLUSIVE)&_pragma=synchronous(FULL)&_pragma=secure_delete(ON)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS queue (
 seq INTEGER PRIMARY KEY,id TEXT NOT NULL UNIQUE,printer TEXT NOT NULL,format TEXT NOT NULL,
 digest TEXT NOT NULL,data BLOB,state TEXT NOT NULL,win INTEGER DEFAULT 0,done INTEGER DEFAULT 0);
 CREATE TABLE IF NOT EXISTS spool_watch (
 id TEXT PRIMARY KEY,token TEXT NOT NULL,due INTEGER DEFAULT 0,
 reported TEXT DEFAULT '',pending TEXT DEFAULT '',expires INTEGER NOT NULL);
 DELETE FROM spool_watch WHERE expires<=unixepoch();
 CREATE INDEX IF NOT EXISTS fifo ON queue(printer,state,seq);
 UPDATE queue SET state='sent_unknown',data=NULL WHERE state='dispatching';
 DELETE FROM queue WHERE done>0 AND done<unixepoch()-604800;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &localQueue{db}, nil
}

func (q *localQueue) save(ctx context.Context, p string, d agentapi.Delivery) error {
	if d.ID == "" || len(d.ID) > 128 || len(d.Data) == 0 || len(d.Data) > agentapi.MaxSpoolBytes {
		return errors.New("invalid delivery")
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(d.Data))
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var same bool
	err = tx.QueryRow("SELECT printer=? AND format=? AND digest=? FROM queue WHERE id=?", p, d.Format, digest, d.ID).Scan(&same)
	if err == nil {
		if same {
			return nil
		}
		return errors.New("duplicate job has different content")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var count, size int
	if err = tx.QueryRow("SELECT count(*),coalesce(sum(length(data)),0) FROM queue WHERE done=0").Scan(&count, &size); err != nil {
		return err
	}
	if count >= maxLocalJobs || size+len(d.Data) > maxLocalBytes {
		return errors.New("agent queue full")
	}
	if _, err = tx.Exec("INSERT INTO queue(id,printer,format,digest,data,state) VALUES(?,?,?,?,?,'new')", d.ID, p, d.Format, digest, d.Data); err != nil {
		return err
	}
	return tx.Commit()
}

// A transaction commits dispatching before any backend I/O is invoked.
// An uncertain result is never put back on the FIFO.
func (q *localQueue) dispatch(ctx context.Context, p, id string, b queuedBackend, lp *localPrinter) error {
	tx, err := q.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var data []byte
	var format string
	if err = tx.QueryRow("UPDATE queue SET state='dispatching' WHERE id=? AND printer=? AND state='waiting' RETURNING data,format", id, p).Scan(&data, &format); err != nil {
		return err
	}
	if !b.acceptsFormat(format) || !b.acceptsDocument(format, data) {
		return errors.New("incompatible queued document")
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	outcome := b.submitQueued(ctx, lp, id, format, data)
	if outcome.State == "" {
		outcome.State = "sent_unknown"
	}
	_, err = q.db.Exec("UPDATE queue SET state=?,data=NULL,win=? WHERE id=? AND state='dispatching'", outcome.State, outcome.WinID, id)
	// Persist the outcome first. Tracking failures must never turn an accepted
	// job into an interrupted submission or make the document eligible to send.
	if sb, ok := b.(*spoolBackend); err == nil && ok && outcome.State == "spooled" && sb.printer.spoolToken != "" {
		_, err = q.db.Exec("INSERT INTO spool_watch(id,token,expires) VALUES(?,?,unixepoch()+86400)", id, sb.printer.spoolToken)
	}
	return err
}

func (q *localQueue) unfinishedPrinters(ctx context.Context) ([]string, error) {
	rows, err := q.db.QueryContext(ctx, "SELECT DISTINCT printer FROM queue WHERE done=0")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Only Run and its registration loop create workers. Each FIFO has one
// dispatcher throughout discovery, registration and shutdown.
func (a *agent) startQueueWorker(ctx context.Context, id string) {
	if a.queueStarted == nil || a.queueStarted[id] {
		return
	}
	a.queueStarted[id] = true
	a.queueWG.Add(1)
	go func() {
		defer a.queueWG.Done()
		a.runQueueWorker(ctx, id)
	}()
}

func (a *agent) runQueueWorker(ctx context.Context, id string) {
	idleMax := time.Second
	if a.cfg.QueuePolling == pollResponsive {
		idleMax = 500 * time.Millisecond
	}
	delay := time.Duration(0)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		// A rescan can replace the route and suspend dispatch together.
		// Read both under one lock so a past registration cannot authorize it.
		a.mu.RLock()
		registered := a.registered && a.cfg.Token != ""
		lp := a.printers[id]
		a.mu.RUnlock()
		if !registered {
			delay = idleMax
			continue
		}
		var b queuedBackend
		if lp != nil {
			b = lp.backend.(queuedBackend)
		}
		more, err := a.syncQueue(ctx, id, b, lp)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				a.log.Warn("queue sync failed", "printer_id", id, "err", err)
			}
			delay = 3 * time.Second
		case more:
			delay = 100 * time.Millisecond
		case lp == nil:
			delay = 3 * time.Second
		case delay == 0:
			delay = idleMax
		default:
			// After progress, double the wait on each empty sync up to the preset cap.
			delay = min(2*delay, idleMax)
		}
	}
}

func (a *agent) syncQueue(ctx context.Context, p string, b queuedBackend, lp *localPrinter) (bool, error) {
	q := a.local
	db := q.db
	in := agentapi.QueueSync{AgentID: a.cfg.AgentID, PrinterID: p}
	var count, size int
	if err := db.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(length(data)),0) FROM queue WHERE done=0").Scan(&count, &size); err != nil {
		return false, err
	}
	if b != nil && count < maxLocalJobs {
		in.Capacity = min(agentapi.MaxSpoolBytes, maxLocalBytes-size)
	}
	rows, err := db.QueryContext(ctx, "SELECT id,state,win,format FROM queue WHERE printer=? AND done=0 ORDER BY seq", p)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	head := true
	interrupted := false
	for rows.Next() {
		var r agentapi.QueueReceipt
		var format string
		if err := rows.Scan(&r.ID, &r.State, &r.JobID, &format); err != nil {
			return false, err
		}
		switch r.State {
		case "new":
			head = false
			if len(in.Pending) == 0 {
				in.Pending = []string{r.ID}
			}
		case "waiting":
			// A changed format must not let a later job overtake the head.
			if head && b != nil {
				if b.acceptsFormat(format) {
					in.Claim = r.ID
				} else {
					in.Capacity = 0
				}
			}
			head = false
		case "dispatching":
			// This worker is the sole dispatcher. A leftover row means the
			// post-write SQLite update failed. Never submit the document again.
			interrupted = true
		default:
			if len(in.Results) < 64 {
				in.Results = append(in.Results, r)
			}
		}
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	if interrupted {
		_, err := db.ExecContext(ctx, "UPDATE queue SET state='sent_unknown',data=NULL WHERE printer=? AND state='dispatching'", p)
		return true, err
	}
	if b == nil && head && len(in.Results) == 0 {
		return false, nil
	}
	if in.Claim != "" {
		if !b.reserve() {
			in.Claim = ""
		} else {
			defer b.release()
			if !b.available(ctx) {
				in.Claim = ""
			}
		}
	}
	var out agentapi.QueueDecision
	if err = a.post(ctx, agentapi.QueuePath, in, &out); err != nil {
		return false, err
	}
	if len(out.Ack) > 0 {
		if _, err = db.Exec("DELETE FROM queue WHERE done>0 AND done<unixepoch()-604800"); err != nil {
			return false, err
		}
	}
	for _, id := range out.Ack {
		if _, err = db.Exec("UPDATE queue SET done=unixepoch() WHERE printer=? AND id=? AND state IN ('cancelled','failed','spooled','sent_unknown','printed')", p, id); err != nil {
			return false, err
		}
	}
	for _, id := range out.Cancel {
		if _, err = db.Exec("UPDATE queue SET state='cancelled',data=NULL WHERE printer=? AND id=? AND state IN ('new','waiting')", p, id); err != nil {
			return false, err
		}
	}
	for _, id := range out.Stored {
		if _, err = db.Exec("UPDATE queue SET state='waiting' WHERE printer=? AND id=? AND state='new'", p, id); err != nil {
			return false, err
		}
	}
	if out.Uncertain != "" && out.Uncertain == in.Claim {
		if _, err = db.Exec("UPDATE queue SET state='sent_unknown',data=NULL WHERE printer=? AND id=? AND state='waiting'", p, in.Claim); err != nil {
			return false, err
		}
	}
	// A granted document takes precedence even when the next delivery cannot be saved.
	if out.Granted != "" && out.Granted == in.Claim {
		if err = q.dispatch(ctx, p, in.Claim, b, lp); err != nil {
			return false, err
		}
	}
	if d := out.Delivery; d != nil && b != nil {
		if !b.acceptsDocument(d.Format, d.Data) {
			// Reject before local acceptance. A dropped reply is safe to repeat.
			reject := agentapi.QueueSync{AgentID: a.cfg.AgentID, PrinterID: p, Results: []agentapi.QueueReceipt{{ID: d.ID, State: "failed"}}}
			var reply agentapi.QueueDecision
			return false, a.post(ctx, agentapi.QueuePath, reject, &reply)
		}
		if err = q.save(ctx, p, *d); err != nil {
			return false, err
		}
	}
	return out.Delivery != nil || out.Granted != "" || len(out.Stored) > 0 || len(out.Cancel) > 0, nil
}
