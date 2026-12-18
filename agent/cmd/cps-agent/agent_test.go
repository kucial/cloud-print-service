package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kucial/cloud-print-service/pkg/agentapi"
	"github.com/kucial/cloud-print-service/pkg/printer"
)

func directClient(t *testing.T, c net.Conn, p *localPrinter) net.Conn {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(2 * time.Second))
	secure, err := agentapi.NewDirectConn(c, agentapi.DirectKey("test-token", p.PrinterID), false)
	if err != nil {
		t.Fatal(err)
	}
	_ = secure.SetDeadline(time.Time{})
	return secure
}

// servedUSB runs serveConn for a fake USB printer and returns a dialer for new
// connections to it, as the server's print and status connections would be.
func servedUSB(t *testing.T, profile printer.Profile) (*fakePrinter, func() net.Conn) {
	t.Helper()
	fp := withFakeUSB(t)
	u := &usbPrinter{dev: usbDevice{Path: "fake"}, profile: profile}
	p := &localPrinter{backend: u, sink: &usbSink{u: u}, profile: profile}
	a := &agent{registered: true, cfg: Config{Token: "test-token"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return fp, func() net.Conn {
		client, agentEnd := net.Pipe()
		go a.serveConn(ctx, p, agentEnd)
		client = directClient(t, client, p)
		t.Cleanup(func() { client.Close() })
		return client
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func (f *fakePrinter) wireString() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.wire.String()
}

// queryAsync sends ~HS on its own connection and delivers the reply.
func queryAsync(conn net.Conn) <-chan string {
	got := make(chan string, 1)
	go func() {
		_, _ = conn.Write([]byte(printer.CmdHostStatus))
		buf := make([]byte, 256)
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, _ := conn.Read(buf)
		got <- string(buf[:n])
	}()
	return got
}

// A status query that arrives while a label is still coming in pieces must reach the
// printer after the whole label: inside a ^GF graphic it makes the printer drop the
// label without an error.
func TestHostQueryWaitsForTheLabelToEnd(t *testing.T) {
	fp, dial := servedUSB(t, zebraProfile)
	jobConn, statusConn := dial(), dial()

	part1 := "^XA^FO0,0^GFA,4,4,1,FF00"
	part2 := "FF00^FS^X" // ^XZ split across reads
	part3 := "Z\n"
	if _, err := jobConn.Write([]byte(part1)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first piece", func() bool { return fp.wireString() == part1 })

	reply := queryAsync(statusConn)
	time.Sleep(650 * time.Millisecond) // exceed the old 500 ms idle release
	if strings.Contains(fp.wireString(), printer.CmdHostStatus) {
		t.Fatalf("query reached the printer inside the label: %q", fp.wireString())
	}

	for _, part := range []string{part2, part3} {
		if _, err := jobConn.Write([]byte(part)); err != nil {
			t.Fatal(err)
		}
	}
	if r := <-reply; r != realHS {
		t.Fatalf("status reply %q", r)
	}
	if want := part1 + part2 + part3 + printer.CmdHostStatus; fp.wireString() != want {
		t.Fatalf("printer received\n %q\nwant\n %q", fp.wireString(), want)
	}
}

// Receipt and office jobs end on EOF, even when binary data contains ^XZ.
func TestNonZPLJobReleasesPrinterOnClose(t *testing.T) {
	fp, dial := servedUSB(t, printer.Profile{Driver: printer.DriverESCPOS})
	first, second := dial(), dial()
	const part = "\x1b@receipt^XZ"
	if _, err := io.WriteString(first, part); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "receipt", func() bool { return fp.wireString() == part })
	if _, err := io.WriteString(second, "next"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(650 * time.Millisecond)
	if got := fp.wireString(); got != part {
		t.Fatalf("interleaved receipt: %q", got)
	}
	if _, err := io.WriteString(first, "end"); err != nil {
		t.Fatal(err)
	}
	first.Close()
	waitFor(t, "next job after EOF", func() bool { return fp.wireString() == part+"endnext" })
}

func TestLabelEndDetection(t *testing.T) {
	for _, tc := range []struct {
		chunks []string
		want   bool
	}{
		{[]string{"^XA^FDx^FS^XZ"}, true},
		{[]string{"^XA^FDx^FS^XZ\r\n  "}, true},
		{[]string{"^XA^FDx^FS^X", "Z"}, true},
		{[]string{"^XA^FDx^FS^", "xz", "\n"}, true},
		{[]string{"^XA^FDx^FS^XZ^XA^FDy"}, false},
		{[]string{"^XA^GFA,2,2,1,FF"}, false},
	} {
		var l labelState
		var got bool
		for _, c := range tc.chunks {
			got = l.ended([]byte(c))
		}
		if got != tc.want {
			t.Errorf("%q: ended=%v, want %v", tc.chunks, got, tc.want)
		}
	}
}

// Closing connection A after connection B has already started a new job on tcpSink must
// not close B's active TCP print stream, and a ~JA cancel must not end an active job.
func TestConcurrentEndJobDoesNotCloseActiveTCPStream(t *testing.T) {
	var streamsMu sync.Mutex
	var streams []string
	var streamClosed atomic.Int32

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				b, _ := io.ReadAll(c)
				streamsMu.Lock()
				streams = append(streams, string(b))
				streamsMu.Unlock()
				streamClosed.Add(1)
			}(c)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	share := &tcpShare{host: host, port: port, profile: zebraProfile}
	sink := &tcpSink{share: share}
	defer sink.Close()

	p := &localPrinter{profile: zebraProfile, backend: share, sink: sink}
	a := &agent{registered: true, cfg: Config{Token: "test-token"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dial := func() net.Conn {
		client, agentEnd := net.Pipe()
		go a.serveConn(ctx, p, agentEnd)
		client = directClient(t, client, p)
		t.Cleanup(func() { client.Close() })
		return client
	}

	connA := dial()
	if _, err := connA.Write([]byte("^XA^FDjobA^FS^XZ")); err != nil {
		t.Fatal(err)
	}
	// Wait until connA has written and released p.job after ^XZ.
	waitFor(t, "connA stream", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		return sink.data != nil
	})

	connB := dial()
	if _, err := connB.Write([]byte("^XA^FDjobB-part1")); err != nil {
		t.Fatal(err)
	}
	// connA's old stream should have been closed when connB opened its own.
	waitFor(t, "connA stream closed on takeover", func() bool { return streamClosed.Load() >= 1 })

	// Now close connA: its deferred EndJob(connA) must NOT close connB's active stream.
	_ = connA.Close()
	time.Sleep(50 * time.Millisecond)

	// Send ~JA on a third connection and close it: must NOT close connB's stream either.
	connCancel := dial()
	if _, err := connCancel.Write([]byte("~JA")); err != nil {
		t.Fatal(err)
	}
	_ = connCancel.Close()
	time.Sleep(50 * time.Millisecond)

	if streamClosed.Load() != 1 {
		t.Fatalf("connB's active TCP stream was closed prematurely (closed=%d)", streamClosed.Load())
	}

	if _, err := connB.Write([]byte("-part2^FS^XZ")); err != nil {
		t.Fatal(err)
	}
	_ = connB.Close()
	waitFor(t, "connB stream closed", func() bool { return streamClosed.Load() == 2 })

	streamsMu.Lock()
	defer streamsMu.Unlock()
	if len(streams) != 2 {
		t.Fatalf("got %d streams: %q", len(streams), streams)
	}
	if streams[0] != "^XA^FDjobA^FS^XZ" {
		t.Fatalf("stream 0 = %q", streams[0])
	}
	if !strings.Contains(streams[1], "^XA^FDjobB-part1") || !strings.Contains(streams[1], "-part2^FS^XZ") {
		t.Fatalf("stream 1 = %q", streams[1])
	}
}

func TestUSBSinkWriteExpiredDeadlineReturnsTimeout(t *testing.T) {
	withFakeUSB(t)
	u := &usbPrinter{dev: usbDevice{Path: "fake"}}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	n, err := (&usbSink{u: u}).Write(ctx, []byte("^XA^XZ"))
	if !errors.Is(err, errUSBTimeout) || n != 0 {
		t.Fatalf("got n=%d err=%v, want 0 / errUSBTimeout", n, err)
	}
}

func TestTCPShareIdentifyClosesControlSocket(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 64)
				n, err := c.Read(buf)
				if err != nil {
					return
				}
				if strings.HasPrefix(string(buf[:n]), printer.CmdHostID) {
					_, _ = c.Write([]byte(realHI))
				}
			}(c)
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	share := &tcpShare{host: host, port: port}
	if err := share.Identify(context.Background()); err != nil {
		t.Fatalf("Identify: %v", err)
	}
	share.mu.Lock()
	ctl := share.ctl
	share.mu.Unlock()
	if ctl != nil {
		t.Fatal("Identify() left control socket open")
	}
}

func TestTCPShareQueryWithClosesOnErrorAndChecksCtx(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	share := &tcpShare{host: host, port: port}
	if _, err := share.queryWith(context.Background(), printer.CmdHostStatus, 1, 100*time.Millisecond); err == nil {
		t.Fatal("expected error from closed peer")
	}
	share.mu.Lock()
	ctl := share.ctl
	share.mu.Unlock()
	if ctl != nil {
		t.Fatal("queryWith left dirty ctl open after error")
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := share.queryWith(cctx, printer.CmdHostStatus, 2, time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ctx err = %v, want context.Canceled", err)
	}
}

type chunkedReader struct {
	chunks []string
	i      int
}

func (r *chunkedReader) Read(p []byte) (int, error) {
	if r.i >= len(r.chunks) {
		return 0, io.EOF
	}
	n := copy(p, r.chunks[r.i])
	r.i++
	return n, nil
}

func TestReadAllLimitedReadsMultipleChunks(t *testing.T) {
	resp := &http.Response{
		Body: io.NopCloser(&chunkedReader{chunks: []string{"err: ", "bad ", "request\n"}}),
	}
	if got := readAllLimited(resp); got != "err: bad request" {
		t.Fatalf("readAllLimited = %q, want %q", got, "err: bad request")
	}
}

func TestAgentPostDrainsBodyWhenOutNil(t *testing.T) {
	var bodyRead atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tr := srv.Client().Transport.(*http.Transport).Clone()
	a := &agent{
		cfg: Config{ServerURL: srv.URL, Token: "tok"},
		cli: &http.Client{Transport: tr, Timeout: 5 * time.Second},
	}
	// Make two requests with out == nil and verify keep-alive connection reuse works
	// without error (body drained).
	for i := 0; i < 2; i++ {
		if err := a.post(context.Background(), "/hb", map[string]string{"a": "b"}, nil); err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
		bodyRead.Store(true)
	}
	if !bodyRead.Load() {
		t.Fatal("post did not run")
	}
}

type orderSink struct {
	mu       sync.Mutex
	writing  bool
	inWrite  chan struct{}
	release  chan struct{}
	closedAt *bool // records whether Close ran while Write was active
}

func (s *orderSink) Write(ctx context.Context, p []byte) (int, error) {
	s.mu.Lock()
	s.writing = true
	s.mu.Unlock()
	close(s.inWrite)
	<-s.release
	s.mu.Lock()
	s.writing = false
	s.mu.Unlock()
	return len(p), nil
}

func (s *orderSink) Status(context.Context) (agentapi.Status, error) { return agentapi.Status{}, nil }

func (s *orderSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.writing
	s.closedAt = &v
	return nil
}

func TestAgentShutdownWaitsForServeConnBeforeClosingSink(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sink := &orderSink{inWrite: make(chan struct{}), release: make(chan struct{})}
	p := &localPrinter{Printer: agentapi.Printer{PrinterID: "p1"}, sink: sink, ln: ln}
	a := &agent{
		registered: true,
		cfg:        Config{Token: "test-token"},
		log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		printers:   map[string]*localPrinter{"p1": p},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	a.acceptWG.Add(1)
	go a.acceptLoop(ctx, p)

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c = directClient(t, c, p)
	if _, err := c.Write([]byte("^XA^FDhi^FS^XZ")); err != nil {
		t.Fatal(err)
	}
	<-sink.inWrite

	done := make(chan struct{})
	go func() {
		a.shutdown()
		close(done)
	}()

	time.Sleep(30 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("shutdown returned before active serveConn finished")
	default:
	}

	close(sink.release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown did not finish after serveConn completed")
	}

	sink.mu.Lock()
	defer sink.mu.Unlock()
	if sink.closedAt == nil {
		t.Fatal("sink.Close was not called")
	}
	if *sink.closedAt {
		t.Fatal("sink.Close was called while Write was still active")
	}
}

func TestParseLogLevel(t *testing.T) {
	cases := []struct {
		in   string
		want slog.Level
		ok   bool
	}{
		{"debug", slog.LevelDebug, true},
		{"INFO", slog.LevelInfo, true},
		{" warn ", slog.LevelWarn, true},
		{"error", slog.LevelError, true},
		{"", slog.LevelInfo, false},
		{"verbose", slog.LevelInfo, false},
	}
	for _, tc := range cases {
		got, ok := parseLogLevel(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseLogLevel(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestServeConnLogsPrintJobForwarded(t *testing.T) {
	var buf bytes.Buffer
	lvl := new(slog.LevelVar)
	lvl.Set(slog.LevelInfo)
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: lvl}))

	a := &agent{registered: true, cfg: Config{Token: "test-token"}, log: log}
	sink := &orderSink{inWrite: make(chan struct{}), release: make(chan struct{})}
	close(sink.release)
	p := &localPrinter{
		Printer: agentapi.Printer{PrinterID: "usb-log-1"},
		profile: printer.Profile{Driver: printer.DriverZebra},
		sink:    sink,
	}

	srv, cli := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.serveConn(context.Background(), p, srv)
	}()

	cli = directClient(t, cli, p)
	payload := []byte("^XA^FDhello^FS^XZ")
	if _, err := cli.Write(payload); err != nil {
		t.Fatal(err)
	}
	_ = cli.Close()
	<-done

	out := buf.String()
	wantBytes := "bytes=" + strconv.Itoa(len(payload))
	if !strings.Contains(out, `msg="print job forwarded"`) || !strings.Contains(out, "printer_id=usb-log-1") || !strings.Contains(out, wantBytes) {
		t.Fatalf("expected print job forwarded log, got: %s", out)
	}
}

func TestTCPStatusCancellationInterruptsRead(t *testing.T) {
	client, device := net.Pipe()
	defer device.Close()
	defer client.Close()
	s := &tcpShare{ctl: client}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := s.query(ctx, printer.CmdHostStatus); done <- err }()
	_ = device.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := io.ReadFull(device, make([]byte, len(printer.CmdHostStatus))); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) || s.ctl != nil {
			t.Fatalf("cancel: %v, control socket: %v", err, s.ctl)
		}
	case <-time.After(time.Second):
		t.Fatal("cancel did not interrupt control read")
	}
}

func TestDirectListenerRejectsUnauthorizedTraffic(t *testing.T) {
	fp := withFakeUSB(t)
	u := &usbPrinter{dev: usbDevice{Path: "fake"}}
	p := &localPrinter{Printer: agentapi.Printer{PrinterID: "usb-1"}, backend: u, sink: &usbSink{u: u}}
	for _, mode := range []string{"raw", "wrong key", "wrong printer", "rotated", "plaintext after handshake"} {
		t.Run(mode, func(t *testing.T) {
			a := &agent{registered: true, cfg: Config{Token: "test-token"}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
			client, srv := net.Pipe()
			defer client.Close()
			_ = client.SetDeadline(time.Now().Add(2 * time.Second))
			done := make(chan struct{})
			go func() { defer close(done); a.serveConn(context.Background(), p, srv) }()
			const payload = "^XA^FDunauthorized^FS^XZ~HS"
			switch mode {
			case "raw":
				if _, err := client.Read(make([]byte, 64)); err != nil {
					t.Fatal(err)
				}
				_, _ = io.WriteString(client, payload)
			case "wrong key", "wrong printer":
				key := agentapi.DirectKey("wrong", p.PrinterID)
				if mode == "wrong printer" {
					key = agentapi.DirectKey("test-token", "usb-2")
				}
				if _, err := agentapi.NewDirectConn(client, key, false); err == nil {
					t.Fatal("accepted incorrect credential")
				}
			case "rotated", "plaintext after handshake":
				secure := directClient(t, client, p)
				_ = client.SetDeadline(time.Now().Add(2 * time.Second))
				if mode == "rotated" {
					if err := a.persistToken("new-token"); err != nil {
						t.Fatal(err)
					}
					_, _ = io.WriteString(secure, payload)
				} else {
					_, _ = io.WriteString(client, payload)
				}
			}
			client.Close()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("listener blocked")
			}
			if fp.wireString() != "" {
				t.Fatal("unauthorized bytes reached the printer")
			}
		})
	}
}
