// Command cps-agent is the edge agent for label printers that are not on the network.
//
// Windows pulls documents into a durable queue and dispatches them through
// the configured spooler or direct USB backend. Other platforms serve
// printers on authenticated listeners. All agents register and heartbeat.
//
//	cpsctl agent enroll --site wh1 --id pc7-pack01        # → one-time token
//	cps-agent -config agent.json -enroll <token>
//
// The desktop build (-tags gui, shipped as cps-agent-gui.exe) needs no command line:
// double-click it, and a tray icon opens a local page that asks for the server and the
// token, then shows the agent's status.
//
// On Windows, configure windows_backend in agent.json before installing:
//
//	cps-agent.exe -enroll "<token>" -id pc7-pack01 -site wh1 -install
//	cps-agent.exe -setup -config agent.json
//	cps-agent.exe -uninstall
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// version is stamped by the build; shown in every heartbeat so the fleet view can spot
// machines that were never upgraded.
var version = "dev"

// guiMain is set by the desktop build (-tags gui): started without an action flag
// (double-clicked), the agent runs as a tray app with a local settings page instead.
var guiMain func(configPath string) int

func main() {
	var (
		configPath = flag.String("config", defaultConfigPath(), "agent config file")
		server     = flag.String("server", "", "override the server URL from config")
		enroll     = flag.String("enroll", "", "one-time enrollment token (first run only)")
		site       = flag.String("site", "", "override the site from config")
		id         = flag.String("id", "", "override the agent id (default: hostname)")
		listenBase = flag.Int("listen-base", 0, "override the first local port (default: config/base_port)")
		host       = flag.String("host", "", "override the address the server dials (default: config/host)")
		logLevel   = flag.String("log-level", "", "log level: debug, info, warn, error (default: config/log_level or info)")
		showVer    = flag.Bool("version", false, "print version and exit")
		setup      = flag.Bool("setup", false, "interactive setup for server, backend and printers")
		install    = flag.Bool("install", false, "Windows: install as a service (requires admin)")
		uninstall  = flag.Bool("uninstall", false, "Windows: remove the service")
		service    = flag.Bool("service", false, "internal: run under the Windows service manager")
	)
	flag.Parse()

	if *showVer {
		fmt.Println("cps-agent", version, runtime.GOOS, runtime.GOARCH)
		return
	}
	if guiMain != nil && *enroll == "" && !*setup && !*install && !*uninstall && !*service {
		os.Exit(guiMain(*configPath))
	}

	var logOut io.Writer = os.Stdout
	var nbLog *nonBlockingWriter
	if !*service {
		// On a console the agent must never wait for its own output: Windows pauses a
		// program's writes while text is selected in its window (one click does it), and
		// a paused log line would stop the heartbeat with it.
		disableQuickEdit()
		nbLog = newNonBlockingWriter(os.Stdout, 1024)
		logOut = nbLog
	}
	exit := func(code int) {
		if nbLog != nil {
			nbLog.Flush(500 * time.Millisecond)
		}
		os.Exit(code)
	}
	if *service {
		// Under the service manager there is no console; log next to the config instead.
		logPath := serviceLogPath(*configPath)
		_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
		f, err := openServiceLog(logPath)
		if err == nil {
			defer f.Close()
			logOut = f
		}
	}
	lvlVar := new(slog.LevelVar)
	lvlVar.Set(slog.LevelInfo)
	if *logLevel != "" {
		if lvl, ok := parseLogLevel(*logLevel); ok {
			lvlVar.Set(lvl)
		}
	} else if v := os.Getenv("CPS_AGENT_LOG_LEVEL"); v != "" {
		if lvl, ok := parseLogLevel(v); ok {
			lvlVar.Set(lvl)
		}
	}
	log := slog.New(slog.NewTextHandler(logOut, &slog.HandlerOptions{Level: lvlVar}))
	slog.SetDefault(log) // include platform USB diagnostics in the service log

	// Uninstall needs no config and no hardware. Install comes after enrollment so the
	// two can run as one step.
	if *uninstall {
		exit(runServiceCommand(log, false, *configPath))
	}

	cfg, err := loadConfig(*configPath)
	if err != nil && (!os.IsNotExist(err) || (*enroll == "" && !*install && !*setup)) {
		log.Error("cannot load config", "err", err, "hint", "run once with -enroll <token> to create it")
		exit(1)
	}
	cfg.defaults()
	if *server != "" {
		cfg.ServerURL = *server
	} else if *enroll != "" {
		if v := os.Getenv("CPS_AGENT_SERVER"); v != "" {
			cfg.ServerURL = v
		}
	}
	if *site != "" {
		cfg.Site = *site
	}
	if *id != "" {
		cfg.AgentID = *id
	}
	if *listenBase > 0 {
		cfg.BasePort = *listenBase
	}
	if *host != "" {
		cfg.Host = *host
	}
	if *logLevel != "" {
		cfg.LogLevel = *logLevel
	}
	enrollToken := *enroll
	setupChanged := false
	if *setup {
		if runtime.GOOS != "windows" {
			log.Error("interactive setup is only available on Windows")
			exit(1)
		}
		before := cfg
		choices := interactiveQueueChoices()
		usbChoices := interactiveUSBChoices()
		var setupErr error
		cfg, enrollToken, setupErr = interactiveSetup(cfg, os.Stdin, os.Stdout, choices, usbChoices, enrollToken)
		if setupErr != nil {
			log.Error("interactive setup failed", "err", setupErr)
			exit(1)
		}
		if enrollToken == "" && cfg.Token != "" && (cfg.ServerURL != before.ServerURL || cfg.AgentID != before.AgentID) {
			log.Error("a new enrollment token is required when changing the server or agent id")
			exit(1)
		}
		setupChanged = true
	}
	if runtime.GOOS == "windows" && enrollToken != "" && cfg.WindowsBackend == "" && len(cfg.WindowsQueues) == 0 {
		names := autoDiscoveredQueueNames()
		cfg.WindowsBackend = "spooler"
		for _, name := range names {
			cfg.WindowsQueues = append(cfg.WindowsQueues, windowsQueue{Name: name, Format: dualLabel})
		}
	}
	if err := cfg.validateBackend(runtime.GOOS); err != nil {
		log.Error("invalid Windows printing configuration", "err", err)
		exit(1)
	}
	if cfg.LogLevel != "" {
		if lvl, ok := parseLogLevel(cfg.LogLevel); ok {
			lvlVar.Set(lvl)
		} else {
			log.Warn("unknown log_level, keeping current level", "log_level", cfg.LogLevel)
		}
	}
	if enrollToken != "" {
		if err := cfg.enrollWith(context.Background(), enrollToken, log); err != nil {
			log.Error("enrollment failed", "err", err)
			exit(1)
		}
		if err := cfg.save(*configPath); err != nil {
			log.Error("cannot write config", "err", err)
			exit(1)
		}
		log.Info("enrolled", "agent_id", cfg.AgentID, "config", *configPath)
		setupChanged = true
	}
	if cfg.Token == "" {
		log.Error("no credential: re-run with -enroll <token>")
		exit(2)
	}
	if setupChanged && enrollToken == "" {
		if err := cfg.save(*configPath); err != nil {
			log.Error("cannot write config", "err", err)
			exit(1)
		}
		log.Info("saved interactive setup", "config", *configPath)
	}
	if *install {
		exit(runServiceCommand(log, true, *configPath))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	a, err := newAgent(cfg, *configPath, log)
	if err != nil {
		log.Error("startup failed", "err", err)
		exit(1)
	}

	if *service {
		// Windows SCM entry point: the real work happens in Run so the service control
		// handler can report status instead of just starting a goroutine.
		if err := runAsService(ctx, a, log); err != nil && err != errStopped {
			log.Error("service failed", "err", err)
			exit(1)
		}
		return
	}

	a.Run(ctx)
	log.Info("agent stopped")
	if nbLog != nil {
		nbLog.Flush(500 * time.Millisecond)
	}
}

func defaultConfigPath() string {
	if v := os.Getenv("CPS_AGENT_CONFIG"); v != "" {
		return v
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("ProgramData"), "cps-agent", "agent.json")
	}
	return "/etc/cps-agent/agent.json"
}

func serviceLogPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "agent.log")
}

// maxServiceLog caps the service log; one previous file is kept as agent.log.1.
const maxServiceLog = 10 << 20

// rotatingLogFile appends to a log file and rotates to <path>.1 at runtime whenever
// maxBytes is reached. When crlf is true (Windows), bare \n is normalized to \r\n so
// legacy Windows 7 Notepad renders one log entry per line.
type rotatingLogFile struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	crlf     bool
	f        *os.File
	size     int64
}

func openServiceLog(path string) (*rotatingLogFile, error) {
	return openRotatingLog(path, maxServiceLog, runtime.GOOS == "windows")
}

func openRotatingLog(path string, maxBytes int64, crlf bool) (*rotatingLogFile, error) {
	if fi, err := os.Stat(path); err == nil && maxBytes > 0 && fi.Size() > maxBytes {
		_ = os.Remove(path + ".1")
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	var size int64
	if fi, err := f.Stat(); err == nil {
		size = fi.Size()
	}
	return &rotatingLogFile{path: path, maxBytes: maxBytes, crlf: crlf, f: f, size: size}, nil
}

func (r *rotatingLogFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return 0, os.ErrClosed
	}
	out := p
	if r.crlf {
		out = toCRLF(p)
	}
	if r.maxBytes > 0 && r.size > 0 && r.size+int64(len(out)) > r.maxBytes {
		if err := r.rotateLocked(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(out)
	r.size += int64(n)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (r *rotatingLogFile) rotateLocked() error {
	_ = r.f.Close()
	r.f = nil
	_ = os.Remove(r.path + ".1")
	_ = os.Rename(r.path, r.path+".1")
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	r.f = f
	r.size = 0
	return nil
}

func (r *rotatingLogFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// toCRLF converts bare LF (\n) to CRLF (\r\n) without doubling existing \r\n.
func toCRLF(p []byte) []byte {
	s := strings.ReplaceAll(string(p), "\r\n", "\n")
	return []byte(strings.ReplaceAll(s, "\n", "\r\n"))
}

// nonBlockingWriter hands lines to a background writer and drops them, rather than
// waiting, when that writer is stuck. Losing log lines is better than losing heartbeats.
type nonBlockingWriter struct {
	lines   chan []byte
	flush   chan chan struct{}
	dropped atomic.Int64
}

func newNonBlockingWriter(w io.Writer, buffer int) *nonBlockingWriter {
	nb := &nonBlockingWriter{
		lines: make(chan []byte, buffer),
		flush: make(chan chan struct{}, 1),
	}
	drain := func(line []byte) {
		if n := nb.dropped.Swap(0); n > 0 {
			fmt.Fprintf(w, "(%d log lines dropped while the console was paused)\n", n)
		}
		_, _ = w.Write(line)
	}
	go func() {
		for {
			select {
			case line := <-nb.lines:
				drain(line)
			case ack := <-nb.flush:
				for {
					select {
					case line := <-nb.lines:
						drain(line)
					default:
						close(ack)
						goto next
					}
				}
			next:
			}
		}
	}()
	return nb
}

func (nb *nonBlockingWriter) Write(p []byte) (int, error) {
	line := append([]byte(nil), p...) // slog reuses its buffer
	select {
	case nb.lines <- line:
	default:
		nb.dropped.Add(1)
	}
	return len(p), nil
}

// Flush drains queued log lines up to timeout so short-lived CLI commands (such as
// -enroll errors) do not exit before printing their final error message. Safe to call
// concurrently with Write() and safe to call more than once.
func (nb *nonBlockingWriter) Flush(timeout time.Duration) {
	ack := make(chan struct{})
	select {
	case nb.flush <- ack:
	case <-time.After(timeout):
		return
	}
	select {
	case <-ack:
	case <-time.After(timeout):
	}
}
