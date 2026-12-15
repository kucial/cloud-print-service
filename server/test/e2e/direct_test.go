package e2e

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/domain"
)

// A direct agent must authenticate both sockets with the durable key issued
// during enrollment. A successful write alone never settles the print outcome.
func TestDirectAgentDispatch(t *testing.T) {
	const printing = "\x02030,0,0,0245,002,0,0,0,000,0,0,0\x03\r\n\x02000,0,0,0,0,2,4,0,00000000,1,000\x03\r\n\x021234,0\x03\r\n"
	const idle = "\x02030,0,0,0245,000,0,0,0,000,0,0,0\x03\r\n\x02000,0,0,0,0,2,4,0,00000000,1,000\x03\r\n\x021234,0\x03\r\n"
	for _, tc := range []struct {
		name, last string
		want       domain.JobState
	}{
		{"completion", idle, domain.JobPrinted},
		{"lost status", "?\x03?\x03?\x03", domain.JobSentUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFleet(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			_, enrolled := f.do("POST", "/api/v1/admin/agents/enroll", bootstrapAdmin, map[string]any{"agent_id": "pc", "ttl": "1h"})
			const id = "pc-usb-1"
			req := agentapi.RegisterRequest{AgentID: "pc", AgentAddr: "127.0.0.1", Printers: []agentapi.Printer{{PrinterID: id, Driver: printer.DriverZebra, Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port}}}
			code, reg := f.do("POST", agentapi.PathRegister, enrolled["token"].(string), req)
			if code != http.StatusOK {
				t.Fatalf("register: %d %v", code, reg)
			}
			agentKey := agentapi.DirectKey(reg["token"].(string), id)
			key := f.issuedClientKey(t, "erp")
			job := map[string]any{"printer_id": id, "external_id": "one", "zpl": labelBody}
			code, out := f.do("POST", "/api/v1/jobs", key, job)
			if code != http.StatusAccepted {
				t.Fatalf("job: %d %v", code, out)
			}
			accept := func() net.Conn {
				t.Helper()
				_ = ln.(*net.TCPListener).SetDeadline(time.Now().Add(3 * time.Second))
				raw, err := ln.Accept()
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { raw.Close() })
				_ = raw.SetDeadline(time.Now().Add(2 * time.Second))
				c, err := agentapi.NewDirectConn(raw, agentKey, true)
				if err != nil {
					t.Fatal(err)
				}
				return c
			}
			doc := accept()
			got, err := io.ReadAll(doc)
			if err != nil || string(got) != labelBody {
				t.Fatalf("document: %q %v", got, err)
			}
			doc.Close()
			status := accept()
			for _, reply := range []string{printing, tc.last} {
				cmd := make([]byte, len(printer.CmdHostStatus))
				if _, err := io.ReadFull(status, cmd); err != nil || string(cmd) != printer.CmdHostStatus {
					t.Fatalf("status: %q %v", cmd, err)
				}
				if _, err := io.WriteString(status, reply); err != nil {
					t.Fatal(err)
				}
			}
			j := f.waitJob(key, out["job_id"].(string), domain.JobPrinted, domain.JobSentUnknown, domain.JobFailed)
			if j["state"] != string(tc.want) || j["attempts"] != float64(1) {
				t.Fatalf("outcome: %v", j)
			}
			_, again := f.do("POST", "/api/v1/jobs", key, job)
			if again["job_id"] != j["job_id"] || again["state"] != j["state"] {
				t.Fatalf("replay: %v", again)
			}
		})
	}
}
