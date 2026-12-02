package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const tok = "0123456789abcdef0123456789abcdef"

func newTestServer(t *testing.T) (*Server, string) {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "hello.txt"), []byte("hello world"), 0o644)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	cfg := &Config{Port: 1, Token: tok, Roots: []Root{{Name: "Desktop", Path: dir}}, AllowCIDRs: defaultCIDRs}
	s, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func do(t *testing.T, s *Server, method, url string, body io.Reader, remote, token string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, url, body)
	req.RemoteAddr = remote
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, req)
	return w
}

const ts = "100.101.102.103:5555"

func TestRejectsNonTailscaleAndBadToken(t *testing.T) {
	s, _ := newTestServer(t)
	if w := do(t, s, "GET", "/api/v1/ping", nil, "192.168.1.5:1", tok); w.Code != 403 {
		t.Fatalf("LAN address: got %d", w.Code)
	}
	if w := do(t, s, "GET", "/api/v1/ping", nil, "8.8.8.8:1", tok); w.Code != 403 {
		t.Fatalf("internet address: got %d", w.Code)
	}
	if w := do(t, s, "GET", "/api/v1/ping", nil, ts, "wrong"); w.Code != 401 {
		t.Fatalf("bad token: got %d", w.Code)
	}
	if w := do(t, s, "GET", "/api/v1/ping", nil, ts, tok); w.Code != 200 {
		t.Fatalf("good: got %d", w.Code)
	}
	if w := do(t, s, "GET", "/api/v1/ping", nil, "[fd7a:115c:a1e0::1]:1", tok); w.Code != 200 {
		t.Fatalf("tailscale v6: got %d", w.Code)
	}
}

func TestListAndDownloadWithRange(t *testing.T) {
	s, _ := newTestServer(t)
	w := do(t, s, "GET", "/api/v1/files?root=Desktop&path=", nil, ts, tok)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello.txt") || !strings.Contains(w.Body.String(), `"sub"`) {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	w = do(t, s, "GET", "/api/v1/files/download?root=Desktop&path=hello.txt", nil, ts, tok, "Range", "bytes=6-")
	if w.Code != 206 || w.Body.String() != "world" {
		t.Fatalf("range download: %d %q", w.Code, w.Body)
	}
}

func TestPathEscape(t *testing.T) {
	s, dir := newTestServer(t)
	outside := filepath.Join(filepath.Dir(dir), "secret.txt")
	os.WriteFile(outside, []byte("x"), 0o644)
	defer os.Remove(outside)
	for _, p := range []string{"../secret.txt", "..%2Fsecret.txt", "sub/../../secret.txt", `..\secret.txt`} {
		w := do(t, s, "GET", "/api/v1/files/download?root=Desktop&path="+p, nil, ts, tok)
		if w.Code == 200 && w.Body.String() == "x" {
			t.Fatalf("escaped with %q", p)
		}
	}
	// Symlink pointing out of the root.
	if err := os.Symlink(filepath.Dir(dir), filepath.Join(dir, "link")); err == nil {
		w := do(t, s, "GET", "/api/v1/files/download?root=Desktop&path=link/secret.txt", nil, ts, tok)
		if w.Code == 200 {
			t.Fatalf("escaped through symlink")
		}
	}
	if w := do(t, s, "GET", "/api/v1/files?root=Nope", nil, ts, tok); w.Code != 404 {
		t.Fatalf("unknown root: %d", w.Code)
	}
}

func TestResumableUpload(t *testing.T) {
	s, dir := newTestServer(t)
	u := "/api/v1/files/upload?root=Desktop&path=sub/new.bin"
	if w := do(t, s, "PUT", u+"&offset=0", strings.NewReader("abcdef"), ts, tok); w.Code != 200 {
		t.Fatalf("chunk1: %d %s", w.Code, w.Body)
	}
	w := do(t, s, "GET", u, nil, ts, tok)
	var st struct{ Received int64 }
	json.Unmarshal(w.Body.Bytes(), &st)
	if st.Received != 6 {
		t.Fatalf("received %d", st.Received)
	}
	// Resend overlapping chunk from 4 (as after a dropped connection).
	if w := do(t, s, "PUT", u+"&offset=4", strings.NewReader("EFGH"), ts, tok); w.Code != 200 {
		t.Fatalf("chunk2: %d", w.Code)
	}
	if w := do(t, s, "PUT", u+"&offset=99", strings.NewReader("x"), ts, tok); w.Code != 416 {
		t.Fatalf("gap: %d", w.Code)
	}
	if w := do(t, s, "POST", u+"&finish=1", nil, ts, tok); w.Code != 200 {
		t.Fatalf("finish: %d %s", w.Code, w.Body)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "sub", "new.bin"))
	if !bytes.Equal(got, []byte("abcdEFGH")) {
		t.Fatalf("content %q", got)
	}
	// No overwrite by default.
	if w := do(t, s, "PUT", u+"&offset=0", strings.NewReader("z"), ts, tok); w.Code != 409 {
		t.Fatalf("overwrite: %d", w.Code)
	}
}

func TestPowerValidation(t *testing.T) {
	s, _ := newTestServer(t)
	var got string
	powerHook = func(a string, d int) error { got = a; return nil }
	defer func() { powerHook = nil }()
	if w := do(t, s, "POST", "/api/v1/power", strings.NewReader(`{"action":"format c:"}`), ts, tok); w.Code != 400 {
		t.Fatalf("bad action: %d", w.Code)
	}
	if w := do(t, s, "POST", "/api/v1/power", strings.NewReader(`{"action":"sleep"}`), ts, tok); w.Code != 400 {
		t.Fatalf("sleep should be refused: %d", w.Code)
	}
	if w := do(t, s, "GET", "/api/v1/power", nil, ts, tok); w.Code != 405 {
		t.Fatalf("GET power: %d", w.Code)
	}
	if w := do(t, s, "POST", "/api/v1/power", strings.NewReader(`{"action":"restart","delay_s":5}`), ts, tok); w.Code != 200 || got != "restart" {
		t.Fatalf("restart: %d %q", w.Code, got)
	}
}

func TestStatusAndNvidiaParse(t *testing.T) {
	s, _ := newTestServer(t)
	w := do(t, s, "GET", "/api/v1/status", nil, ts, tok)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"tailscale_path"`) {
		t.Fatalf("status: %d %s", w.Code, w.Body)
	}
	g := parseNvidiaSMI("NVIDIA GeForce RTX 3090, 54, 12, 2048, 24576\n")
	if len(g) != 1 || g[0].TempC != 54 || g[0].MemTotalMB != 24576 {
		t.Fatalf("parse: %+v", g)
	}
}

func TestConfigCreatedWithToken(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c", "config.json")
	cfg, created, err := loadConfig(p)
	if err != nil || !created || len(normalizeToken(cfg.Token)) < 20 || cfg.Port != 47900 {
		t.Fatalf("%v %v %+v", err, created, cfg)
	}
	cfg2, created2, _ := loadConfig(p)
	if created2 || cfg2.Token != cfg.Token {
		t.Fatal("token changed on reload")
	}
	_ = http.StatusOK
}
