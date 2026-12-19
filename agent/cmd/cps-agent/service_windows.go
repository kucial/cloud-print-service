//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// The agent runs as a LocalSystem service so it survives logoff and starts before
// anyone signs in at the packing station.
const (
	serviceName    = "cps-agent"
	serviceDisplay = "Cloud Print Service agent"
	serviceDesc    = "Makes locally attached label printers reachable by the Cloud Print Service."
	firewallRule   = "Cloud Print Service agent"
)

var errStopped = errors.New("service stopped")

func runServiceCommand(log *slog.Logger, install bool, configPath string) int {
	var err error
	if install {
		err = installService(log, configPath)
	} else {
		err = uninstallService(log)
	}
	if err != nil {
		log.Error("service command failed", "install", install, "err", err,
			"hint", "run from an elevated (Administrator) prompt")
		return 1
	}
	return 0
}

type serviceControl interface {
	Query() (svc.Status, error)
	Control(svc.Cmd) (svc.Status, error)
	Config() (mgr.Config, error)
	UpdateConfig(mgr.Config) error
	Start(...string) error
}

// Return whether we requested a stop, so a failed upgrade can restore service.
func stopService(s serviceControl) (bool, error) {
	deadline := time.Now().Add(15 * time.Second)
	requested := false
	for {
		st, err := s.Query()
		if err != nil {
			return requested, fmt.Errorf("query service while stopping: %w", err)
		}
		if st.State == svc.Stopped {
			return requested, nil
		}
		if !time.Now().Before(deadline) {
			return requested, fmt.Errorf("service did not stop in 15s (state %d)", st.State)
		}
		if !requested && st.State != svc.StartPending && st.State != svc.StopPending {
			_, err = s.Control(svc.Stop)
			switch {
			case err == nil:
				requested = true
			case errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE), errors.Is(err, windows.ERROR_SERVICE_CANNOT_ACCEPT_CTRL):
				// A state transition raced Query. Check again before continuing.
			default:
				return false, fmt.Errorf("stop service: %w", err)
			}
		}
		time.Sleep(250 * time.Millisecond)
	}
}

func updateService(s serviceControl, command string) error {
	old, err := s.Config()
	if err != nil {
		return fmt.Errorf("read existing service config: %w", err)
	}
	cfg := old
	cfg.BinaryPathName = command
	cfg.DisplayName = serviceDisplay
	cfg.Description = serviceDesc
	cfg.StartType = mgr.StartAutomatic
	cfg.DelayedAutoStart = true

	// Windows applies a changed command at the next start. Keep the old
	// process running while UpdateConfig performs its multiple SCM calls.
	restore := func(cause error, restart bool) error {
		if err := s.UpdateConfig(old); err != nil {
			return errors.Join(cause, fmt.Errorf("restore service config: %w", err))
		}
		if restart {
			if err := s.Start(); err != nil {
				return errors.Join(cause, fmt.Errorf("restart previous service: %w", err))
			}
		}
		return cause
	}
	if err := s.UpdateConfig(cfg); err != nil {
		return restore(fmt.Errorf("update existing service config: %w", err), false)
	}
	wasRunning, err := stopService(s)
	if err != nil {
		return restore(err, false)
	}
	if err := s.Start(); err != nil {
		return restore(fmt.Errorf("start updated service: %w", err), wasRunning)
	}
	return nil
}

