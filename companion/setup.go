package main

// Shared, testable pieces of the one-click setup (PCRemoteSetup.exe). The
// Windows-only steps live in setup_windows.go.

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

const userAgent = "PCRemoteSetup/" + version

// ---------- companion code (token) ----------

// Letters and digits that can't be mixed up when typed on a phone.
const tokenAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"

// newToken makes a companion code like "K7QM-2XDP-HN4R-WZ8A-T3FB"
// (20 characters, about 99 bits).
func newToken() string {
	var groups []string
	for g := 0; g < 5; g++ {
		var b strings.Builder
		for i := 0; i < 4; i++ {
			n, err := rand.Int(rand.Reader, big.NewInt(int64(len(tokenAlphabet))))
			if err != nil {
				panic(err)
			}
			b.WriteByte(tokenAlphabet[n.Int64()])
		}
		groups = append(groups, b.String())
	}
	return strings.Join(groups, "-")
}

// normalizeToken lets the code be typed with or without dashes or spaces and
// in any case.
func normalizeToken(s string) string {
	s = strings.ToUpper(strings.TrimSpace(s))
	return strings.NewReplacer("-", "", " ", "").Replace(s)
}

// ---------- downloads ----------

type ghAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

type ghRelease struct {
	TagName string    `json:"tag_name"`
	Assets  []ghAsset `json:"assets"`
}

// pickApolloAsset finds the Windows installer in an Apollo release.
func pickApolloAsset(r ghRelease) (ghAsset, error) {
	var cands []ghAsset
	for _, a := range r.Assets {
		n := strings.ToLower(a.Name)
		if !strings.HasSuffix(n, ".exe") || strings.Contains(n, "debug") || strings.Contains(n, "symbol") {
			continue
		}
		cands = append(cands, a)
	}
	if len(cands) == 0 {
		return ghAsset{}, fmt.Errorf("release %s has no Windows installer", r.TagName)
	}
	// Prefer one that names Apollo, then the largest.
	sort.SliceStable(cands, func(i, j int) bool {
		ai := strings.Contains(strings.ToLower(cands[i].Name), "apollo")
		aj := strings.Contains(strings.ToLower(cands[j].Name), "apollo")
		if ai != aj {
			return ai
		}
		return cands[i].Size > cands[j].Size
	})
	return cands[0], nil
}

func getJSON(ctx context.Context, c *http.Client, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v)
}

func getText(ctx context.Context, c *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return string(b), err
}

func latestApolloRelease(ctx context.Context, c *http.Client, apiBase string) (ghRelease, ghAsset, error) {
	var r ghRelease
	if err := getJSON(ctx, c, apiBase+"/repos/ClassicOldSong/Apollo/releases/latest", &r); err != nil {
		return r, ghAsset{}, err
	}
	a, err := pickApolloAsset(r)
	return r, a, err
}

var tsMSIRe = regexp.MustCompile(`tailscale-setup-(\d+\.\d+\.\d+)-amd64\.msi`)

// latestTailscaleMSI returns the file name and URL of the current 64-bit
// Tailscale MSI from Tailscale's package server.
func latestTailscaleMSI(ctx context.Context, c *http.Client, base string) (string, string, error) {
	base = strings.TrimRight(base, "/")
	var j struct {
		MSIs map[string]string `json:"MSIs"`
	}
	if err := getJSON(ctx, c, base+"/?mode=json", &j); err == nil {
		if n := j.MSIs["amd64"]; tsMSIRe.MatchString(n) {
			return n, base + "/" + n, nil
		}
	}
	page, err := getText(ctx, c, base+"/")
	if err != nil {
		return "", "", err
	}
	var best string
	var bestV []int
	for _, m := range tsMSIRe.FindAllStringSubmatch(page, -1) {
		v := parseVersion(m[1])
		if best == "" || versionLess(bestV, v) {
			best, bestV = m[0], v
		}
	}
	if best == "" {
		return "", "", errors.New("no Tailscale MSI found on the download page")
	}
	return best, base + "/" + best, nil
}

