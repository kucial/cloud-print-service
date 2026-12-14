package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingWriter stands in for a paused Windows console: writes wait until released.
type blockingWriter struct {
	release chan struct{}
	mu      sync.Mutex
	got     strings.Builder
}

func (b *blockingWriter) Write(p []byte) (int, error) {
	<-b.release
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.got.Write(p)
}

func TestLoggingNeverWaitsForAPausedConsole(t *testing.T) {
	bw := &blockingWriter{release: make(chan struct{})}
	nb := newNonBlockingWriter(bw, 4)
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			_, _ = nb.Write([]byte("registered with server\n"))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("log writes blocked on a paused console")
	}
	close(bw.release) // console resumes
	time.Sleep(50 * time.Millisecond)
	bw.mu.Lock()
	defer bw.mu.Unlock()
	if !strings.Contains(bw.got.String(), "log lines dropped") {
		t.Fatalf("dropped lines should be reported once the console resumes: %q", bw.got.String())
	}
}

func TestNonBlockingWriterConcurrentWriteAndFlush(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	w := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})
	nb := newNonBlockingWriter(w, 64)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_, _ = nb.Write([]byte("line\n"))
				if i%10 == 0 {
					nb.Flush(time.Second)
				}
			}
		}()
	}
	wg.Wait()
	nb.Flush(time.Second)
	mu.Lock()
	defer mu.Unlock()
	if buf.Len() == 0 {
		t.Fatal("expected flushed log output")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestRotatingLogFileCRLFAndRuntimeRotation(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "agent.log")
	rf, err := openRotatingLog(logPath, 40, true)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	// Bare LF becomes CRLF; existing CRLF is not doubled.
	if _, err := rf.Write([]byte("line1\nline2\r\n")); err != nil {
		t.Fatal(err)
	}
	// Exceeding maxBytes rotates to agent.log.1 at runtime.
	if _, err := rf.Write([]byte("0123456789012345678901234567890123456789\n")); err != nil {
		t.Fatal(err)
	}
	if err := rf.Close(); err != nil {
		t.Fatal(err)
	}

	prev, err := os.ReadFile(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated %s.1: %v", logPath, err)
	}
	if string(prev) != "line1\r\nline2\r\n" {
		t.Fatalf("rotated content = %q, want %q", string(prev), "line1\r\nline2\r\n")
	}
	cur, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("expected current %s: %v", logPath, err)
	}
	if !strings.HasSuffix(string(cur), "\r\n") || strings.Contains(string(cur), "\r\r\n") {
		t.Fatalf("current content has bad line endings: %q", string(cur))
	}
}
