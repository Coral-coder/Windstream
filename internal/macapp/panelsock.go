//go:build darwin || linux

package macapp

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/coral-coder/windstream/internal/control"
)

// On a Mac the Windstream window and the streaming server are two
// processes: the server is a login item that runs whether or not the
// window is open. The window reaches the server's control panel over a
// Unix socket in the user's own Windstream folder. There is no network
// port: only programs running as this user can reach the socket, both
// ends check who is on the other side, and every connection still has to
// sign in for itself with a Windstream account.
//
// (This file also builds on Linux so its tests run there; only the Mac
// app uses it.)

const sockName = "panel.sock"

// maxSockPath is the longest socket path used as is: a Mac's socket
// address holds 104 bytes including the ending zero.
const maxSockPath = 100

// sockFallbackRoot is where the socket goes when the data folder's path
// is too long for a socket address (an unusual home folder).
var sockFallbackRoot = "/tmp"

var errNotRunning = errors.New("Windstream's server on this Mac is not answering.")

// socketPath is where the socket for the Windstream in dataDir lives, and
// the folder that must be private to this user.
func socketPath(dataDir string) (dir, path string) {
	if p := filepath.Join(dataDir, sockName); len(p) <= maxSockPath {
		return dataDir, p
	}
	sum := sha256.Sum256([]byte(dataDir))
	dir = filepath.Join(sockFallbackRoot, "com.windstream."+strconv.Itoa(os.Getuid()))
	return dir, filepath.Join(dir, hex.EncodeToString(sum[:6])+".sock")
}

// removeSocket deletes the socket of the Windstream in dataDir (and the
// folder made for it, when that is not the data folder itself).
func removeSocket(dataDir string) {
	dir, path := socketPath(dataDir)
	_ = os.Remove(path)
	if dir != dataDir {
		_ = os.Remove(dir)
	}
}

// privateDir checks that dir is a real folder that belongs to this user
// and that nobody else can get into (making it so when create is set).
func privateDir(dir string, create bool) error {
	if create {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("%s is not this user's own folder", dir)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		if !create {
			return fmt.Errorf("%s is open to other users", dir)
		}
		if err := os.Chmod(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// peerUIDTest stands in for peerUID in tests.
var peerUIDTest atomic.Pointer[func(*net.UnixConn) (uint32, error)]

func sameUser(c *net.UnixConn) error {
	lookup := peerUID
	if f := peerUIDTest.Load(); f != nil {
		lookup = *f
	}
	uid, err := lookup(c)
	if err != nil {
		return fmt.Errorf("could not check who is on the other end: %w", err)
	}
	if uid != uint32(os.Getuid()) {
		return fmt.Errorf("the other end belongs to another user (%d)", uid)
	}
	return nil
}

// dialPanel connects to the server's control panel socket.
func dialPanel(dataDir string) (*net.UnixConn, error) {
	dir, path := socketPath(dataDir)
	if err := privateDir(dir, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errNotRunning
		}
		return nil, err
	}
	c, err := net.DialTimeout("unix", path, 2*time.Second)
	if err != nil {
		return nil, errNotRunning
	}
	uc := c.(*net.UnixConn)
	if err := sameUser(uc); err != nil {
		uc.Close()
		return nil, err
	}
	return uc, nil
}

// socketVersion returns the version of the Windstream server answering on
// the socket, or "" if none is.
func socketVersion(dataDir string) string {
	c, err := dialPanel(dataDir)
	if err != nil {
		return ""
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(1500 * time.Millisecond))
	if _, err := c.Write([]byte(`{"id":1,"method":"GET","path":"/api/state"}` + "\n")); err != nil {
		return ""
	}
	line, err := bufio.NewReaderSize(c, 64<<10).ReadBytes('\n')
	if err != nil {
		return ""
	}
	var resp control.BridgeResponse
	var st struct {
		Version     *string `json:"version"`
		SetupNeeded *bool   `json:"setup_needed"`
	}
	if json.Unmarshal(line, &resp) != nil || resp.Status != 200 || json.Unmarshal([]byte(resp.Body), &st) != nil || st.Version == nil || st.SetupNeeded == nil {
		return ""
	}
	return *st.Version
}

// maxPanelConns bounds how many windows (or other programs of this user)
// are served at once.
const maxPanelConns = 16

// panelServer answers the control panel socket.
type panelServer struct {
	dataDir string
	bridge  *control.PanelBridge
	log     *slog.Logger

	mu     sync.Mutex
	ln     *net.UnixListener
	conns  map[*net.UnixConn]struct{}
	closed bool
	done   chan struct{}

	onSession func(*control.PanelBridge) // tests: each connection's session
}

func newPanelServer(dataDir string, b *control.PanelBridge) *panelServer {
	return &panelServer{dataDir: dataDir, bridge: b, log: b.Log(), conns: map[*net.UnixConn]struct{}{}, done: make(chan struct{})}
}

// listen opens the socket, replacing one left behind by a server that is
// gone. It refuses to take the place of a server that still answers.
func (s *panelServer) listen() error {
	dir, path := socketPath(s.dataDir)
	if err := privateDir(dir, true); err != nil {
		return err
	}
	if c, err := net.DialTimeout("unix", path, time.Second); err == nil {
		c.Close()
		return errors.New("another Windstream server is already answering for this user")
	}
	_ = os.Remove(path)
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		ln.Close()
		return errors.New("closed")
	}
	s.ln = ln
	return nil
}

// run listens (trying again until it can) and serves windows until close.
func (s *panelServer) run() {
	var last string
	for {
		err := s.listen()
		if err == nil {
			break
		}
		if msg := err.Error(); msg != last {
			last = msg
			s.log.Error("the Windstream window cannot reach this server yet", "error", err)
		}
		select {
		case <-s.done:
			return
		case <-time.After(2 * time.Second):
		}
	}
	s.log.Info("control panel ready for the Windstream window (no network port)")
	s.serve()
}

func (s *panelServer) serve() {
	sem := make(chan struct{}, maxPanelConns)
	for {
		c, err := s.ln.AcceptUnix()
		if err != nil {
			select {
			case <-s.done:
				return
			default:
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			s.log.Error("control panel socket stopped", "error", err)
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			c.Close() // too many at once
			continue
		}
		go func() {
			defer func() { <-sem }()
			s.serveConn(c)
		}()
	}
}

// deadlineWriter gives up on a window that stopped reading its answers.
type deadlineWriter struct{ c net.Conn }

func (w deadlineWriter) Write(p []byte) (int, error) {
	_ = w.c.SetWriteDeadline(time.Now().Add(30 * time.Second))
	return w.c.Write(p)
}

func (s *panelServer) serveConn(c *net.UnixConn) {
	defer c.Close()
	if err := sameUser(c); err != nil {
		s.log.Warn("refused a connection to the control panel", "error", err)
		return
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()
	// Each connection signs in for itself, and its sign-in ends with it:
	// a session never outlives, or serves anything but, the window that
	// signed in.
	session := s.bridge.NewSession()
	defer session.SignOut()
	if s.onSession != nil {
		s.onSession(session)
	}
	_ = session.Serve(c, deadlineWriter{c})
}

// close stops listening (removing the socket) and hangs up on every
// window, which then shows that the server is gone.
func (s *panelServer) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	close(s.done)
	ln := s.ln
	conns := make([]*net.UnixConn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	if ln != nil {
		ln.Close()
	}
	for _, c := range conns {
		c.Close()
	}
}
