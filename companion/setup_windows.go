//go:build windows

package main

// The one-click setup: double-click PCRemoteSetup.exe and it installs and
// connects Apollo, Tailscale and PC Remote Companion, helps with Windscribe,
// keeps the PC awake and pairs the iPhone. Every step checks what is already
// done, so running it again is safe.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
	"golang.org/x/term"
)

const apolloService = "ApolloService"

type setupState struct {
	c          *console
	ci         bool
	http       *http.Client
	apolloUser string
	apolloPass string
	madeCreds  bool
	tsName     string
	tsIP       string
	token      string
	subnet     string
	paired     bool
}

func runSetup(cfgPath string, ci bool) error {
	enableVT()
	if !isElevated() {
		if ci {
			return errors.New("needs Administrator")
		}
		return relaunchElevated()
	}
	st := &setupState{c: newConsole(), ci: ci, http: &http.Client{Timeout: 30 * time.Minute}}
	c := st.c
	if !ci {
		defer func() {
			fmt.Fprint(c.out, "\nPress Enter to close this window.")
			_, _ = c.in.ReadString('\n')
		}()
	}
	ctx := context.Background()

	fmt.Fprintf(c.out, "%s%sPC Remote setup%s %s\n", cBold, cCyan, cReset, version)
	fmt.Fprintln(c.out, "This sets up this PC so the PC Remote app on your iPhone can reach it from anywhere.")
	fmt.Fprintln(c.out, "Each step checks what's already done, so it's safe to run again.")

	const total = 7
	c.step(1, total, "Apollo (streams the screen, including the Windows sign-in screen)")
	if err := st.ensureApollo(ctx); err != nil {
		c.fail("%v", err)
		return err
	}

	c.step(2, total, "Tailscale (the private network between the phone and this PC)")
	if err := st.ensureTailscale(ctx); err != nil {
		c.fail("%v", err)
		return err
	}

	c.step(3, total, "PC Remote Companion (status, restart and files)")
	if err := st.ensureCompanion(cfgPath); err != nil {
		c.fail("%v", err)
		return err
	}

	if ci {
		// Check that the login made for Apollo's settings page works.
		if st.madeCreds {
			web := newApolloWeb("https://localhost:47990")
			var err error
			waitFor(90*time.Second, func() bool { err = web.login(ctx, st.apolloUser, st.apolloPass); return err == nil })
			if err != nil {
				c.warn("Apollo's settings page didn't accept the new login: %v", err)
			} else {
				c.ok("Signed in to Apollo's settings page with the new login")
			}
		}
		c.ok("Install steps finished (test mode stops here)")
		return nil
	}

	c.step(4, total, "Windscribe")
	st.windscribe()

	c.step(5, total, "Keep the PC on")
	st.keepAwake()

	c.step(6, total, "Pair your iPhone")
	st.pairPhone(ctx)

	c.step(7, total, "Done")
	st.summary()
	return nil
}

// ---------- Apollo ----------

func apolloDir() string { return filepath.Join(os.Getenv("ProgramFiles"), "Apollo") }
func apolloExe() string { return filepath.Join(apolloDir(), "sunshine.exe") }

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func (st *setupState) ensureApollo(ctx context.Context) error {
	c := st.c
	if exists(apolloExe()) {
		c.ok("Apollo is already installed")
	} else {
		c.info("Finding the latest Apollo release...")
		rel, asset, err := latestApolloRelease(ctx, st.http, "https://api.github.com")
		if err != nil {
			return fmt.Errorf("couldn't find Apollo's installer: %w", err)
		}
		dir, err := os.MkdirTemp("", "pcremote-setup")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		dst := filepath.Join(dir, filepath.Base(asset.Name))
		c.info("Downloading Apollo %s...", rel.TagName)
		if err := download(ctx, st.http, asset.URL, dst, asset.Digest, c.out); err != nil {
			return err
		}
		c.info("Installing Apollo (this takes a minute)...")
		ictx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ictx, dst, "/S")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("Apollo installer: %v %s", err, out)
		}
		if !waitFor(3*time.Minute, func() bool { return exists(apolloExe()) }) {
			return errors.New("Apollo didn't finish installing")
		}
		c.ok("Installed Apollo %s", rel.TagName)
	}

	// Web login for Apollo's settings page (needed to pair the phone).
	if !apolloCredsExist() {
		st.apolloUser = "pcremote"
		st.apolloPass = newToken()
		cmd := exec.Command(apolloExe(), "--creds", st.apolloUser, st.apolloPass)
		cmd.Dir = apolloDir()
		hideWindow(cmd)
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("setting Apollo's login: %v %s", err, out)
		}
		st.madeCreds = true
		c.ok("Made a login for Apollo's settings page (shown at the end)")
		if err := restartService(apolloService); err != nil {
			c.warn("Couldn't restart Apollo: %v", err)
		}
	} else if err := startService(apolloService); err != nil {
		c.warn("Couldn't start Apollo's service: %v", err)
	}
	if waitFor(60*time.Second, func() bool { ok, _ := serviceRunning(apolloService); return ok }) {
		c.ok("Apollo is running and starts with Windows")
	} else {
		return errors.New("Apollo's service isn't running")
	}
	return nil
}

