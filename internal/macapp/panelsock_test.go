//go:build darwin || linux

package macapp

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/control"
	"github.com/coral-coder/windstream/internal/window"
)

const testPassword = "correct-horse-battery-staple"

func testBridge(t *testing.T, dataDir string) *control.PanelBridge {
	t.Helper()
	b, err := control.NewOfflineBridge(control.Options{DataDir: dataDir, Dev: true, Version: "9.9.9",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Logs: control.NewLogBuffer(50)})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// startServer runs a control panel socket for dataDir and waits until it
// answers.
func startServer(t *testing.T, dataDir string, b *control.PanelBridge) *panelServer {
	t.Helper()
	s := newPanelServer(dataDir, b)
	go s.run()
	t.Cleanup(s.close)
	waitFor(t, "the server to answer on its socket", func() bool { return socketVersion(dataDir) == "9.9.9" })
	return s
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func linkTo(dataDir string) *window.Link {
	return &window.Link{Dial: func() (io.ReadWriteCloser, error) { return dialPanel(dataDir) }}
}

func state(t *testing.T, l *window.Link) map[string]any {
	t.Helper()
	r, err := l.Call("GET", "/api/state", "")
	var m map[string]any
	if err != nil || r.Status != 200 || json.Unmarshal([]byte(r.Body), &m) != nil {
		t.Fatalf("state: %+v %v", r, err)
	}
	return m
}

func post(t *testing.T, l *window.Link, path string, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	r, err := l.Call("POST", path, string(raw))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	var m map[string]any
	_ = json.Unmarshal([]byte(r.Body), &m)
	return r.Status, m
}

// The whole path the Mac window uses: its own client code over the real
// socket to the real control panel handlers, through first-run setup with
// an authenticator code, and sign-in.
func TestPanelSocketSetupAndSignIn(t *testing.T) {
	dir := t.TempDir()
	srv := newPanelServer(dir, testBridge(t, dir))
	var mu sync.Mutex
	var sessions []*control.PanelBridge
	srv.onSession = func(b *control.PanelBridge) { mu.Lock(); sessions = append(sessions, b); mu.Unlock() }
	go srv.run()
	t.Cleanup(srv.close)

	a := linkTo(dir)
	defer a.Close()
	waitFor(t, "the window to reach the server", func() bool {
		_, err := a.Call("GET", "/api/state", "")
		return err == nil
	})
	// (A test's temporary folder can be too long for a socket address on
	// a Mac, and then the socket lives in a folder of its own: check the
	// folder the socket is really in.)
	sockDir, sock := socketPath(dir)
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket: %v %v, want only this user allowed", fi, err)
	}
	if fi, err := os.Stat(sockDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket folder %s: %v %v, want only this user allowed", sockDir, fi, err)
	}
	if st := state(t, a); st["setup_needed"] != true || st["logged_in"] == true {
		t.Fatalf("fresh server: setup_needed=%v logged_in=%v", st["setup_needed"], st["logged_in"])
	}

	// First-run setup: username and password, then the authenticator.
	if code, m := post(t, a, "/api/setup/begin", map[string]string{"username": "Shellz", "password": "short"}); code != 400 {
		t.Fatalf("short password accepted: %d %v", code, m)
	}
	code, begin := post(t, a, "/api/setup/begin", map[string]string{"username": "Shellz", "password": testPassword})
	token, _ := begin["token"].(string)
	secret, _ := begin["secret"].(string)
	if code != 200 || token == "" || secret == "" {
		t.Fatalf("setup begin: %d", code)
	}
	if code, _ := post(t, a, "/api/setup/finish", map[string]string{"token": token, "code": "000000"}); code != 400 {
		t.Fatalf("a wrong authenticator code finished setup: %d", code)
	}
	if st := state(t, a); st["setup_needed"] != true {
		t.Fatal("an account exists after a wrong authenticator code")
	}
	totp, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, m := post(t, a, "/api/setup/finish", map[string]string{"token": token, "code": totp}); code != 200 {
		t.Fatalf("setup finish: %d %v", code, m)
	}
	if st := state(t, a); st["setup_needed"] == true || st["logged_in"] != true || st["user"] != "Shellz" {
		t.Fatalf("after setup: setup_needed=%v logged_in=%v user=%v", st["setup_needed"], st["logged_in"], st["user"])
	}

	// A second connection (another window, or any other program of this
	// user) is not signed in by the first one's sign-in.
	b := linkTo(dir)
	defer b.Close()
	if st := state(t, b); st["logged_in"] == true {
		t.Fatal("a second connection is signed in without signing in")
	}
	if code, _ := post(t, b, "/api/users/signout", map[string]string{"name": "Shellz"}); code != 401 {
		t.Fatalf("a signed-out connection reached an account action: %d", code)
	}
	if code, _ := post(t, b, "/api/setup/begin", map[string]string{"username": "Other", "password": testPassword}); code != 401 {
		t.Fatalf("a signed-out connection could start adding an account: %d", code)
	}
	if code, _ := post(t, b, "/api/login", map[string]string{"username": "shellz", "password": "wrong-password-here"}); code != 401 {
		t.Fatalf("wrong password: %d", code)
	}
	if code, _ := post(t, b, "/api/login", map[string]string{"username": "shellz", "password": testPassword}); code != 200 {
		t.Fatalf("sign-in: %d", code)
	}
	if st := state(t, b); st["logged_in"] != true {
		t.Fatal("not signed in after signing in")
	}

	// Closing the window ends its sign-in on the server.
	mu.Lock()
	first := sessions[0]
	mu.Unlock()
	signedIn := func(s *control.PanelBridge) bool {
		r := s.Call(control.BridgeRequest{Method: "GET", Path: "/api/state"})
		var m map[string]any
		_ = json.Unmarshal([]byte(r.Body), &m)
		return m["logged_in"] == true
	}
	if !signedIn(first) {
		t.Fatal("the first connection's session is not the signed-in one")
	}
	a.Close()
	waitFor(t, "the closed window's sign-in to end", func() bool { return !signedIn(first) })
	if st := state(t, a); st["logged_in"] == true { // a.Call dials again
		t.Fatal("a new connection is signed in without signing in")
	}
	if st := state(t, b); st["logged_in"] != true {
		t.Fatal("closing one window signed the other one out")
	}

	// The server going away hangs up on the window; the link says so and
	// reaches the next server by itself.
	srv.close()
	waitFor(t, "the window to notice the server is gone", func() bool {
		_, err := b.Call("GET", "/api/state", "")
		return err != nil
	})
	if _, err := b.Call("GET", "/api/state", ""); !errors.Is(err, errNotRunning) {
		t.Fatalf("with no server: %v", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket left behind after the server closed: %v", err)
	}
	startServer(t, dir, testBridge(t, dir))
	if st := state(t, b); st["logged_in"] == true || st["setup_needed"] == true {
		t.Fatalf("after the server restarted: logged_in=%v setup_needed=%v (want: account kept, sign in again)", st["logged_in"], st["setup_needed"])
	}
}

func TestPanelSocketLongDataDir(t *testing.T) {
	// The real fallback root is /tmp. A test's own temporary folder is
	// too long to stand in for it on a Mac, so use a short one.
	root, err := os.MkdirTemp("/tmp", "ws-sock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	old := sockFallbackRoot
	sockFallbackRoot = root
	defer func() { sockFallbackRoot = old }()
	dir := filepath.Join(t.TempDir(), strings.Repeat("a-very-long-folder-name/", 5), "Windstream")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sockDir, sock := socketPath(dir)
	if len(filepath.Join(dir, sockName)) <= maxSockPath || !strings.HasPrefix(sock, sockFallbackRoot) || len(sock) > maxSockPath {
		t.Fatalf("socket for a long data folder: %q", sock)
	}
	if _, other := socketPath(dir + "2"); other == sock {
		t.Fatal("two data folders share one socket")
	}
	startServer(t, dir, testBridge(t, dir))
	if fi, err := os.Stat(sockDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("socket folder: %v %v", fi, err)
	}
	l := linkTo(dir)
	defer l.Close()
	if st := state(t, l); st["version"] != "9.9.9" {
		t.Fatalf("state over the fallback socket: %v", st["version"])
	}
}

func TestPanelSocketFolderMustBePrivate(t *testing.T) {
	old := sockFallbackRoot
	sockFallbackRoot = t.TempDir()
	defer func() { sockFallbackRoot = old }()
	dir := filepath.Join(t.TempDir(), strings.Repeat("a-very-long-folder-name/", 5), "Windstream")
	sockDir, _ := socketPath(dir)

	// Open to others: the window refuses to talk to whatever is there.
	if err := os.Mkdir(sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sockDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := dialPanel(dir); err == nil || errors.Is(err, errNotRunning) {
		t.Fatalf("dial through a folder open to other users: %v", err)
	}
	// The server closes it to others before it listens there.
	if err := privateDir(sockDir, true); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(sockDir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("folder still open: %v", fi.Mode())
	}

	// A link in its place (someone else's folder behind it) is refused by
	// both ends.
	if err := os.Remove(sockDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), sockDir); err != nil {
		t.Fatal(err)
	}
	if _, err := dialPanel(dir); err == nil || errors.Is(err, errNotRunning) {
		t.Fatalf("dial through a link: %v", err)
	}
	if err := newPanelServer(dir, testBridge(t, t.TempDir())).listen(); err == nil {
		t.Fatal("server listened through a link")
	}
}

func TestPanelSocketOneServer(t *testing.T) {
	dir := t.TempDir()
	// A socket left by a server that is gone is replaced.
	_, sock := socketPath(dir)
	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	stale.Close()
	if _, err := os.Stat(sock); err != nil {
		t.Fatal("test setup: no stale socket")
	}
	if v := socketVersion(dir); v != "" {
		t.Fatalf("a dead socket answered: %q", v)
	}
	startServer(t, dir, testBridge(t, dir))
	// A second server does not take over from one that answers.
	second := newPanelServer(dir, testBridge(t, t.TempDir()))
	defer second.close()
	if err := second.listen(); err == nil {
		t.Fatal("a second server took the socket from a running one")
	}
	if v := socketVersion(dir); v != "9.9.9" {
		t.Fatalf("first server stopped answering: %q", v)
	}
}

func TestPanelSocketRefusesOtherUsers(t *testing.T) {
	dir := t.TempDir()
	startServer(t, dir, testBridge(t, dir))
	defer peerUIDTest.Store(nil)

	// The check itself works on this system: it names this user.
	c, err := dialPanel(dir)
	if err != nil {
		t.Fatal(err)
	}
	if uid, err := peerUID(c); err != nil || uid != uint32(os.Getuid()) {
		t.Fatalf("peer of our own server: uid %d %v, want %d", uid, err, os.Getuid())
	}
	c.Close()

	other := func(*net.UnixConn) (uint32, error) { return uint32(os.Getuid()) + 1, nil }
	peerUIDTest.Store(&other)
	if _, err := dialPanel(dir); err == nil || errors.Is(err, errNotRunning) {
		t.Fatalf("the window accepted a server run by another user: %v", err)
	}
	// Server side: a raw connection (skipping the window's own check) is
	// hung up on without an answer.
	_, sock := socketPath(dir)
	raw, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = raw.Write([]byte(`{"id":1,"method":"GET","path":"/api/state"}` + "\n"))
	if n, err := raw.Read(make([]byte, 64)); n != 0 || err == nil {
		t.Fatalf("the server answered another user's program (%d bytes, %v)", n, err)
	}
	unknown := func(*net.UnixConn) (uint32, error) { return 0, errors.New("no answer") }
	peerUIDTest.Store(&unknown)
	if _, err := dialPanel(dir); err == nil {
		t.Fatal("the window went on without knowing who is on the other end")
	}
}
