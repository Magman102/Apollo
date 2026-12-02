package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestNewTokenFormat(t *testing.T) {
	re := regexp.MustCompile(`^[A-HJKMNP-Z2-9]{4}(-[A-HJKMNP-Z2-9]{4}){4}$`)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		tok := newToken()
		if !re.MatchString(tok) {
			t.Fatalf("bad token %q", tok)
		}
		if seen[tok] {
			t.Fatal("duplicate token")
		}
		seen[tok] = true
	}
	if normalizeToken(" k7qm-2xdp hn4r ") != "K7QM2XDPHN4R" {
		t.Fatal("normalize")
	}
}

func TestTokenAcceptedWithoutDashes(t *testing.T) {
	s, _ := NewServer(&Config{Token: "ABCD-EFGH-JKMN-PQRS-TUVW", AllowCIDRs: defaultCIDRs})
	h := s.Handler()
	for _, tok := range []string{"ABCD-EFGH-JKMN-PQRS-TUVW", "abcdefghjkmnpqrstuvw", "ABCD EFGH JKMN PQRS TUVW"} {
		req := httptest.NewRequest("GET", "/api/v1/ping", nil)
		req.RemoteAddr = "100.100.1.2:5000"
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%q: got %d", tok, w.Code)
		}
	}
}

func TestPickApolloAsset(t *testing.T) {
	r := ghRelease{TagName: "v0.4.6", Assets: []ghAsset{
		{Name: "Apollo-0.4.6-debug.exe", Size: 900},
		{Name: "source.zip", Size: 10},
		{Name: "Apollo-0.4.6.exe", Size: 500},
		{Name: "other.exe", Size: 800},
	}}
	a, err := pickApolloAsset(r)
	if err != nil || a.Name != "Apollo-0.4.6.exe" {
		t.Fatalf("got %v %v", a, err)
	}
	if _, err := pickApolloAsset(ghRelease{Assets: []ghAsset{{Name: "x.zip"}}}); err == nil {
		t.Fatal("expected error")
	}
}

func TestLatestTailscaleMSI(t *testing.T) {
	json := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("mode") == "json" {
			w.Write([]byte(`{"MSIs":{"amd64":"tailscale-setup-1.104.7-amd64.msi","arm64":"tailscale-setup-1.104.7-arm64.msi"}}`))
			return
		}
		w.WriteHeader(404)
	}))
	defer json.Close()
	n, u, err := latestTailscaleMSI(context.Background(), json.Client(), json.URL)
	if err != nil || n != "tailscale-setup-1.104.7-amd64.msi" || u != json.URL+"/"+n {
		t.Fatalf("json: %s %s %v", n, u, err)
	}

	html := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("mode") == "json" {
			w.WriteHeader(500)
			return
		}
		w.Write([]byte(`<a href="tailscale-setup-1.98.2-amd64.msi">x</a> <a href="tailscale-setup-1.104.7-amd64.msi">y</a> tailscale-setup-1.104.7-arm64.msi`))
	}))
	defer html.Close()
	n, _, err = latestTailscaleMSI(context.Background(), html.Client(), html.URL)
	if err != nil || n != "tailscale-setup-1.104.7-amd64.msi" {
		t.Fatalf("html: %s %v", n, err)
	}
}

func TestDownloadChecksum(t *testing.T) {
	body := []byte("installer bytes")
	sum := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(body) }))
	defer srv.Close()
	dir := t.TempDir()
	dst := filepath.Join(dir, "a.exe")
	if err := download(context.Background(), srv.Client(), srv.URL, dst, "sha256:"+hex.EncodeToString(sum[:]), nil); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dst); string(b) != string(body) {
		t.Fatal("content")
	}
	if err := download(context.Background(), srv.Client(), srv.URL, dst, "00"+hex.EncodeToString(sum[1:]), nil); err == nil {
		t.Fatal("expected checksum error")
	}
	if _, err := os.Stat(dst); err == nil {
		t.Fatal("bad download should be removed")
	}
	if firstHex64("  "+hex.EncodeToString(sum[:])+"  file\n") != hex.EncodeToString(sum[:]) {
		t.Fatal("firstHex64")
	}
}

func TestApolloLoginAndPair(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in map[string]string
		json.NewDecoder(r.Body).Decode(&in)
		switch r.URL.Path {
		case "/api/login":
			if in["username"] != "pcremote" || in["password"] != "pw" {
				w.WriteHeader(401)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: "auth", Value: "sess", Path: "/", Secure: true})
			w.Write([]byte(`{"status":true}`))
		case "/api/pin":
			if c, err := r.Cookie("auth"); err != nil || c.Value != "sess" {
				w.WriteHeader(401)
				return
			}
			w.Write([]byte(`{"status":` + map[bool]string{true: "true", false: "false"}[in["pin"] == "1234"] + `}`))
		}
	}))
	defer srv.Close()
	a := newApolloWeb(srv.URL)
	ctx := context.Background()
	if _, err := a.pair(ctx, "1234", "iPhone"); err != errApolloLogin {
		t.Fatalf("pair before login: %v", err)
	}
	if err := a.login(ctx, "pcremote", "bad"); err != errApolloLogin {
		t.Fatalf("bad login: %v", err)
	}
	if err := a.login(ctx, "pcremote", "pw"); err != nil {
		t.Fatal(err)
	}
	if ok, err := a.pair(ctx, "9999", "iPhone"); err != nil || ok {
		t.Fatalf("wrong pin: %v %v", ok, err)
	}
	if ok, err := a.pair(ctx, "1234", "iPhone"); err != nil || !ok {
		t.Fatalf("right pin: %v %v", ok, err)
	}
}

func TestPickHomeSubnet(t *testing.T) {
	mk := func(name, cidr string) ifaceAddr {
		ip, n, _ := net.ParseCIDR(cidr)
		n.IP = ip
		return ifaceAddr{Name: name, Net: n}
	}
	got := pickHomeSubnet([]ifaceAddr{
		mk("Windscribe IKEv2", "10.255.0.5/24"),
		mk("Tailscale", "100.101.2.3/32"),
		mk("vEthernet (WSL)", "172.20.0.1/20"),
		mk("Wi-Fi", "10.0.0.20/24"),
		mk("Ethernet", "192.168.1.42/24"),
	})
	if got != "192.168.1.0/24" {
		t.Fatalf("got %q", got)
	}
	if pickHomeSubnet([]ifaceAddr{mk("Tailscale", "100.101.2.3/32")}) != "" {
		t.Fatal("expected none")
	}
}

func TestTailscaleNameAndIP(t *testing.T) {
	var s tsStatus
	json.Unmarshal([]byte(`{"BackendState":"Running","Self":{"DNSName":"my-pc.tail1234.ts.net.","HostName":"MY-PC","TailscaleIPs":["fd7a:115c:a1e0::1","100.88.1.2"]}}`), &s)
	n, ip := s.nameAndIP()
	if n != "my-pc" || ip != "100.88.1.2" {
		t.Fatalf("%s %s", n, ip)
	}
	if !tsLoginURLRe.MatchString("To authenticate, visit:\n\n\thttps://login.tailscale.com/a/1a2b3c4d5e\n") {
		t.Fatal("login url")
	}
}