func apolloCredsExist() bool {
	for _, p := range []string{
		filepath.Join(apolloDir(), "config", "sunshine_state.json"),
		filepath.Join(apolloDir(), "sunshine_state.json"),
	} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if u, _ := m["username"].(string); u != "" {
				return true
			}
		}
	}
	return false
}

// ---------- Tailscale ----------

func tailscaleExePath() string {
	return filepath.Join(os.Getenv("ProgramFiles"), "Tailscale", "tailscale.exe")
}

func tailscaleStatus() (tsStatus, error) {
	var s tsStatus
	cmd := exec.Command(tailscaleExePath(), "status", "--json")
	hideWindow(cmd)
	out, err := cmd.Output()
	if len(out) == 0 && err != nil {
		return s, err
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return s, err
	}
	return s, nil
}

func (st *setupState) ensureTailscale(ctx context.Context) error {
	c := st.c
	if exists(tailscaleExePath()) {
		c.ok("Tailscale is already installed")
	} else {
		c.info("Finding the latest Tailscale for Windows...")
		name, url, err := latestTailscaleMSI(ctx, st.http, "https://pkgs.tailscale.com/stable")
		if err != nil {
			return fmt.Errorf("couldn't find Tailscale's installer: %w", err)
		}
		sum := ""
		if t, err := getText(ctx, st.http, url+".sha256"); err == nil {
			sum = firstHex64(t)
		}
		dir, err := os.MkdirTemp("", "pcremote-setup")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		dst := filepath.Join(dir, name)
		c.info("Downloading %s...", name)
		if err := download(ctx, st.http, url, dst, sum, c.out); err != nil {
			return err
		}
		c.info("Installing Tailscale...")
		msiexec := filepath.Join(os.Getenv("SystemRoot"), "System32", "msiexec.exe")
		// TS_UNATTENDEDMODE keeps Tailscale connected at the sign-in screen.
		ictx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ictx, msiexec, "/i", dst, "/quiet", "/norestart", "TS_UNATTENDEDMODE=always")
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("Tailscale installer: %v %s", err, out)
		}
		c.ok("Installed Tailscale")
	}
	if !waitFor(90*time.Second, func() bool { _, err := tailscaleStatus(); return err == nil }) {
		return errors.New("Tailscale's service didn't start")
	}
	if st.ci {
		return nil
	}

	s, _ := tailscaleStatus()
	if s.BackendState != "Running" {
		c.info("Sign in to Tailscale in the browser window that opens.")
		c.info("Use the same account you use (or will use) in Tailscale on your iPhone.")
		if err := tailscaleLogin(c); err != nil {
			return err
		}
		if !waitFor(10*time.Minute, func() bool { s, _ = tailscaleStatus(); return s.BackendState == "Running" }) {
			return errors.New("Tailscale sign-in didn't finish; run setup again to retry")
		}
	}
	// Stay connected while Windows is at the sign-in screen.
	cmd := exec.Command(tailscaleExePath(), "set", "--unattended=true")
	hideWindow(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		c.warn("Couldn't turn on Tailscale's unattended mode: %s", strings.TrimSpace(string(out)))
		c.info("In Tailscale's tray menu, turn on Preferences > Run unattended.")
	} else {
		c.ok("Tailscale stays connected at the Windows sign-in screen")
	}
	st.tsName, st.tsIP = s.nameAndIP()
	c.ok("This PC is %s%s%s on Tailscale (%s)", cBold, st.tsName, cReset, st.tsIP)
	c.info("Turn off key expiry for it so it never drops off while you're away:")
	c.info("https://login.tailscale.com/admin/machines > ... next to %s > Disable key expiry", st.tsName)
	return nil
}