func parseVersion(s string) []int {
	var v []int
	for _, p := range strings.Split(s, ".") {
		n := 0
		fmt.Sscanf(p, "%d", &n)
		v = append(v, n)
	}
	return v
}

func versionLess(a, b []int) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}

// download saves url to dst and checks its SHA-256 when one is given.
func download(ctx context.Context, c *http.Client, url, dst, wantSHA256 string, progress io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("download %s: HTTP %d", url, resp.StatusCode)
	}
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	h := sha256.New()
	var done int64
	lastMB := int64(-1)
	buf := make([]byte, 256<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				f.Close()
				return err
			}
			h.Write(buf[:n])
			done += int64(n)
			if progress != nil && done>>22 != lastMB { // every 4 MB
				lastMB = done >> 22
				if resp.ContentLength > 0 {
					fmt.Fprintf(progress, "\r    %d%%  ", done*100/resp.ContentLength)
				} else {
					fmt.Fprintf(progress, "\r    %d MB  ", done>>20)
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			return rerr
		}
	}
	if progress != nil {
		fmt.Fprint(progress, "\r            \r")
	}
	if err := f.Close(); err != nil {
		return err
	}
	if want := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(wantSHA256), "sha256:")); want != "" {
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			os.Remove(dst)
			return fmt.Errorf("download %s: checksum mismatch", url)
		}
	}
	return nil
}

// firstHex64 pulls a SHA-256 out of a ".sha256" file's text.
func firstHex64(s string) string {
	m := regexp.MustCompile(`(?i)\b[0-9a-f]{64}\b`).FindString(s)
	return strings.ToLower(m)
}

// ---------- Apollo's settings page: sign in and pair ----------

type apolloWeb struct {
	base   string
	client *http.Client
}

func newApolloWeb(base string) *apolloWeb {
	jar, _ := cookiejar.New(nil)
	return &apolloWeb{
		base: strings.TrimRight(base, "/"),
		client: &http.Client{
			Jar:     jar,
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				Proxy: nil,
				// Apollo's page on localhost uses its own self-signed certificate.
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
		},
	}
}

func (a *apolloWeb) post(ctx context.Context, path string, body any) (*http.Response, []byte, error) {
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, "POST", a.base+path, strings.NewReader(string(data)))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp, b, nil
}

var errApolloLogin = errors.New("Apollo didn't accept that username and password")

func (a *apolloWeb) login(ctx context.Context, user, pass string) error {
	resp, _, err := a.post(ctx, "/api/login", map[string]string{"username": user, "password": pass})
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode == 200:
		return nil
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return errApolloLogin
	default:
		return fmt.Errorf("Apollo sign-in: HTTP %d", resp.StatusCode)
	}
}

// pair sends the PIN the iPhone shows. It reports whether Apollo accepted it.
func (a *apolloWeb) pair(ctx context.Context, pin, name string) (bool, error) {
	resp, b, err := a.post(ctx, "/api/pin", map[string]string{"pin": pin, "name": name})
	if err != nil {
		return false, err
	}
	if resp.StatusCode == 401 {
		return false, errApolloLogin
	}
	if resp.StatusCode != 200 {
		return false, fmt.Errorf("Apollo pairing: HTTP %d", resp.StatusCode)
	}
	var out struct {
		Status any `json:"status"`
	}
	_ = json.Unmarshal(b, &out)
	switch v := out.Status.(type) {
	case bool:
		return v, nil
	case string:
		return v == "true", nil
	}
	return false, nil
}

var pinRe = regexp.MustCompile(`^\d{4}$`)

// ---------- home network ----------

type ifaceAddr struct {
	Name string
	Net  *net.IPNet
}

