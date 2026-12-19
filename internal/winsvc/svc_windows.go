//go:build windows

package winsvc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/eventlog"
	"golang.org/x/sys/windows/svc/mgr"
)

// Supported reports whether service management exists on this platform.
const Supported = true

// IsService reports whether the process was started by the service control manager.
func IsService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

type handler struct {
	run func(ctx context.Context) error
}

func (h *handler) Execute(_ []string, req <-chan svc.ChangeRequest, st chan<- svc.Status) (bool, uint32) {
	const accepted = svc.AcceptStop | svc.AcceptShutdown
	st <- svc.Status{State: svc.StartPending}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.run(ctx) }()
	st <- svc.Status{State: svc.Running, Accepts: accepted}
	for {
		select {
		case err := <-done:
			// Roles exited on their own: report failure so recovery actions fire.
			st <- svc.Status{State: svc.StopPending}
			if err != nil {
				return true, 1
			}
			return false, 0
		case c := <-req:
			switch c.Cmd {
			case svc.Interrogate:
				st <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				st <- svc.Status{State: svc.StopPending, WaitHint: 60000}
				cancel()
				<-done
				return false, 0
			}
		}
	}
}

// RunService runs run under the service control manager until it is stopped.
// run must return after ctx is cancelled.
func RunService(run func(ctx context.Context) error) error {
	return svc.Run(ServiceName, &handler{run: run})
}

// InstallOptions configure service registration.
type InstallOptions struct {
	Exe        string // absolute path of meridian.exe
	ConfigPath string
	Account    string // empty = LocalSystem
	Password   string
}

// Install registers (or updates) the service: automatic delayed start,
// restart on failure. Idempotent, so repair can re-run it.
func Install(o InstallOptions) error {
	if !filepath.IsAbs(o.Exe) || !filepath.IsAbs(o.ConfigPath) {
		return errors.New("service executable and configuration paths must be absolute")
	}
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to service manager: %w", err)
	}
	defer m.Disconnect()
	args := []string{"service", "run", "--config", o.ConfigPath}
	cfg := mgr.Config{
		DisplayName: DisplayName, Description: Description,
		StartType: mgr.StartAutomatic, DelayedAutoStart: true,
		ServiceStartName: o.Account, Password: o.Password,
	}
	s, err := m.OpenService(ServiceName)
	if err == nil {
		defer s.Close()
		// Start from the current configuration: UpdateConfig passes every
		// field to ChangeServiceConfig, and a zero ServiceType (which only
		// CreateService defaults) fails with "The parameter is incorrect".
		cur, err := s.Config()
		if err != nil {
			return fmt.Errorf("read service config: %w", err)
		}
		cur.BinaryPathName = quoteCmd(append([]string{o.Exe}, args...))
		cur.DisplayName, cur.Description = DisplayName, Description
		cur.StartType, cur.DelayedAutoStart = mgr.StartAutomatic, true
		cur.Password = o.Password // empty: unchanged
		if o.Account != "" {
			cur.ServiceStartName = o.Account
		}
		if err := s.UpdateConfig(cur); err != nil {
			return fmt.Errorf("update service: %w", err)
		}
	} else {
		s, err = m.CreateService(ServiceName, o.Exe, cfg, args...)
		if err != nil {
			return fmt.Errorf("create service: %w", err)
		}
		defer s.Close()
	}
	actions := []mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 2 * time.Minute},
	}
	if err := s.SetRecoveryActions(actions, 86400); err != nil {
		return fmt.Errorf("set recovery actions: %w", err)
	}
	// Event log source is best effort: the file log is authoritative.
	_ = eventlog.InstallAsEventCreate(ServiceName, eventlog.Info|eventlog.Warning|eventlog.Error)
	return nil
}

func quoteCmd(a []string) string {
	s := ""
	for i, v := range a {
		if i > 0 {
			s += " "
		}
		s += windows.EscapeArg(v)
	}
	return s
}

// Uninstall stops and removes the service. A missing service is not an error.
func Uninstall() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return nil
	}
	defer s.Close()
	_ = stop(s, 60*time.Second)
	if err := s.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return fmt.Errorf("delete service: %w", err)
	}
	_ = eventlog.Remove(ServiceName)
	return nil
}

// Start starts the service and waits until it is running.
func Start() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return fmt.Errorf("open service: %w", err)
	}
	defer s.Close()
	if err := s.Start(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_ALREADY_RUNNING) {
		return err
	}
	return waitState(s, svc.Running, 30*time.Second)
}

// Stop stops the service and waits for it. A missing service is not an error.
func Stop() error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return nil
	}
	defer s.Close()
	return stop(s, 60*time.Second)
}

func stop(s *mgr.Service, timeout time.Duration) error {
	st, err := s.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Stopped {
		return nil
	}
	if _, err := s.Control(svc.Stop); err != nil && !errors.Is(err, windows.ERROR_SERVICE_NOT_ACTIVE) {
		return err
	}
	return waitState(s, svc.Stopped, timeout)
}

func waitState(s *mgr.Service, want svc.State, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		st, err := s.Query()
		if err != nil {
			return err
		}
		if st.State == want {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timed out waiting for service state %d (now %d)", want, st.State)
		}
		time.Sleep(300 * time.Millisecond)
	}
}

// Status returns "running", "stopped", ... or "not installed".
func Status() (string, error) {
	m, err := mgr.Connect()
	if err != nil {
		return "", err
	}
	defer m.Disconnect()
	s, err := m.OpenService(ServiceName)
	if err != nil {
		return "not installed", nil
	}
	defer s.Close()
	st, err := s.Query()
	if err != nil {
		return "", err
	}
	names := map[svc.State]string{svc.Stopped: "stopped", svc.StartPending: "start pending", svc.StopPending: "stop pending",
		svc.Running: "running", svc.ContinuePending: "continue pending", svc.PausePending: "pause pending", svc.Paused: "paused"}
	return names[st.State], nil
}

// ProtectDir restricts dir (recursively inherited) to SYSTEM, Administrators
// and any extra SIDs, removing inherited access such as Users. SIDs are used
// rather than names so it works on every Windows language.
func ProtectDir(dir string, extraSIDs ...string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	args := []string{dir, "/inheritance:r", "/grant:r", "*S-1-5-18:(OI)(CI)F", "/grant:r", "*S-1-5-32-544:(OI)(CI)F"}
	for _, sid := range extraSIDs {
		args = append(args, "/grant:r", "*"+sid+":(OI)(CI)F")
	}
	out, err := exec.Command("icacls.exe", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("icacls %s: %w: %s", dir, err, out)
	}
	return nil
}
