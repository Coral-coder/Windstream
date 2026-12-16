//go:build darwin

package macapp

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/coral-coder/windstream/internal/window"
)

// The Windstream window is what opening Windstream.app shows: an ordinary
// Mac window (screens_darwin.go) that is the control panel of the
// streaming server. The server keeps running as the login item, with no
// window of its own; the window is a second process of the same app that
// talks to it over the private socket (panelsock.go). No web page, no
// browser and no local port are involved.

// showSignal asks a window that is already open to come to the front.
// Programs that do not know it ignore it, so a stale process id can do no
// harm.
const showSignal = syscall.SIGINFO

// windowLock keeps the window to one per user.
type windowLock struct{ f *os.File }

func windowLockPath(dataDir string) string { return filepath.Join(dataDir, "window.lock") }

// lockWindow takes the lock, or reports the process that holds it (0 when
// that is not known yet).
func lockWindow(dataDir string) (lock *windowLock, holder int, err error) {
	f, err := os.OpenFile(windowLockPath(dataDir), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, 0, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		defer f.Close()
		// The holder writes its id right after taking the lock.
		for i := 0; i < 20; i++ {
			b := make([]byte, 32)
			n, _ := f.ReadAt(b, 0)
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(b[:n]))); pid > 0 {
				return nil, pid, nil
			}
			time.Sleep(50 * time.Millisecond)
		}
		return nil, 0, nil
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(strconv.Itoa(os.Getpid())), 0)
	return &windowLock{f: f}, 0, nil
}

// release lets the next window take over (the system also does this when
// the process ends).
func (l *windowLock) release() {
	if l == nil || l.f == nil {
		return
	}
	_ = l.f.Truncate(0)
	_ = unix.Flock(int(l.f.Fd()), unix.LOCK_UN)
	_ = l.f.Close()
	l.f = nil
}

// windowLogName is where the window process writes what it does (and a
// crash, should one happen): an app opened from Finder has nowhere else to
// say it. Never anything typed into the window.
const windowLogName = "window.log"

func windowLogToFile() {
	dir := filepath.Join(DataDir(), "logs")
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	path := filepath.Join(dir, windowLogName)
	if st, err := os.Stat(path); err == nil && st.Size() > 1<<20 {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_ = unix.Dup2(int(f.Fd()), 2)
	_ = f.Close()
}

func wlog(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "%s window[%d]: %s\n", time.Now().Format("2006-01-02 15:04:05"), os.Getpid(), fmt.Sprintf(format, args...))
}

// openWindow starts the window of the app at bundle as a process of its
// own. It goes through LaunchServices, like a double-click, so the window
// comes up in front; "-n" because the login item runs from the same app.
func openWindow(bundle string) error {
	out, err := exec.Command("/usr/bin/open", "-n", "-a", bundle, "--args", "--window").CombinedOutput()
	if err == nil {
		return nil
	}
	// LaunchServices would not: start the program directly.
	cmd := exec.Command(filepath.Join(bundle, "Contents", "MacOS", "Windstream"), "--window")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err2 := cmd.Start(); err2 != nil {
		return fmt.Errorf("open: %v %s; start: %v", err, strings.TrimSpace(string(out)), err2)
	}
	_ = cmd.Process.Release()
	return nil
}

// windowApp is what the window does besides showing the control panel:
// it keeps itself and the login item the version that is installed.
type windowApp struct {
	p      *panelUI
	lock   *windowLock
	bundle string // the app this window runs from ("" for a bare program)
	exe    string

	connected bool
	skewSeen  bool

	mu        sync.Mutex
	lastStart time.Time
}