func installService(log *slog.Logger, configPath string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	absConfig, err := filepath.Abs(configPath)
	if err != nil {
		return err
	}
	configPath = absConfig
	if _, err := os.Stat(configPath); err != nil {
		return fmt.Errorf("config %s: %w (enroll first: cps-agent -enroll <token> -config %s)", configPath, err, configPath)
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()

	var s *mgr.Service
	created := false
	if existing, err := m.OpenService(serviceName); err == nil {
		s = existing
		command := syscall.EscapeArg(exe) + " -service -config " + syscall.EscapeArg(configPath)
		if err := updateService(s, command); err != nil {
			_ = s.Close()
			return err
		}
	} else if !errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return fmt.Errorf("open existing service: %w", err)
	} else {
		s, err = m.CreateService(serviceName, exe, mgr.Config{
			DisplayName:      serviceDisplay,
			Description:      serviceDesc,
			StartType:        mgr.StartAutomatic,
			DelayedAutoStart: true, // let the network and printer drivers come up first
		}, "-service", "-config", configPath)
		if err != nil {
			if errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
				return fmt.Errorf("service %q is still being removed by Windows; close Services (services.msc) if open and retry: %w", serviceName, err)
			}
			return err
		}
		created = true
		if err := s.Start(); err != nil {
			deleteErr := s.Delete()
			_ = s.Close()
			return errors.Join(fmt.Errorf("start new service: %w", err), deleteErr)
		}
	}
	defer s.Close()

	// Configure crash recovery only after the service accepts the start.
	restart := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: 30 * time.Second}
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{restart, restart, restart}, 24*60*60); err != nil {
		log.Warn("could not set service recovery actions", "err", err)
	}

	// Replace any previous firewall rule so re-installing from a new path doesn't leave
	// duplicates or stale executable paths behind.
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+firewallRule).Run()
	if cfg, loadErr := loadConfig(configPath); loadErr == nil && !cfg.LocalQueue {
		if out, err := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
			"name="+firewallRule, "dir=in", "action=allow", "program="+exe, "enable=yes",
			"profile=domain,private").CombinedOutput(); err != nil {
			log.Warn("could not add firewall rule; the server may not reach this PC", "err", err, "output", string(out))
		}

	}
	if created {
		log.Info("service installed and started", "name", serviceName, "config", configPath, "log", serviceLogPath(configPath))
	} else {
		log.Info("service updated and restarted", "name", serviceName, "config", configPath, "log", serviceLogPath(configPath))
	}
	return nil
}

func uninstallService(log *slog.Logger) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
		return fmt.Errorf("service %q is not installed", serviceName)
	}
	if err != nil {
		return fmt.Errorf("open service for removal: %w", err)
	}
	if _, err := stopService(s); err != nil {
		_ = s.Close()
		return err
	}
	err = s.Delete()
	_ = s.Close() // release our own handle before checking for removal
	if err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return fmt.Errorf("delete service: %w", err)
	}
	if err := waitForServiceRemoval(func() error {
		chk, err := m.OpenService(serviceName)
		if err == nil {
			_ = chk.Close()
		}
		return err
	}); err != nil {
		return err
	}
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+firewallRule).Run()
	log.Info("service removed", "name", serviceName)
	return nil
}

func waitForServiceRemoval(check func() error) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := check()
		if errors.Is(err, windows.ERROR_SERVICE_DOES_NOT_EXIST) {
			return nil
		}
		if err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			return fmt.Errorf("verify service removal: %w", err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("service %q still pending deletion after 5s, close Services (services.msc) and check again", serviceName)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// runAsService hands control to the service manager and runs the agent until it is
// told to stop.
func runAsService(ctx context.Context, a *agent, log *slog.Logger) error {
	if err := svc.Run(serviceName, &handler{ctx: ctx, a: a, log: log}); err != nil {
		return err
	}
	return errStopped
}

type handler struct {
	ctx context.Context
	a   *agent
	log *slog.Logger
}

func (h *handler) Execute(_ []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()

	var wg sync.WaitGroup
	done := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done)
		h.a.Run(ctx)
	}()

	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case <-done:
			// Run returned on its own (no printers, cannot listen): report a failure so
			// the recovery actions restart us.
			h.log.Error("agent exited; the service manager will restart it")
			status <- svc.Status{State: svc.StopPending}
			return true, 1
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				status <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				h.log.Info("service stop requested")
				status <- svc.Status{State: svc.StopPending}
				cancel()
				wg.Wait()
				return false, 0
			}
		}
	}
}

// restrictToOwner limits the config — it holds the agent credential — to SYSTEM (the
// service), Administrators, and the account running the agent now. Without that last
// entry an agent enrolled from a non-elevated prompt locks itself out of the file it
// just wrote, and cannot save the credential the server exchanges on first contact.
// SIDs, not names, so it works on localized Windows too.
func restrictToOwner(path string) error {
	sddl := "D:P(A;;FA;;;SY)(A;;FA;;;BA)"
	// Use OpenProcessToken instead of GetCurrentProcessToken(): the pseudo-handle (-4)
	// was added in Windows 8 and fails with ERROR_INVALID_HANDLE on Windows 7.
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err == nil {
		defer tok.Close()
		if user, err := tok.GetTokenUser(); err == nil {
			sddl += "(A;;FA;;;" + user.User.Sid.String() + ")"
		}
	}
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil)
}
