package e2e

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/domain"
)

func TestWindowsSpoolSubmission(t *testing.T) {
	f := newFleet(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, enrolled := f.do("POST", "/api/v1/admin/agents/enroll", bootstrapAdmin, map[string]any{"agent_id": "pc", "ttl": "1h"})
	const id = "pc-win-1"
	req := agentapi.RegisterRequest{AgentID: "pc", AgentAddr: "127.0.0.1", Printers: []agentapi.Printer{{PrinterID: id, Name: "A", Driver: printer.DriverWinSpool, Kind: printer.KindLabel, Formats: []printer.Format{printer.FormatEPL}, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Enabled: true}}}
	code, reg := f.do("POST", agentapi.PathRegister, enrolled["token"].(string), req)
	if code != http.StatusOK {
		t.Fatalf("register: %d %+v", code, reg)
	}
	token := reg["token"].(string)
	key := f.issuedClientKey(t, "erp")
	const payload = "N\nA10,10,0,1,1,1,N,\"OK\"\nP1\n"
	for _, mode := range []string{"accepted", "ack lost", "rejected", "short write", "temporary", "retry exhausted", "conflicting reply", "missing proof"} {
		if mode != "accepted" {
			if status, out := f.do("POST", agentapi.PathRegister, token, req); status != http.StatusOK {
				t.Fatalf("register: %v", out)
			}
		}
		input := map[string]any{"external_id": mode, "printer_id": id, "format": "epl", "payload_base64": base64.StdEncoding.EncodeToString([]byte(payload))}
		code, out := f.do("POST", "/api/v1/jobs", key, input)
		if code != http.StatusAccepted {
			t.Fatalf("submit: %d %+v", code, out)
		}
		jobID := out["job_id"].(string)
		want := domain.JobFailed
		attempts := 1
		switch mode {
		case "temporary":
			attempts = 2
		case "retry exhausted":
			attempts = 3
		}
		for attempt := 1; attempt <= attempts; attempt++ {
			_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
			c, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(2 * time.Second))
			s, err := agentapi.NewStream(c, agentapi.SpoolKey(token, id), true)
			if err != nil {
				t.Fatal(err)
			}
			frame, err := s.ReadFrame("job", 1024)
			if err != nil || !bytes.Equal(frame, []byte(jobID+"\nepl\n"+payload)) {
				t.Fatalf("unexpected document %q: %v", frame, err)
			}
			result := agentapi.SpoolResult{JobID: 93, Bytes: len(payload)}
			switch mode {
			case "temporary", "retry exhausted":
				if mode == "temporary" && attempt == attempts {
					want = domain.JobSpooled
				} else {
					result = agentapi.SpoolResult{Rejected: true, Retryable: true, Error: "queue unavailable"}
				}
			case "conflicting reply":
				result = agentapi.SpoolResult{Rejected: true, Retryable: true, Error: "already started", JobID: 93}
			case "missing proof":
				result = agentapi.SpoolResult{Retryable: true, Error: "helper timed out"}
			case "accepted":
				want = domain.JobSpooled
			case "rejected":
				result = agentapi.SpoolResult{Rejected: true, Error: "no installed queue"}
			case "short write":
				result.Bytes--
				result.Error = "short write"
			}
			if mode != "ack lost" {
				reply, _ := json.Marshal(result)
				if err = s.WriteFrame("result", reply); err != nil {
					t.Fatal(err)
				}
			}
			c.Close()
		}
		j := f.waitJob(key, jobID, domain.JobSpooled, domain.JobSentUnknown, domain.JobFailed, domain.JobPrinted)
		if j["state"] != string(want) || j["attempts"] != float64(attempts) {
			t.Fatalf("%s: %+v", mode, j)
		}
		if (j["submission_uncertain"] == true) != (mode == "ack lost" || mode == "short write" || mode == "conflicting reply" || mode == "missing proof") {
			t.Fatalf("incorrect uncertainty flag: %+v", j)
		}
		if mode == "accepted" && (j["spooler_job_id"] != float64(93) || !strings.Contains(j["state_detail"].(string), "job 93")) {
			t.Fatalf("missing spool ID: %+v", j)
		}
		_, replay := f.do("POST", "/api/v1/jobs", key, input)
		if replay["job_id"] != jobID || replay["state"] != j["state"] || replay["spooler_job_id"] != j["spooler_job_id"] || replay["submission_uncertain"] != j["submission_uncertain"] {
			t.Fatalf("unexpected replay: %+v", replay)
		}
	}
}