// Window shows the Windstream window and runs it until it is closed. First
// thread only. It returns only when there is nothing to show: the window
// is already open (it is brought to the front), or it could not be made.
func Window() error {
	if err := os.MkdirAll(DataDir(), 0o700); err != nil {
		message("The Windstream window could not open:\n\n" + err.Error())
		return err
	}
	lock, holder, err := lockWindow(DataDir())
	if err != nil {
		message("The Windstream window could not open:\n\n" + err.Error())
		return err
	}
	if lock == nil {
		if holder > 0 {
			_ = syscall.Kill(holder, showSignal)
		}
		return nil
	}
	windowLogToFile()
	wlog("opening, version %s", Version)

	w := &windowApp{lock: lock}
	if exe, err := os.Executable(); err == nil {
		if p, err := filepath.EvalSymlinks(exe); err == nil {
			exe = p
		}
		w.exe = exe
		w.bundle, _ = BundlePath(exe)
	}
	link := &window.Link{Dial: func() (io.ReadWriteCloser, error) {
		c, err := dialPanel(DataDir())
		if err != nil {
			return nil, err
		}
		return c, nil
	}}
	p, err := newPanelUI(window.API(link.Call))
	if err != nil {
		wlog("could not make the window: %v", err)
		lock.release()
		message("The Windstream window could not open:\n\n" + err.Error())
		return err
	}
	w.p = p
	p.onState, p.onRetry, p.onLeaving = w.onState, w.onRetry, w.onLeaving
	// Which screen shows, never what is on it.
	p.onScreen = func(name string) { wlog("screen: %s", name) }
	wlog("screen: %s", p.screen)
	appQuitting = func() bool {
		wlog("closing")
		return true
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, showSignal)
	go func() {
		for range sig {
			wlog("opened again: coming to the front")
			onMain(func() {
				if theUI != nil {
					theUI.show()
				}
			})
		}
	}()

	p.u.show()
	wlog("window showing")
	appRun()
	return nil
}

// onState looks at each answer about the server's state. First thread.
func (w *windowApp) onState(st *window.State) {
	if !w.connected {
		w.connected = true
		wlog("talking to the server, version %s", st.Version)
	}
	if Version == "dev" || st.Version == "" || st.Version == Version || w.skewSeen || w.bundle == "" {
		return
	}
	// The server is another version than this window.
	switch onDisk := bundleVersion(w.bundle); onDisk {
	case st.Version:
		// Windstream was updated while this window was open: the new
		// version's window takes over.
		w.skewSeen = true
		wlog("the server is now version %s: opening that version's window", st.Version)
		w.lock.release()
		if err := openWindow(w.bundle); err != nil {
			wlog("could not open the new window: %v", err)
			w.lock, _, _ = lockWindow(DataDir())
			return
		}
		os.Exit(0)
	case Version:
		// The server is not the version that is installed: start the
		// installed one.
		w.skewSeen = true
		wlog("the server is version %s but %s is installed: starting the installed one", st.Version, Version)
		w.startServer(true)
	}
}

// startServer (re)starts the login item from the installed app, at most
// once in a while. stopFirst is for a server that is running: it is told
// to stop, and has let go of its ports, before the new one starts.
func (w *windowApp) startServer(stopFirst bool) {
	if w.bundle == "" {
		return
	}
	w.mu.Lock()
	recent := time.Since(w.lastStart) < 30*time.Second
	if !recent {
		w.lastStart = time.Now()
	}
	w.mu.Unlock()
	if recent {
		return
	}
	go func() {
		if stopFirst {
			stopAgent()
		}
		if err := startAgent(w.exe); err != nil {
			wlog("could not start the server: %v", err)
		}
	}()
}

// onRetry is the Try again button of the "not answering" screen: the
// server is started again unless one answers after all.
func (w *windowApp) onRetry() {
	go func() {
		if socketVersion(DataDir()) != "" {
			return
		}
		wlog("the server is not answering: starting it again")
		w.startServer(false)
	}()
}

// onLeaving runs once the server has been told to remove Windstream: the
// window goes when the server has (it deletes the app last).
func (w *windowApp) onLeaving() {
	wlog("Windstream is being removed")
	go func() {
		for i := 0; i < 60 && socketVersion(DataDir()) != ""; i++ {
			time.Sleep(250 * time.Millisecond)
		}
		time.Sleep(500 * time.Millisecond)
		os.Exit(0)
	}()
}
