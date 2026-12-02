//go:build windows

package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

const (
	serviceName    = "PCRemoteCompanion"
	serviceDisplay = "PC Remote Companion"
	firewallRule   = "PC Remote Companion (Tailscale only)"
)

func tailscaleBinary() string {
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)"} {
		if pf := os.Getenv(env); pf != "" {
			p := filepath.Join(pf, "Tailscale", "tailscale.exe")
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	return "tailscale.exe"
}

func hideWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

var (
	kernel32           = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes = kernel32.NewProc("GetSystemTimes")
	procGetTickCount64 = kernel32.NewProc("GetTickCount64")
	procGlobalMemEx    = kernel32.NewProc("GlobalMemoryStatusEx")
	wtsapi32           = windows.NewLazySystemDLL("wtsapi32.dll")
	procWTSQuery       = wtsapi32.NewProc("WTSQuerySessionInformationW")
	procWTSFree        = wtsapi32.NewProc("WTSFreeMemory")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func ftU64(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }

func systemTimes() (idle, total uint64, ok bool) {
	var i, k, u windows.Filetime
	r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&i)), uintptr(unsafe.Pointer(&k)), uintptr(unsafe.Pointer(&u)))
	if r == 0 {
		return 0, 0, false
	}
	// Kernel time includes idle time.
	return ftU64(i), ftU64(k) + ftU64(u), true
}

func sysInfo() sysStats {
	var st sysStats
	ticks, _, _ := procGetTickCount64.Call()
	st.UptimeS = int64(ticks / 1000)

	var m memoryStatusEx
	m.Length = uint32(unsafe.Sizeof(m))
	if r, _, _ := procGlobalMemEx.Call(uintptr(unsafe.Pointer(&m))); r != 0 {
		st.MemTotalMB = int64(m.TotalPhys >> 20)
		st.MemUsedMB = int64((m.TotalPhys - m.AvailPhys) >> 20)
	}

	if i1, t1, ok := systemTimes(); ok {
		time.Sleep(250 * time.Millisecond)
		if i2, t2, ok := systemTimes(); ok && t2 > t1 {
			busy := float64((t2-t1)-(i2-i1)) / float64(t2-t1) * 100
			st.CPUPercent = float64(int(busy*10)) / 10
		}
	}
	return st
}

// consoleUser returns the user signed in to the physical console session,
// or "" when Windows is at the sign-in screen.
func consoleUser() string {
	sid := windows.WTSGetActiveConsoleSessionId()
	if sid == 0xFFFFFFFF {
		return ""
	}
	var buf *uint16
	var n uint32
	const WTSUserName = 5
	r, _, _ := procWTSQuery.Call(0, uintptr(sid), WTSUserName, uintptr(unsafe.Pointer(&buf)), uintptr(unsafe.Pointer(&n)))
	if r == 0 || buf == nil {
		return ""
	}
	defer procWTSFree.Call(uintptr(unsafe.Pointer(buf)))
	return windows.UTF16PtrToString(buf)
}

func serviceRunning(name string) (bool, error) {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return false, err
	}
	defer windows.CloseServiceHandle(scm)
	n, _ := windows.UTF16PtrFromString(name)
	h, err := windows.OpenService(scm, n, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return false, err
	}
	defer windows.CloseServiceHandle(h)
	var s windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(h, &s); err != nil {
		return false, err
	}
	return s.CurrentState == windows.SERVICE_RUNNING, nil
}

func power(action string, delay int) error {
	shutdown := filepath.Join(os.Getenv("SystemRoot"), "System32", "shutdown.exe")
	var args []string
	switch action {
	case "restart":
		// With a delay above 0, shutdown.exe force-closes apps (/f is implied),
		// so a stuck app can't block a remote restart.
		if delay < 1 {
			delay = 1
		}
		args = []string{"/r", "/t", fmt.Sprint(delay), "/d", "p:0:0", "/c", "Restart requested from PC Remote"}
	case "shutdown":
		if delay < 1 {
			delay = 1
		}
		args = []string{"/s", "/t", fmt.Sprint(delay), "/d", "p:0:0", "/c", "Shutdown requested from PC Remote"}
	case "cancel":
		args = []string{"/a"}
	case "sleep":
		// Sleep is refused on purpose: without a wake device at home the PC
		// could not be woken from abroad.
		return fmt.Errorf("sleep is disabled on this PC")
	default:
		return fmt.Errorf("unknown action %q", action)
	}
	cmd := exec.Command(shutdown, args...)
	hideWindow(cmd)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	log.Printf("power action %s (delay %ds)", action, delay)
	return nil
}

