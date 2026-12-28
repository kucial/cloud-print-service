package agentapi

import "github.com/kucial/cloud-print-service/pkg/printer"

// Spooler updates are independent of sync so an older server or a stale
// observation can never prevent delivery, receipt acknowledgement or dispatch.
const SpoolerStatusPath = "/api/v1/agents/queue/spooler-status"

type SpoolerUpdate struct {
	AgentID   string                `json:"agent_id"`
	PrinterID string                `json:"printer_id"`
	ID        string                `json:"job_id"`
	JobID     uint32                `json:"spooler_job_id"`
	Status    printer.SpoolerStatus `json:"spooler_status"`
}

const QueuePath = "/api/v1/agents/queue/sync"

// A delivery must be stored locally and acknowledged before a dispatch grant.
type QueueSync struct {
	AgentID   string         `json:"agent_id"`
	PrinterID string         `json:"printer_id"`
	Capacity  int            `json:"capacity"`
	Pending   []string       `json:"pending,omitempty"`
	Claim     string         `json:"claim,omitempty"`
	Results   []QueueReceipt `json:"results,omitempty"`
}
type QueueReceipt struct {
	ID    string `json:"job_id"`
	State string `json:"state"`
	JobID uint32 `json:"spooler_job_id,omitempty"`
}
type Delivery struct {
	ID     string `json:"job_id"`
	Format string `json:"format"`
	Data   []byte `json:"data"`
}
type QueueDecision struct {
	Delivery  *Delivery `json:"delivery,omitempty"`
	Stored    []string  `json:"stored,omitempty"`
	Granted   string    `json:"granted,omitempty"`
	Cancel    []string  `json:"cancel,omitempty"`
	Ack       []string  `json:"ack,omitempty"`
	Uncertain string    `json:"uncertain,omitempty"`
}
