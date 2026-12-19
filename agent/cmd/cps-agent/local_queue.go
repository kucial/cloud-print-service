package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
	_ "modernc.org/sqlite"
)

type localQueue struct{ db *sql.DB }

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

// A transaction commits dispatching before any Windows API is invoked.
// An uncertain result is never put back on the FIFO.
func (q *localQueue) dispatch(ctx context.Context, p, id string, b *spoolBackend) error {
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
	if !b.q.accepts(format) || (format == string(printer.FormatZPL) && unsafeSharedZPL(data)) {
		return errors.New("incompatible queued document")
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	sub, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	r := b.submit(sub, b.q.Name, id, data)
	state := "sent_unknown"
	if r.Rejected && r.JobID == 0 && r.Bytes == 0 {
		state = "failed"
	} else if !r.Rejected && r.Error == "" && r.JobID != 0 && r.Bytes == len(data) {
		state = "spooled"
	}
	_, err = q.db.Exec("UPDATE queue SET state=?,data=NULL,win=? WHERE id=? AND state='dispatching'", state, r.JobID, id)
	return err
}

func (a *agent) startQueueWorkers(ctx context.Context) func() {
	var wg sync.WaitGroup
	for _, backend := range a.spoolBackends() {
		b := backend.(*spoolBackend)
		p := a.cfg.AgentID + "-" + b.Key()
		wg.Add(1)
		go func() {
			defer wg.Done()
			delay := time.Duration(0)
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				delay = 500 * time.Millisecond
				if a.dispatchToken() == "" {
					continue
				}
				more, err := a.syncQueue(ctx, p, b)
				if err != nil {
					if ctx.Err() == nil {
						a.log.Warn("queue sync failed", "printer_id", p, "err", err)
					}
					delay = 3 * time.Second
				} else if more {
					delay = 10 * time.Millisecond
				}
			}
		}()
	}
	return func() { wg.Wait(); a.cli.CloseIdleConnections() }
}

func (a *agent) syncQueue(ctx context.Context, p string, b *spoolBackend) (bool, error) {
	q := a.local
	db := q.db
	in := agentapi.QueueSync{AgentID: a.cfg.AgentID, PrinterID: p}
	var count, size int
	if err := db.QueryRowContext(ctx, "SELECT count(*),coalesce(sum(length(data)),0) FROM queue WHERE done=0").Scan(&count, &size); err != nil {
		return false, err
	}
	if count < maxLocalJobs {
		in.Capacity = min(agentapi.MaxSpoolBytes, maxLocalBytes-size)
	}
	rows, err := db.QueryContext(ctx, "SELECT id,state,win,format FROM queue WHERE printer=? AND done=0 ORDER BY seq", p)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var r agentapi.QueueReceipt
		var format string
		if err := rows.Scan(&r.ID, &r.State, &r.JobID, &format); err != nil {
			return false, err
		}
		switch r.State {
		case "new":
			if len(in.Pending) == 0 {
				in.Pending = []string{r.ID}
			}
		case "waiting":
			if in.Claim == "" && b.q.accepts(format) {
				in.Claim = r.ID
			}
		case "dispatching": // A live worker owns the row.
		default:
			if len(in.Results) < 64 {
				in.Results = append(in.Results, r)
			}
		}
	}
	if err = rows.Err(); err != nil {
		return false, err
	}
	if in.Claim != "" {
		if !b.reserve() {
			in.Claim = ""
		} else {
			defer b.release()
			if b.ready == nil || !b.ready(ctx, b.q.Name) {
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
		if _, err = db.Exec("UPDATE queue SET done=unixepoch() WHERE printer=? AND id=? AND state IN ('cancelled','failed','spooled','sent_unknown')", p, id); err != nil {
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
		if err = q.dispatch(ctx, p, in.Claim, b); err != nil {
			return false, err
		}
	}
	if d := out.Delivery; d != nil {
		if !b.q.accepts(d.Format) || (d.Format == string(printer.FormatZPL) && unsafeSharedZPL(d.Data)) {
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
