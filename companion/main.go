// PC Remote Companion: a small helper service that runs next to Apollo on the
// Windows PC. It gives the iPhone app PC status, restart/shutdown and file
// transfer. It only listens on the PC's Tailscale address, only accepts
// connections from Tailscale addresses, and requires a bearer token.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const version = "0.2.0"

type Root struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type Config struct {
	Port int `json:"port"`
	// Token the app must send as "Authorization: Bearer <token>".
	Token string `json:"token"`
	// Folders the app may browse, download from and upload to.
	Roots []Root `json:"roots"`
	// Source networks allowed to connect. Defaults to Tailscale's ranges.
	AllowCIDRs []string `json:"allow_cidrs"`
	// Listen address override. Empty means "the Tailscale IPv4 address".
	Listen string `json:"listen,omitempty"`
	// Allow uploads to replace existing files.
	AllowOverwrite bool `json:"allow_overwrite"`
}

var defaultCIDRs = []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"}

func defaultConfigPath() string {
	if pd := os.Getenv("ProgramData"); pd != "" {
		return filepath.Join(pd, "PCRemoteCompanion", "config.json")
	}
	return filepath.Join(os.TempDir(), "pcremote-companion", "config.json")
}

// loadConfig reads the config, creating a default one (with a fresh token)
// when it doesn't exist yet.
func loadConfig(path string) (*Config, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		cfg := &Config{Port: 47900, Token: newToken(), Roots: defaultRoots(), AllowCIDRs: defaultCIDRs}
		if err := saveConfig(path, cfg); err != nil {
			return nil, false, err
		}
		return cfg, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	cfg := &Config{}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, false, fmt.Errorf("config %s: %w", path, err)
	}
	if cfg.Port == 0 {
		cfg.Port = 47900
	}
	if len(cfg.AllowCIDRs) == 0 {
		cfg.AllowCIDRs = defaultCIDRs
	}
	if len(cfg.Token) < 16 {
		return nil, false, fmt.Errorf("config %s: token must be at least 16 characters", path)
	}
	return cfg, false, nil
}

func saveConfig(path string, cfg *Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(cfg, "", "  ")
	return os.WriteFile(path, data, 0o600)
}

// Server holds the HTTP handlers and shared state.
type Server struct {
	cfg     *Config
	nets    []*net.IPNet
	started time.Time
	mu      sync.Mutex
}

func NewServer(cfg *Config) (*Server, error) {
	s := &Server{cfg: cfg, started: time.Now()}
	for _, c := range cfg.AllowCIDRs {
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("allow_cidrs %q: %w", c, err)
		}
		s.nets = append(s.nets, n)
	}
	return s, nil
}

