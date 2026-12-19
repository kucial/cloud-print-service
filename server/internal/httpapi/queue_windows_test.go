package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/server/internal/domain"
	"github.com/kucial/cloud-print-service/server/internal/job"
)

// Use a real agent executable against an isolated HTTP server. Both queue names
// are fictitious and dispatch is paused before the agent registers.
func TestWindowsOutboundProcess(t *testing.T) {
	exe := os.Getenv("CPS_TEST_QUEUE_AGENT")
	if exe == "" {
		t.Skip("set CPS_TEST_QUEUE_AGENT to the Windows agent executable")
	}
	s, svc, key := queueHarness(t)
	ctx := context.Background()
	if err := svc.PauseLocal(ctx, "pc", true); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	var mu sync.Mutex
	peers := map[string]bool{}
	beats := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		peers[r.RemoteAddr] = true
		if r.URL.Path == agentapi.PathHeartbeat {
			beats++
		}
		mu.Unlock()
		h.ServeHTTP(w, r)
	}))
	defer ts.Close()
	cfg := map[string]any{"agent_id": "pc", "server_url": ts.URL, "token": key, "poll_seconds": 1, "windows_backend": "spooler", "local_queue": true, "windows_queues": []map[string]string{{"name": "CPS fictitious A", "format": "epl"}, {"name": "CPS fictitious B", "format": "epl"}}}
	body, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	start := func() func() {
		procCtx, stop := context.WithCancel(ctx)
		cmd := exec.CommandContext(procCtx, exe, "-config", path)
		cmd.Stdout = os.Stderr
		cmd.Stderr = os.Stderr
		if err := cmd.Start(); err != nil {
			stop()
			t.Fatal(err)
		}
		done := sync.OnceFunc(func() { stop(); _ = cmd.Wait() })
		t.Cleanup(done)
		return done
	}
	wait := func(f func() bool) {
		t.Helper()
		end := time.Now().Add(12 * time.Second)
		for time.Now().Before(end) {
			if f() {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatal("timed out waiting for agent")
	}
	stop := start()
	wait(func() bool { mu.Lock(); defer mu.Unlock(); return beats >= 1 })
	ag, ok := s.agents.Get("pc")
	if !ok || len(ag.Printers) != 2 {
		t.Fatal(ag)
	}
	var ids []string
	for _, p := range ag.Printers {
		pr, _ := s.mgr.Get(p)
		if pr.Spec().Port != 0 {
			t.Fatal("inbound listener advertised")
		}
		j, _, err := svc.Submit(ctx, job.SubmitRequest{ClientID: "erp", PrinterID: p, ExternalID: p, Format: "epl", Payload: []byte("N\nP1\n")})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	all := func(state domain.JobState) bool {
		for _, id := range ids {
			j, err := svc.Get(ctx, "erp", id)
			if err != nil || j.State != state {
				return false
			}
		}
		return true
	}
	wait(func() bool { return all(domain.JobAgentQueued) })
	stop()
	mu.Lock()
	n := len(peers)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("expected one TCP connection across both printers, got %d", n)
	}
	for _, id := range ids {
		resp, _ := do(t, ts, "POST", "/api/v1/admin/agents/pc/queue/"+id+"/cancel", opsKey, "{}")
		if resp.StatusCode != 202 {
			t.Fatal(resp.StatusCode)
		}
	}
	stop = start()
	defer stop()
	wait(func() bool { return all(domain.JobCancelled) })
}
