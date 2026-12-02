package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

var cgnat = func() *net.IPNet { _, n, _ := net.ParseCIDR("100.64.0.0/10"); return n }()

// tailscaleIPv4 finds this machine's Tailscale address from its network
// interfaces, falling back to the tailscale CLI.
func tailscaleIPv4() (string, error) {
	ifs, _ := net.Interfaces()
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip4 := ipn.IP.To4(); ip4 != nil && cgnat.Contains(ip4) {
					return ip4.String(), nil
				}
			}
		}
	}
	out, err := runCmd(5*time.Second, tailscaleBinary(), "ip", "-4")
	if err == nil {
		ip := strings.TrimSpace(strings.Split(out, "\n")[0])
		if parsed := net.ParseIP(ip); parsed != nil && cgnat.Contains(parsed) {
			return ip, nil
		}
	}
	return "", errors.New("no Tailscale address yet (is Tailscale running and signed in?)")
}

func runCmd(timeout time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	out, err := cmd.Output()
	return string(out), err
}

type peerPath struct {
	Name   string `json:"name,omitempty"`
	Direct bool   `json:"direct"`
	// Endpoint used for a direct connection, or the DERP relay region.
	CurAddr string `json:"cur_addr,omitempty"`
	Relay   string `json:"relay,omitempty"`
	Known   bool   `json:"known"`
}

// tailscalePath reports whether the connection to the given peer IP is
// direct or going through a DERP relay.
func tailscalePath(remoteIP string) peerPath {
	out, err := runCmd(5*time.Second, tailscaleBinary(), "status", "--json")
	if err != nil {
		return peerPath{}
	}
	var st struct {
		Peer map[string]struct {
			HostName     string
			DNSName      string
			TailscaleIPs []string
			CurAddr      string
			Relay        string
		}
	}
	if json.Unmarshal([]byte(out), &st) != nil {
		return peerPath{}
	}
	for _, p := range st.Peer {
		for _, ip := range p.TailscaleIPs {
			if ip == remoteIP {
				return peerPath{Name: p.HostName, Direct: p.CurAddr != "", CurAddr: p.CurAddr, Relay: p.Relay, Known: true}
			}
		}
	}
	return peerPath{}
}

type gpuInfo struct {
	Name        string `json:"name"`
	TempC       int    `json:"temp_c"`
	UtilPercent int    `json:"util_percent"`
	MemUsedMB   int    `json:"mem_used_mb"`
	MemTotalMB  int    `json:"mem_total_mb"`
}

func nvidiaGPUs() []gpuInfo {
	bin := "nvidia-smi"
	if runtime.GOOS == "windows" {
		if p := os.Getenv("SystemRoot"); p != "" {
			if _, err := os.Stat(p + `\System32\nvidia-smi.exe`); err == nil {
				bin = p + `\System32\nvidia-smi.exe`
			}
		}
	}
	out, err := runCmd(5*time.Second, bin, "--query-gpu=name,temperature.gpu,utilization.gpu,memory.used,memory.total", "--format=csv,noheader,nounits")
	if err != nil {
		return nil
	}
	return parseNvidiaSMI(out)
}

func parseNvidiaSMI(out string) []gpuInfo {
	var gpus []gpuInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 5 {
			continue
		}
		n := func(s string) int { v, _ := strconv.Atoi(strings.TrimSpace(s)); return v }
		gpus = append(gpus, gpuInfo{Name: strings.TrimSpace(f[0]), TempC: n(f[1]), UtilPercent: n(f[2]), MemUsedMB: n(f[3]), MemTotalMB: n(f[4])})
	}
	return gpus
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	host, _ := os.Hostname()
	remote, _, _ := net.SplitHostPort(r.RemoteAddr)
	si := sysInfo()
	apollo, apolloErr := serviceRunning("ApolloService")
	user := consoleUser()
	resp := map[string]any{
		"version":        version,
		"hostname":       host,
		"os":             runtime.GOOS,
		"uptime_s":       si.UptimeS,
		"cpu_percent":    si.CPUPercent,
		"mem_total_mb":   si.MemTotalMB,
		"mem_used_mb":    si.MemUsedMB,
		"gpus":           nvidiaGPUs(),
		"signed_in_user": user,
		// No user in the console session means Windows is at the sign-in screen.
		"at_sign_in_screen": user == "",
		"apollo_running":    apollo && apolloErr == nil,
		"tailscale_path":    tailscalePath(remote),
		"companion_up_s":    int64(time.Since(s.started).Seconds()),
	}
	writeJSON(w, 200, resp)
}

// powerHook replaces the real power action in tests.
var powerHook func(action string, delay int) error

// handlePower: POST {"action":"restart"|"shutdown"|"cancel","delay_s":N}
func (s *Server) handlePower(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, 405, "POST only")
		return
	}
	var req struct {
		Action string `json:"action"`
		DelayS int    `json:"delay_s"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
		writeErr(w, 400, "bad JSON")
		return
	}
	if req.DelayS < 0 || req.DelayS > 3600 {
		writeErr(w, 400, "delay_s must be 0-3600")
		return
	}
	switch req.Action {
	case "restart", "shutdown", "cancel":
	default:
		writeErr(w, 400, "action must be restart, shutdown or cancel")
		return
	}
	doPower := power
	if powerHook != nil {
		doPower = powerHook
	}
	if err := doPower(req.Action, req.DelayS); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "action": req.Action, "delay_s": req.DelayS})
}

type sysStats struct {
	UptimeS    int64   `json:"uptime_s"`
	CPUPercent float64 `json:"cpu_percent"`
	MemTotalMB int64   `json:"mem_total_mb"`
	MemUsedMB  int64   `json:"mem_used_mb"`
}