// tailscaleLogin starts Tailscale's sign-in and opens its link in the browser.
func tailscaleLogin(c *console) error {
	cmd := exec.Command(tailscaleExePath(), "login", "--timeout=10m")
	hideWindow(cmd)
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("tailscale login: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait(); pw.Close() }()
	opened := false
	sc := bufio.NewScanner(pr)
	for sc.Scan() {
		line := sc.Text()
		if u := tsLoginURLRe.FindString(line); u != "" && !opened {
			opened = true
			c.info("Opening %s", u)
			_ = exec.Command("rundll32.exe", "url.dll,FileProtocolHandler", u).Start()
		}
	}
	if err := <-done; err != nil {
		s, _ := tailscaleStatus()
		if s.BackendState != "Running" {
			return fmt.Errorf("Tailscale sign-in: %v", err)
		}
	}
	return nil
}

// ---------- Companion ----------

func (st *setupState) ensureCompanion(cfgPath string) error {
	cfg, _, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	if err := installService(cfgPath, cfg); err != nil {
		return err
	}
	st.token = cfg.Token
	st.c.ok("Installed; it starts with Windows and only answers over Tailscale")
	return nil
}

// ---------- Windscribe ----------

func (st *setupState) windscribe() {
	c := st.c
	exe := filepath.Join(os.Getenv("ProgramFiles"), "Windscribe", "Windscribe.exe")
	if !exists(exe) {
		c.ok("Windscribe isn't installed, nothing to do")
		return
	}
	st.subnet = pickHomeSubnet(localAddrs())
	c.info("Windscribe has to let Tailscale bypass the VPN, or the phone connection")
	c.info("goes the slow way. Windscribe doesn't allow this to be set for it, so:")
	c.info("1. Windscribe > Menu > Connection > Split Tunneling, choose %sExclusive%s.", cBold, cReset)
	c.info("2. Apps: add %s", filepath.Join(os.Getenv("ProgramFiles"), "Tailscale", "tailscaled.exe"))
	if st.subnet != "" {
		c.info("3. IPs & Hostnames: add %s100.64.0.0/10%s and %s%s%s (your home network).", cBold, cReset, cBold, st.subnet, cReset)
	} else {
		c.info("3. IPs & Hostnames: add %s100.64.0.0/10%s and your home network (like 192.168.1.0/24).", cBold, cReset)
	}
	c.info("4. Disconnect and reconnect Windscribe.")
	if c.yes("Open Windscribe now?", true) {
		_ = exec.Command(exe).Start()
	}
	c.ask("Press Enter when that's done")
}

// ---------- Power ----------

func (st *setupState) keepAwake() {
	c := st.c
	if !c.yes("Stop this PC from sleeping or hibernating when plugged in? (recommended)", true) {
		c.info("Skipped. The phone can't wake a sleeping PC.")
		return
	}
	pc := filepath.Join(os.Getenv("SystemRoot"), "System32", "powercfg.exe")
	ok := true
	for _, args := range [][]string{
		{"/change", "standby-timeout-ac", "0"},
		{"/change", "hibernate-timeout-ac", "0"},
	} {
		cmd := exec.Command(pc, args...)
		hideWindow(cmd)
		if err := cmd.Run(); err != nil {
			ok = false
		}
	}
	if ok {
		c.ok("Sleep is off when plugged in (the screen can still turn off)")
	} else {
		c.warn("Couldn't change it; set Settings > System > Power > Sleep to Never")
	}
	c.info("Also worth doing once: in the BIOS, set Restore on AC Power Loss to Power On.")
}

// ---------- Pairing ----------

func (st *setupState) pairPhone(ctx context.Context) {
	c := st.c
	addr := st.tsName
	if addr == "" {
		addr = st.tsIP
	}
	c.info("On the iPhone:")
	c.info("1. Open Tailscale and make sure it's connected (same account as this PC).")
	c.info("2. Open PC Remote, tap +, and enter %s%s%s (or %s).", cBold, addr, cReset, st.tsIP)
	c.info("3. It shows a 4-digit PIN. Type it here.")
	web := newApolloWeb("https://localhost:47990")
	signedIn := false
	for tries := 0; tries < 5; tries++ {
		pin := c.ask("PIN from the iPhone (or Enter to skip)")
		if pin == "" {
			c.info("Skipped. You can pair later at https://localhost:47990 (PIN page).")
			return
		}
		if !pinRe.MatchString(pin) {
			c.warn("The PIN is 4 digits.")
			continue
		}
		if !signedIn {
			if st.apolloUser == "" {
				c.info("Sign in with the login you made for Apollo's settings page.")
				st.apolloUser = c.ask("Apollo username")
				st.apolloPass = askSecret(c, "Apollo password")
			}
			if err := web.login(ctx, st.apolloUser, st.apolloPass); err != nil {
				c.warn("%v", err)
				if !st.madeCreds {
					st.apolloUser = ""
				}
				continue
			}
			signedIn = true
		}
		ok, err := web.pair(ctx, pin, "iPhone")
		if err != nil {
			c.warn("%v", err)
			continue
		}
		if ok {
			st.paired = true
			c.ok("iPhone paired. The first device paired also gets clipboard sync.")
			return
		}
		c.warn("That PIN didn't work. Make sure the phone is still showing it, then try again.")
	}
	c.info("You can pair later at https://localhost:47990 (PIN page).")
}

func askSecret(c *console, prompt string) string {
	fmt.Fprintf(c.out, "  %s› %s%s ", cBold, prompt, cReset)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(c.out)
	if err != nil {
		s, _ := c.in.ReadString('\n')
		return strings.TrimSpace(s)
	}
	return strings.TrimSpace(string(b))
}

// ---------- Summary ----------

func (st *setupState) summary() {
	c := st.c
	var lines []string
	add := func(format string, a ...any) { lines = append(lines, fmt.Sprintf(format, a...)) }
	add("PC Remote details for %s", st.tsName)
	add("")
	add("Address in the app:   %s  (or %s)", st.tsName, st.tsIP)
	add("Companion code:       %s", st.token)
	add("  In PC Remote, press and hold the PC > PC Status, and enter this code once.")
	if st.madeCreds {
		add("Apollo settings page: https://localhost:47990")
		add("  Username: %s", st.apolloUser)
		add("  Password: %s", st.apolloPass)
	}
	if !st.paired {
		add("iPhone not paired yet: pair it at https://localhost:47990 (PIN page).")
	}
	add("")
	add("Run PCRemoteSetup.exe again any time to check or repair this setup.")
	fmt.Fprintln(c.out)
	for _, l := range lines {
		fmt.Fprintln(c.out, "  "+l)
	}
	fmt.Fprintln(c.out)
	if c.yes("Save these details to a file on your Desktop?", true) {
		home, _ := os.UserHomeDir()
		p := filepath.Join(home, "Desktop", "PC Remote details.txt")
		if err := os.WriteFile(p, []byte(strings.Join(lines, "\r\n")+"\r\n"), 0o600); err != nil {
			c.warn("Couldn't save it: %v", err)
		} else {
			c.ok("Saved %s", p)
		}
	}
}

// ---------- Windows helpers ----------

func waitFor(d time.Duration, f func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if f() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(2 * time.Second)
	}
}

