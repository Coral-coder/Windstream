package control

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/config"
)

func bridgeController(t *testing.T) (*Controller, *PanelBridge) {
	t.Helper()
	c, err := New(Options{DataDir: t.TempDir(), Dev: true, Version: "9.9.9",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Logs: NewLogBuffer(10)})
	if err != nil {
		t.Fatal(err)
	}
	hash, err := auth.HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.update(func(cfg *config.Config) error {
		cfg.Users = append(cfg.Users, config.User{Name: "Ararara", PasswordHash: hash, TOTPSecret: "JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	c.panelAddr = "127.0.0.1:47333"
	p := newPanel(c)
	c.panel = p
	return c, newPanelBridge(p)
}

func TestBridgePasswordOnlySignIn(t *testing.T) {
	_, b := bridgeController(t)
	state := func() map[string]any {
		r := b.Call(BridgeRequest{Method: "GET", Path: "/api/state"})
		var m map[string]any
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &m) != nil {
			t.Fatalf("state: %+v", r)
		}
		return m
	}
	if state()["logged_in"] == true {
		t.Fatal("signed in before signing in")
	}
	if r := b.Call(BridgeRequest{Method: "POST", Path: "/api/login", Body: `{"username":"ararara","password":"wrong"}`}); r.Status != 401 {
		t.Fatalf("wrong password: %+v", r)
	}
	// No authenticator code: the account has one, but the control panel
	// on the computer itself asks only for the password.
	if r := b.Call(BridgeRequest{Method: "POST", Path: "/api/login", Body: `{"username":"ararara","password":"correct-horse-battery"}`}); r.Status != 200 {
		t.Fatalf("password sign-in: %+v", r)
	}
	if st := state(); st["logged_in"] != true || st["user"] != "Ararara" {
		t.Fatalf("not signed in: %v", st["logged_in"])
	}
	logs := b.Call(BridgeRequest{Method: "GET", Path: "/api/logs.zip"})
	data, err := base64.StdEncoding.DecodeString(logs.Body)
	if logs.Status != 200 || !logs.Base64 || err != nil || !strings.HasSuffix(logs.Filename, ".zip") {
		t.Fatalf("logs download: status %d base64 %v name %q", logs.Status, logs.Base64, logs.Filename)
	}
	if _, err := zip.NewReader(bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatalf("logs zip: %v", err)
	}
	if r := b.Call(BridgeRequest{Method: "POST", Path: "/api/logout", Body: `{}`}); r.Status != 200 {
		t.Fatalf("sign out: %+v", r)
	}
	if state()["logged_in"] == true {
		t.Fatal("still signed in after signing out")
	}
	for _, path := range []string{"/", "/admin.js", "/../windstream.toml", "http://evil/api/state"} {
		if r := b.Call(BridgeRequest{Method: "GET", Path: path}); r.Status != 404 {
			t.Errorf("%s: %d, want 404 (the bridge only reaches the API)", path, r.Status)
		}
	}
}

func TestBridgeServeOverPipe(t *testing.T) {
	_, b := bridgeController(t)
	in := strings.NewReader(`{"id":7,"method":"GET","path":"/api/state"}` + "\n")
	var out bytes.Buffer
	if err := b.Serve(in, &out); err != nil {
		t.Fatal(err)
	}
	var r BridgeResponse
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &r); err != nil || r.ID != 7 || r.Status != 200 {
		t.Fatalf("answer %q: %+v %v", out.String(), r, err)
	}
}

func TestBridgeSessionsDoNotShareSignIn(t *testing.T) {
	_, b := bridgeController(t)
	loggedIn := func(s *PanelBridge) bool {
		r := s.Call(BridgeRequest{Method: "GET", Path: "/api/state"})
		var m map[string]any
		if r.Status != 200 || json.Unmarshal([]byte(r.Body), &m) != nil {
			t.Fatalf("state: %+v", r)
		}
		return m["logged_in"] == true
	}
	one, two := b.NewSession(), b.NewSession()
	if r := one.Call(BridgeRequest{Method: "POST", Path: "/api/login", Body: `{"username":"ararara","password":"correct-horse-battery"}`}); r.Status != 200 {
		t.Fatalf("sign-in: %+v", r)
	}
	if !loggedIn(one) {
		t.Fatal("the session that signed in is not signed in")
	}
	if loggedIn(two) || loggedIn(b) || loggedIn(b.NewSession()) {
		t.Fatal("one session's sign-in serves another")
	}
	// Signed-out sessions reach nothing behind the sign-in.
	if r := two.Call(BridgeRequest{Method: "POST", Path: "/api/users/signout", Body: `{"name":"Ararara"}`}); r.Status != 401 {
		t.Fatalf("signed-out session reached an account action: %+v", r)
	}

	// SignOut ends the session on the server, not just in this bridge:
	// the same cookie stops working.
	one.mu.Lock()
	cookie := one.cookie
	one.mu.Unlock()
	if cookie == "" {
		t.Fatal("no session held after signing in")
	}
	one.SignOut()
	if loggedIn(one) {
		t.Fatal("still signed in after SignOut")
	}
	replay := b.NewSession()
	replay.cookie = cookie
	if loggedIn(replay) {
		t.Fatal("the session still works on the server after SignOut")
	}
	two.SignOut() // nothing held: must not fail
}

type fakeWindowPlatform struct{ fakeNoPlatform }

func (fakeWindowPlatform) HostPanel(*PanelBridge) {}

// With the control panel in the app's own window, no port is opened for
// it, so a busy "dashboard port" is nobody's problem: it is neither
// reported nor moved.
func TestWindowPanelLeavesItsPortAlone(t *testing.T) {
	c := newUpdateController(t, "1.0.0", fakeWindowPlatform{})
	if !c.windowPanel() {
		t.Fatal("a platform with its own window is not used for the control panel")
	}
	port := c.Config().Server.PanelPort
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Skipf("port %d is not free on this machine: %v", port, err)
	}
	defer ln.Close()
	if err := c.ensurePorts(); err != nil {
		t.Fatal(err)
	}
	if got := c.Config().Server.PanelPort; got != port {
		t.Errorf("the control panel's port was moved from %d to %d though nothing opens it", port, got)
	}

	// The browser dashboard (development, or an address on the command
	// line) is still served on a port.
	for name, opts := range map[string]Options{
		"dev":     {Dev: true},
		"address": {PanelAddr: "127.0.0.1:0"},
	} {
		opts.DataDir, opts.Version, opts.Platform = t.TempDir(), "1.0.0", fakeWindowPlatform{}
		opts.Log, opts.Logs = slog.New(slog.NewTextHandler(io.Discard, nil)), NewLogBuffer(10)
		d, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		if d.windowPanel() {
			t.Errorf("%s: the browser dashboard was left out", name)
		}
	}
}