func defaultRoots() []Root {
	var roots []Root
	add := func(name string, id *windows.KNOWNFOLDERID) {
		if p, err := windows.KnownFolderPath(id, 0); err == nil {
			roots = append(roots, Root{Name: name, Path: p})
		}
	}
	add("Desktop", windows.FOLDERID_Desktop)
	add("Documents", windows.FOLDERID_Documents)
	add("Downloads", windows.FOLDERID_Downloads)
	return roots
}

// ---- Windows service plumbing ----

func isService() bool {
	ok, err := svc.IsWindowsService()
	return err == nil && ok
}

type handler struct{ cfgPath string }

func (h *handler) Execute(args []string, req <-chan svc.ChangeRequest, status chan<- svc.Status) (bool, uint32) {
	status <- svc.Status{State: svc.StartPending}
	cfg, _, err := loadConfig(h.cfgPath)
	if err != nil {
		log.Printf("config: %v", err)
		return true, 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = serve(ctx, cfg); close(done) }()
	status <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for c := range req {
		switch c.Cmd {
		case svc.Interrogate:
			status <- c.CurrentStatus
		case svc.Stop, svc.Shutdown:
			status <- svc.Status{State: svc.StopPending}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
			}
			return false, 0
		}
	}
	cancel()
	return false, 0
}

func runService(cfgPath string) {
	logPath := filepath.Join(filepath.Dir(cfgPath), "companion.log")
	if info, err := os.Stat(logPath); err == nil && info.Size() > 5<<20 {
		_ = os.Rename(logPath, logPath+".old")
	}
	if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		log.SetOutput(io.MultiWriter(f))
	}
	if err := svc.Run(serviceName, &handler{cfgPath: cfgPath}); err != nil {
		log.Printf("service: %v", err)
	}
}

func installService(cfgPath string, cfg *Config) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	dir := filepath.Join(os.Getenv("ProgramFiles"), "PCRemoteCompanion")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("%v (run this from an Administrator terminal)", err)
	}
	exe := filepath.Join(dir, "pcremote-companion.exe")

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("%v (run this from an Administrator terminal)", err)
	}
	defer m.Disconnect()

	// Stop an older copy so its exe can be replaced.
	if s, err := m.OpenService(serviceName); err == nil {
		_, _ = s.Control(svc.Stop)
		time.Sleep(2 * time.Second)
		s.Close()
	}
	if !sameFile(src, exe) {
		if err := copyFile(src, exe); err != nil {
			return err
		}
	}

	s, err := m.OpenService(serviceName)
	if err != nil {
		s, err = m.CreateService(serviceName, exe, mgr.Config{
			DisplayName: serviceDisplay,
			Description: "Status, restart and file transfer for the PC Remote iPhone app. Listens on the Tailscale address only.",
			StartType:   mgr.StartAutomatic,
		}, "-config", cfgPath)
		if err != nil {
			return err
		}
	}
	defer s.Close()
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 60 * time.Second},
	}, 86400)

	netsh := filepath.Join(os.Getenv("SystemRoot"), "System32", "netsh.exe")
	_ = exec.Command(netsh, "advfirewall", "firewall", "delete", "rule", "name="+firewallRule).Run()
	out, err := exec.Command(netsh, "advfirewall", "firewall", "add", "rule",
		"name="+firewallRule, "dir=in", "action=allow", "protocol=TCP",
		fmt.Sprintf("localport=%d", cfg.Port), "remoteip=100.64.0.0/10",
		"program="+exe, "profile=any").CombinedOutput()
	if err != nil {
		return fmt.Errorf("firewall rule: %v: %s", err, out)
	}

	if err := s.Start(); err != nil {
		return fmt.Errorf("start: %w", err)
	}
	return nil
}

func uninstallService() error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("%v (run this from an Administrator terminal)", err)
	}
	defer m.Disconnect()
	if s, err := m.OpenService(serviceName); err == nil {
		_, _ = s.Control(svc.Stop)
		time.Sleep(2 * time.Second)
		if err := s.Delete(); err != nil {
			s.Close()
			return err
		}
		s.Close()
	}
	netsh := filepath.Join(os.Getenv("SystemRoot"), "System32", "netsh.exe")
	_ = exec.Command(netsh, "advfirewall", "firewall", "delete", "rule", "name="+firewallRule).Run()
	return nil
}

func sameFile(a, b string) bool {
	ia, err1 := os.Stat(a)
	ib, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(ia, ib)
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
