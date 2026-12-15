package agentapi

import (
	"errors"
	"fmt"
	"net"
	"sync"
)

// Direct connections carry both raw print streams and bidirectional commands.
// Authenticate every record before exposing any bytes to an existing driver.
// Each direction has its own sequence bound to the fresh agent greeting.
type directConn struct {
	net.Conn
	stream              *Stream
	readKind, writeKind string
	readMu, writeMu     sync.Mutex
	readSeq, writeSeq   uint64
	pending             []byte
}

const recordSize = 32 << 10

func NewDirectConn(conn net.Conn, key [32]byte, agent bool) (net.Conn, error) {
	stream, err := NewStream(conn, key, agent)
	if err != nil {
		return nil, err
	}
	d := &directConn{Conn: conn, stream: stream, readKind: "response", writeKind: "request"}
	if agent {
		d.readKind, d.writeKind = d.writeKind, d.readKind
	}
	return d, nil
}

func (d *directConn) Read(p []byte) (int, error) {
	d.readMu.Lock()
	defer d.readMu.Unlock()
	if len(p) == 0 {
		return 0, nil
	}
	if len(d.pending) == 0 {
		frame, err := d.stream.ReadFrame(fmt.Sprintf("%s/%d", d.readKind, d.readSeq), recordSize)
		if err != nil {
			return 0, err
		}
		if len(frame) == 0 {
			return 0, errors.New("empty agent record")
		}
		d.readSeq++
		d.pending = frame
	}
	n := copy(p, d.pending)
	d.pending = d.pending[n:]
	return n, nil
}

func (d *directConn) Write(p []byte) (int, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	written := 0
	for len(p) > 0 {
		n := min(len(p), recordSize)
		if err := d.stream.WriteFrame(fmt.Sprintf("%s/%d", d.writeKind, d.writeSeq), p[:n]); err != nil {
			// Even a final write returning an error may have sent the whole record.
			// A caller may only retry when the peer could not have received a frame.
			d.Close()
			if errors.Is(err, errFullFrame) {
				written += n
			}
			return written, err
		}
		written += n
		p = p[n:]
		d.writeSeq++
	}
	return written, nil
}
