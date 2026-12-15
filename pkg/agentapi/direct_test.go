package agentapi

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

// Save the exact encrypted records after authentication for replay tests.
type recordingConn struct {
	net.Conn
	wire           bytes.Buffer
	failAfterWrite bool
}

func (c *recordingConn) Write(p []byte) (int, error) {
	c.wire.Write(p)
	n, err := c.Conn.Write(p)
	if c.failAfterWrite && err == nil {
		return n, io.ErrClosedPipe
	}
	return n, err
}

func directPair(t *testing.T) (net.Conn, net.Conn, *recordingConn) {
	t.Helper()
	left, right := net.Pipe()
	t.Cleanup(func() { left.Close(); right.Close() })
	_ = left.SetDeadline(time.Now().Add(2 * time.Second))
	_ = right.SetDeadline(time.Now().Add(2 * time.Second))
	raw := &recordingConn{Conn: left}
	key := DirectKey("token", "printer")
	type result struct {
		c   net.Conn
		err error
	}
	done := make(chan result, 1)
	go func() {
		c, err := NewDirectConn(right, key, true)
		done <- result{c, err}
	}()
	server, err := NewDirectConn(raw, key, false)
	if err != nil {
		t.Fatal(err)
	}
	agent := <-done
	if agent.err != nil {
		t.Fatal(agent.err)
	}
	raw.wire.Reset()
	return server, agent.c, raw
}

func TestDirectRecordsPreserveBinaryAndRejectReplay(t *testing.T) {
	server, agent, raw := directPair(t)
	doc := bytes.Repeat([]byte{0, 0xff, 0x7e, 0x5e}, recordSize+1)
	done := make(chan error, 1)
	go func() { _, err := server.Write(doc); done <- err }()
	got := make([]byte, len(doc))
	if _, err := io.ReadFull(agent, got); err != nil || !bytes.Equal(doc, got) {
		t.Fatalf("binary document changed: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	frame := bytes.Clone(raw.wire.Bytes())
	if bytes.Contains(frame, doc[:128]) {
		t.Fatal("plaintext visible on agent socket")
	}
	go func() { _, _ = raw.Conn.Write(frame); raw.Close() }()
	if n, err := agent.Read(got); n != 0 || err == nil {
		t.Fatalf("replay yielded %d bytes, err %v", n, err)
	}
}

func TestDirectCompleteRecordWithWriteErrorIsUnsafeToRetry(t *testing.T) {
	server, agent, raw := directPair(t)
	raw.failAfterWrite = true
	go func() { _, _ = io.Copy(io.Discard, agent) }()
	n, err := server.Write([]byte("label"))
	if n != 5 || !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("count %d, err %v", n, err)
	}
}
