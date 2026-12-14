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

func stopService(s *mgr.Service) {
	// Always wait for the service to reach Stopped — even if Control(Stop) returns an
	// error because it is already StopPending or StartPending.
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop)
		for i := 0; i < 30; i++ {
			st, err = s.Query()
			if err != nil || st.State == svc.Stopped {
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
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
		stopService(s)
		cfg, err := s.Config()
		if err != nil {
			_ = s.Close()
			return fmt.Errorf("read existing service config: %w", err)
		}
		cfg.BinaryPathName = syscall.EscapeArg(exe) + " -service -config " + syscall.EscapeArg(configPath)
		cfg.DisplayName = serviceDisplay
		cfg.Description = serviceDesc
		cfg.StartType = mgr.StartAutomatic
		cfg.DelayedAutoStart = true
		if err := s.UpdateConfig(cfg); err != nil {
			_ = s.Close()
			if errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
				return fmt.Errorf("service %q is still being removed by Windows; close Services (services.msc) if open and retry: %w", serviceName, err)
			}
			return fmt.Errorf("update existing service config: %w", err)
		}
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
	}

	// The agent exits when it finds no printer (unplugged at boot); restart it so a
	// printer that comes back is picked up without a visit to the PC.
	restart := mgr.RecoveryAction{Type: mgr.ServiceRestart, Delay: 30 * time.Second}
	if err := s.SetRecoveryActions([]mgr.RecoveryAction{restart, restart, restart}, 24*60*60); err != nil {
		log.Warn("could not set service recovery actions", "err", err)
	}

	// Replace any previous firewall rule so re-installing from a new path doesn't leave
	// duplicates or stale executable paths behind.
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+firewallRule).Run()
	if out, err := exec.Command("netsh", "advfirewall", "firewall", "add", "rule",
		"name="+firewallRule, "dir=in", "action=allow", "program="+exe, "enable=yes",
		"profile=domain,private").CombinedOutput(); err != nil {
		log.Warn("could not add firewall rule; the server may not reach this PC", "err", err, "output", string(out))
	}

	if err := s.Start(); err != nil {
		if created {
			_ = s.Delete()
			_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+firewallRule).Run()
		}
		_ = s.Close()
		if created {
			return fmt.Errorf("installed but failed to start (rolled back): %w", err)
		}
		return fmt.Errorf("updated service but failed to start: %w", err)
	}
	_ = s.Close()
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
	if err != nil {
		return fmt.Errorf("service %q is not installed", serviceName)
	}

	stopService(s)
	if err := s.Delete(); err != nil {
		_ = s.Close()
		return err
	}
	// Close our handle immediately so SCM can finish removing the service entry.
	_ = s.Close()
	for i := 0; i < 20; i++ {
		chk, err := m.OpenService(serviceName)
		if err != nil {
			break
		}
		_ = chk.Close()
		time.Sleep(250 * time.Millisecond)
	}
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name="+firewallRule).Run()
	log.Info("service removed", "name", serviceName)
	return nil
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