func (s *Server) allowedIP(remote string) bool {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range s.nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *Server) authorized(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if !strings.HasPrefix(h, p) {
		return false
	}
	got := []byte(normalizeToken(h[len(p):]))
	return subtle.ConstantTimeCompare(got, []byte(normalizeToken(s.cfg.Token))) == 1
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ping", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"ok": true, "version": version})
	})
	mux.HandleFunc("/api/v1/status", s.handleStatus)
	mux.HandleFunc("/api/v1/power", s.handlePower)
	mux.HandleFunc("/api/v1/roots", s.handleRoots)
	mux.HandleFunc("/api/v1/files", s.handleList)
	mux.HandleFunc("/api/v1/files/download", s.handleDownload)
	mux.HandleFunc("/api/v1/files/upload", s.handleUpload)
	mux.HandleFunc("/api/v1/files/mkdir", s.handleMkdir)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.allowedIP(r.RemoteAddr) {
			log.Printf("rejected %s %s from %s (not a Tailscale address)", r.Method, r.URL.Path, r.RemoteAddr)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if !s.authorized(r) {
			log.Printf("rejected %s %s from %s (bad token)", r.Method, r.URL.Path, r.RemoteAddr)
			// Slow down token guessing.
			time.Sleep(500 * time.Millisecond)
			writeErr(w, http.StatusUnauthorized, "bad token")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// listenAddr picks the address to bind: the configured override, or the
// machine's Tailscale IPv4 address. Never 0.0.0.0.
func listenAddr(cfg *Config) (string, error) {
	if cfg.Listen != "" {
		return net.JoinHostPort(cfg.Listen, fmt.Sprint(cfg.Port)), nil
	}
	ip, err := tailscaleIPv4()
	if err != nil {
		return "", err
	}
	return net.JoinHostPort(ip, fmt.Sprint(cfg.Port)), nil
}

// serve runs until ctx is cancelled. It waits for Tailscale to come up (it
// can start after us at boot) and rebinds if the Tailscale address changes.
func serve(ctx context.Context, cfg *Config) error {
	s, err := NewServer(cfg)
	if err != nil {
		return err
	}
	h := s.Handler()
	for ctx.Err() == nil {
		addr, err := listenAddr(cfg)
		if err != nil {
			log.Printf("waiting for Tailscale address: %v", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(10 * time.Second):
			}
			continue
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Printf("listen %s: %v", addr, err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(10 * time.Second):
			}
			continue
		}
		log.Printf("PC Remote Companion %s listening on %s", version, addr)
		srv := &http.Server{Handler: h, ReadHeaderTimeout: 15 * time.Second}
		done := make(chan struct{})
		go func() {
			defer close(done)
			t := time.NewTicker(30 * time.Second)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
				case <-t.C:
					if cfg.Listen != "" {
						continue
					}
					if now, err := listenAddr(cfg); err == nil && now == addr {
						continue
					}
					log.Printf("Tailscale address changed, rebinding")
				}
				sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = srv.Shutdown(sctx)
				cancel()
				return
			}
		}()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("serve: %v", err)
		}
		<-done
	}
	return nil
}

func usage() {
	fmt.Fprintf(os.Stderr, `PC Remote Companion %s

Usage:
  PCRemoteSetup.exe              (double-click) set up everything on this PC
  pcremote-companion setup       same as double-clicking
  pcremote-companion run         run in this window (for testing)
  pcremote-companion install     install and start the Windows service, add the firewall rule
  pcremote-companion uninstall   stop and remove the service and firewall rule
  pcremote-companion token       print the token to enter in the iPhone app
  pcremote-companion new-token   make a new token (the app must be updated)
  pcremote-companion version     print the version

Options:
  -config PATH   config file (default %s)
`, version, defaultConfigPath())
}

func main() {
	cfgPath := flag.String("config", defaultConfigPath(), "config file")
	flag.Usage = usage
	flag.Parse()

	if isService() {
		runService(*cfgPath)
		return
	}

	cmd := flag.Arg(0)
	if cmd == "" && runtime.GOOS == "windows" {
		// Double-clicked: run the setup wizard.
		cmd = "setup"
	}
	switch cmd {
	case "setup":
		ci := flag.Arg(1) == "--ci"
		if err := runSetup(*cfgPath, ci); err != nil {
			fmt.Fprintln(os.Stderr, "Setup failed:", err)
			os.Exit(1)
		}
	case "version":
		fmt.Println(version)
	case "run":
		cfg, created, err := loadConfig(*cfgPath)
		if err != nil {
			log.Fatal(err)
		}
		if created {
			fmt.Printf("Created %s\nToken: %s\n", *cfgPath, cfg.Token)
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := serve(ctx, cfg); err != nil {
			log.Fatal(err)
		}
	case "install":
		cfg, _, err := loadConfig(*cfgPath)
		if err != nil {
			log.Fatal(err)
		}
		if err := installService(*cfgPath, cfg); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Installed and started.\nPort: %d\nToken: %s\nConfig: %s\n", cfg.Port, cfg.Token, *cfgPath)
	case "uninstall":
		if err := uninstallService(); err != nil {
			log.Fatal(err)
		}
		fmt.Println("Removed.")
	case "token":
		cfg, _, err := loadConfig(*cfgPath)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println(cfg.Token)
	case "new-token":
		cfg, _, err := loadConfig(*cfgPath)
		if err != nil {
			log.Fatal(err)
		}
		cfg.Token = newToken()
		if err := saveConfig(*cfgPath, cfg); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("New token: %s\nRestart the service (or the PC) for it to take effect.\n", cfg.Token)
	default:
		usage()
		os.Exit(2)
	}
}