// pickHomeSubnet returns the local network to keep outside Windscribe, such
// as 192.168.1.0/24, preferring a wired adapter and skipping VPN adapters.
func pickHomeSubnet(addrs []ifaceAddr) string {
	skip := []string{"windscribe", "tailscale", "wireguard", "vethernet", "virtual", "vpn", "loopback", "hyper-v", "vmware", "virtualbox", "wintun", "tap"}
	best, bestScore := "", -1
	for _, a := range addrs {
		ip := a.Net.IP.To4()
		if ip == nil || !ip.IsPrivate() {
			continue
		}
		lname := strings.ToLower(a.Name)
		bad := false
		for _, s := range skip {
			if strings.Contains(lname, s) {
				bad = true
				break
			}
		}
		if bad {
			continue
		}
		score := 1
		if strings.Contains(lname, "ethernet") {
			score = 3
		} else if strings.Contains(lname, "wi-fi") || strings.Contains(lname, "wifi") || strings.Contains(lname, "wlan") {
			score = 2
		}
		if score > bestScore {
			n := &net.IPNet{IP: ip.Mask(a.Net.Mask), Mask: a.Net.Mask}
			best, bestScore = n.String(), score
		}
	}
	return best
}

func localAddrs() []ifaceAddr {
	var out []ifaceAddr
	ifs, _ := net.Interfaces()
	for _, i := range ifs {
		if i.Flags&net.FlagUp == 0 || i.Flags&net.FlagLoopback != 0 {
			continue
		}
		as, _ := i.Addrs()
		for _, a := range as {
			if n, ok := a.(*net.IPNet); ok {
				out = append(out, ifaceAddr{Name: i.Name, Net: n})
			}
		}
	}
	return out
}

// ---------- Tailscale status ----------

type tsStatus struct {
	BackendState string `json:"BackendState"`
	Self         *struct {
		DNSName      string   `json:"DNSName"`
		HostName     string   `json:"HostName"`
		TailscaleIPs []string `json:"TailscaleIPs"`
	} `json:"Self"`
}

// nameAndIP returns the PC's short Tailscale name and IPv4 address.
func (s tsStatus) nameAndIP() (string, string) {
	if s.Self == nil {
		return "", ""
	}
	name := strings.TrimSuffix(s.Self.DNSName, ".")
	if i := strings.IndexByte(name, '.'); i > 0 {
		name = name[:i]
	}
	if name == "" {
		name = s.Self.HostName
	}
	ip := ""
	for _, a := range s.Self.TailscaleIPs {
		if p := net.ParseIP(a); p != nil && p.To4() != nil {
			ip = a
			break
		}
	}
	return name, ip
}

var tsLoginURLRe = regexp.MustCompile(`https://login\.tailscale\.com/a/[A-Za-z0-9]+`)

// ---------- console ----------

type console struct {
	in  *bufio.Reader
	out io.Writer
}

func newConsole() *console { return &console{in: bufio.NewReader(os.Stdin), out: os.Stdout} }

const (
	cBold  = "\x1b[1m"
	cGreen = "\x1b[32m"
	cYell  = "\x1b[33m"
	cRed   = "\x1b[31m"
	cCyan  = "\x1b[36m"
	cReset = "\x1b[0m"
)

func (c *console) step(n, total int, title string) {
	fmt.Fprintf(c.out, "\n%s%s[%d/%d] %s%s\n", cBold, cCyan, n, total, title, cReset)
}
func (c *console) ok(format string, a ...any) {
	fmt.Fprintf(c.out, "  %s✓%s %s\n", cGreen, cReset, fmt.Sprintf(format, a...))
}
func (c *console) info(format string, a ...any) {
	fmt.Fprintf(c.out, "    %s\n", fmt.Sprintf(format, a...))
}
func (c *console) warn(format string, a ...any) {
	fmt.Fprintf(c.out, "  %s!%s %s\n", cYell, cReset, fmt.Sprintf(format, a...))
}
func (c *console) fail(format string, a ...any) {
	fmt.Fprintf(c.out, "  %s✗%s %s\n", cRed, cReset, fmt.Sprintf(format, a...))
}

func (c *console) ask(prompt string) string {
	fmt.Fprintf(c.out, "  %s› %s%s ", cBold, prompt, cReset)
	s, _ := c.in.ReadString('\n')
	return strings.TrimSpace(s)
}

func (c *console) yes(prompt string, def bool) bool {
	hint := "[Y/n]"
	if !def {
		hint = "[y/N]"
	}
	for {
		s := strings.ToLower(c.ask(prompt + " " + hint))
		switch s {
		case "":
			return def
		case "y", "yes":
			return true
		case "n", "no":
			return false
		}
	}
}
