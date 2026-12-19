package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
	"github.com/kucial/cloud-print-service/server/internal/domain"
)

func init() {
	Register(printer.DriverWinSpool, func(p domain.Printer, o Options) (Driver, error) {
		if p.QueueAgent != "" {
			return &winSpool{}, nil
		} // Outbound-only queues must never dial a printer port.
		return &winSpool{addr: net.JoinHostPort(p.Host, strconv.Itoa(p.Port)), opts: o}, nil
	})
}

type winSpool struct {
	addr string
	opts Options
}

func (w *winSpool) Close() error                                        { return nil }
func (w *winSpool) Cancel(context.Context) error                        { return ErrNotSupported }
func (w *winSpool) Identify(context.Context) (map[string]string, error) { return nil, ErrNotSupported }
func (w *winSpool) Status(context.Context) (domain.Status, error) {
	return domain.Status{State: domain.StateUnknown, ObservedAt: time.Now().UTC(), Detail: "Windows spooler: no physical status channel"}, nil
}
func (w *winSpool) Send(context.Context, []byte) (int, error) { return 0, ErrNotSupported }

func (w *winSpool) SendDocument(ctx context.Context, doc Doc) (Sent, error) {
	key := w.opts.AgentKey
	if !w.opts.Agent || key == ([32]byte{}) {
		return Sent{}, fmt.Errorf("waiting for Windows agent registration")
	}
	if len(doc.Data) == 0 || len(doc.Data) > agentapi.MaxSpoolBytes || len(doc.Name) > 128 {
		return Sent{}, fmt.Errorf("%w: invalid Windows document size or ID", ErrRejected)
	}
	c, err := (&net.Dialer{Timeout: w.opts.DialTimeout}).DialContext(ctx, "tcp", w.addr)
	if err != nil {
		return Sent{}, err
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	_ = c.SetDeadline(deadlineFor(ctx, w.opts.DialTimeout))
	stream, err := agentapi.NewStream(c, key, false)
	if err != nil {
		return Sent{}, fmt.Errorf("Windows agent handshake: %w", err)
	}
	_ = c.SetDeadline(deadlineFor(ctx, w.opts.WriteTimeout))
	frame := append([]byte(doc.Name+"\n"+string(doc.Format)+"\n"), doc.Data...)
	if err = stream.WriteFrame("job", frame); err != nil {
		// A complete encrypted frame may have arrived. Never repeat submission.
		return Sent{SpoolError: "Windows job transfer interrupted. Check the queue before resubmitting."}, nil
	}
	// Allow the full 60 s helper timeout plus the agent's reply window.
	_ = c.SetDeadline(deadlineFor(ctx, 65*time.Second))
	data, err := stream.ReadFrame("result", 4096)
	var result agentapi.SpoolResult
	sent := Sent{Bytes: len(doc.Data)}
	if err != nil || json.Unmarshal(data, &result) != nil {
		sent.SpoolError = "Windows agent acknowledgement missing. Check the queue before resubmitting."
		return sent, nil
	}
	if result.Rejected && result.JobID == 0 && result.Bytes == 0 {
		if result.Retryable && result.Error != "" {
			return Sent{}, fmt.Errorf("Windows queue unavailable before submission: %s", result.Error)
		}
		return Sent{}, fmt.Errorf("%w: Windows queue: %s", ErrRejected, result.Error)
	}
	sent.SpoolerJobID = result.JobID
	if result.Rejected || result.Retryable || result.Error != "" || result.JobID == 0 || result.Bytes != len(doc.Data) {
		sent.SpoolError = fmt.Sprintf("Windows submission uncertain (job %d, %d/%d bytes). %s Check the queue before resubmitting.", result.JobID, result.Bytes, len(doc.Data), result.Error)
	}
	return sent, nil
}
