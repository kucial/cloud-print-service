package driver

import (
	"context"
	"io"
	"net"
	"strconv"
	"testing"
	"time"
)

func startTCPStub(t *testing.T, handler func(net.Conn)) (string, int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handler(c)
		}
	}()
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	return host, port
}

func TestTCPLinkControlClosesPrintConn(t *testing.T) {
	eof := make(chan struct{}, 1)
	host, port := startTCPStub(t, func(c net.Conn) {
		defer c.Close()
		_, _ = io.ReadAll(c)
		eof <- struct{}{}
	})

	l := newTCPLink(host, port, Options{DialTimeout: time.Second, WriteTimeout: time.Second})
	defer l.close()

	if err := l.control(context.Background(), []byte("~JA")); err != nil {
		t.Fatalf("control: %v", err)
	}
	l.pmu.Lock()
	con := l.printCon
	l.pmu.Unlock()
	if con != nil {
		t.Fatal("control() left printCon open")
	}
	select {
	case <-eof:
	case <-time.After(time.Second):
		t.Fatal("server did not observe EOF after control()")
	}
}

func TestTCPLinkQueryOnceDropsStatusOnPartialReadError(t *testing.T) {
	host, port := startTCPStub(t, func(c net.Conn) {
		defer c.Close()
		buf := make([]byte, 32)
		_, _ = c.Read(buf)
		_, _ = c.Write([]byte("partial"))
		// Close immediately so the next Read returns EOF while len(acc) > 0.
	})

	l := newTCPLink(host, port, Options{DialTimeout: time.Second, ReadTimeout: time.Second})
	defer l.close()

	raw, err := l.query(context.Background(), []byte("~HS"), 64, nil)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if string(raw) != "partial" {
		t.Fatalf("raw = %q, want %q", raw, "partial")
	}
	l.statusMu.Lock()
	con := l.statusCon
	l.statusMu.Unlock()
	if con != nil {
		t.Fatal("queryOnce left statusCon open after partial-read error")
	}
}

func TestTCPLinkQueryOnceDropsStatusOnMaxBytesTruncation(t *testing.T) {
	host, port := startTCPStub(t, func(c net.Conn) {
		defer c.Close()
		buf := make([]byte, 32)
		_, _ = c.Read(buf)
		_, _ = c.Write([]byte("0123456789ABCDEF"))
		time.Sleep(2 * time.Second)
	})

	l := newTCPLink(host, port, Options{DialTimeout: time.Second, ReadTimeout: time.Second})
	defer l.close()

	raw, err := l.query(context.Background(), []byte("~HS"), 8, func([]byte) bool { return false })
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(raw) != 8 {
		t.Fatalf("len(raw) = %d, want 8", len(raw))
	}
	l.statusMu.Lock()
	con := l.statusCon
	l.statusMu.Unlock()
	if con != nil {
		t.Fatal("queryOnce left statusCon open after maxBytes truncation")
	}
}
