package agentapi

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