func startService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return err
	}
	defer s.Close()
	st, err := s.Query()
	if err == nil && st.State == svc.Running {
		return nil
	}
	return s.Start()
}

func restartService(name string) error {
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(name)
	if err != nil {
		return err
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop)
		waitFor(30*time.Second, func() bool { st, err := s.Query(); return err == nil && st.State == svc.Stopped })
	}
	return s.Start()
}

func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// relaunchElevated reopens this program with the Windows admin prompt.
func relaunchElevated() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"setup"}
	if len(os.Args) > 1 {
		args = os.Args[1:]
	}
	var quoted []string
	for _, a := range args {
		quoted = append(quoted, syscall.EscapeArg(a))
	}
	cwd, _ := os.Getwd()
	verb, _ := windows.UTF16PtrFromString("runas")
	file, _ := windows.UTF16PtrFromString(exe)
	params, _ := windows.UTF16PtrFromString(strings.Join(quoted, " "))
	dir, _ := windows.UTF16PtrFromString(cwd)
	if err := windows.ShellExecute(0, verb, file, params, dir, windows.SW_NORMAL); err != nil {
		return fmt.Errorf("setup needs administrator rights: %w", err)
	}
	return nil
}

func enableVT() {
	h := windows.Handle(os.Stdout.Fd())
	var mode uint32
	if windows.GetConsoleMode(h, &mode) == nil {
		_ = windows.SetConsoleMode(h, mode|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING)
	}
	_ = windows.SetConsoleOutputCP(65001)
}
