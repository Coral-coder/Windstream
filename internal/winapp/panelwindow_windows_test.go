//go:build windows

package winapp

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/control"
	"github.com/coral-coder/windstream/internal/window"
)

const testPassword = "correct-horse-battery-staple"

// testBridge is a real control panel (the real handlers and a real
// settings file in a temporary folder) with no account yet, like a PC
// where Windstream was just installed.
func testBridge(t *testing.T) *control.PanelBridge {
	t.Helper()
	b, err := control.NewOfflineBridge(control.Options{DataDir: t.TempDir(), Dev: true, Version: "9.9.9",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Logs: control.NewLogBuffer(50)})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Opens the real window against a real control panel on a PC with no
// account, and goes through what a new user does: create the account
// (username, password), turn on two-step sign-in with a code from the
// authenticator key shown, land on the control panel, sign out, and sign
// in again. CI sets WINDSTREAM_TEST_WINDOW (it opens a window on the
// desktop).
func TestPanelWindowShowsControlPanel(t *testing.T) {
	if os.Getenv("WINDSTREAM_TEST_WINDOW") == "" {
		t.Skip("set WINDSTREAM_TEST_WINDOW=1 (opens a window)")
	}
	bridge := testBridge(t)
	var mu sync.Mutex
	var calls []string
	api := func(method, path, body string) (control.BridgeResponse, error) {
		mu.Lock()
		calls = append(calls, method+" "+path)
		mu.Unlock()
		return bridge.Call(control.BridgeRequest{Method: method, Path: path, Body: body}), nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	win, err := newPanelUI(api)
	if err != nil {
		t.Fatal(err)
	}
	u := win.u

	// The steps run beside the window; everything that touches it is
	// handed to the window's thread.
	on := func(fn func()) {
		done := make(chan struct{})
		u.post(func() { fn(); close(done) })
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			panic("the window stopped answering")
		}
	}
	waitFor := func(what string, cond func() bool) bool {
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			ok := false
			on(func() { ok = cond() })
			if ok {
				return true
			}
		}
		t.Errorf("never happened: %s", what)
		return false
	}
	screen := func(name string) func() bool { return func() bool { return win.screen == name && !win.busy } }
	typeIn := func(c *widget, text string) { on(func() { c.setText(text) }) }
	text := func(c *widget) (s string) {
		on(func() {
			s = c.text
			if c.kind == kindEdit {
				s = c.value()
			}
		})
		return s
	}
	press := func(id int) {
		on(func() { _, _, _ = procSendMessageW.Call(u.hwnd, wmCommand, uintptr(id), 0) })
	}
	shot := func(name string) {
		if os.Getenv("WINDSTREAM_TEST_SHOTS") == "" && os.Getenv("CI") == "" {
			return
		}
		// Let the screen catch up with the window before it is copied.
		on(func() {
			const rdwInvalidate, rdwAllChildren, rdwUpdateNow = 0x1, 0x80, 0x100
			_, _, _ = procRedrawWindow.Call(u.hwnd, 0, 0, rdwInvalidate|rdwAllChildren|rdwUpdateNow)
		})
		time.Sleep(300 * time.Millisecond)
		on(func() { saveShot(t, u.hwnd, name) })
	}

	failed := make(chan string, 1)
	go func() {
		defer u.post(u.close)
		defer func() {
			if r := recover(); r != nil {
				failed <- fmt.Sprint(r)
			}
		}()
		if !waitFor("the first-run screen", screen("setup1")) {
			return
		}
		shot("01-create-account")
		typeIn(win.setupUser, "tester")
		typeIn(win.setupPass, testPassword)
		typeIn(win.setupConfirm, "something else")
		press(idSetupContinue)
		waitFor("a note that the passwords differ", func() bool { return win.setupError.text == "Passwords don't match" })
		typeIn(win.setupPass, "short")
		typeIn(win.setupConfirm, "short")
		press(idSetupContinue)
		waitFor("the server refusing a short password", func() bool {
			return !win.busy && strings.Contains(win.setupError.text, "at least 12")
		})
		shot("02-short-password")
		typeIn(win.setupPass, testPassword)
		typeIn(win.setupConfirm, testPassword)
		press(idSetupContinue)
		if !waitFor("the two-step screen", screen("setup2")) {
			return
		}
		var modules int
		on(func() { modules = len(win.setupQR.qr) })
		if modules < 21 {
			t.Errorf("no QR code on the two-step screen (%d modules)", modules)
		}
		secret := strings.ReplaceAll(text(win.setupKey), " ", "")
		if len(secret) != 32 {
			t.Errorf("authenticator key on screen has %d characters, want 32", len(secret))
		}
		shot("03-two-step") // the throwaway key of a temporary account
		good, err := auth.TOTPCode(secret, time.Now())
		if err != nil {
			t.Errorf("the key on screen is not an authenticator key: %v", err)
			return
		}
		typeIn(win.setupCode, wrongCode(secret))
		press(idSetupFinish)
		waitFor("a wrong code being refused", func() bool { return !win.busy && win.setupCodeError.text != "" })
		var now string
		on(func() { now = win.screen })
		if now != "setup2" {
			t.Errorf("a wrong code led to %q", now)
		}
		typeIn(win.setupCode, good)
		press(idSetupFinish)
		if !waitFor("the control panel after setup", screen("dash")) {
			return
		}
		if got := text(win.dashUser); got != "Signed in as tester" {
			t.Errorf("control panel says %q", got)
		}
		if text(win.setupPass) != "" || text(win.setupKey) != "" {
			t.Error("the password or the authenticator key stayed in the window after setup")
		}
		// Every tab opens, and what it is for can be seen on it.
		tabs := []struct {
			name  string
			shows []*widget
		}{
			{"home", []*widget{win.homeLink, win.homeEngine}},
			{"internet", []*widget{win.netRouter, win.netPublic, win.netHTTPS, win.netMedia}},
			{"settings", []*widget{win.setRes, win.setFPS, win.setBitrate, win.setEncoder, win.setPeople}},
			{"accounts", []*widget{win.accList, win.accSignOut, win.accDelete, win.addUser, win.addPass}},
			{"updates", []*widget{win.updLine}},
			{"help", []*widget{win.helpLog, win.helpRemoveData}},
		}
		for i, tab := range tabs {
			var page bool
			var hidden int
			on(func() {
				win.tabs.selectTab(i)
				page = win.pages[i].visible()
				for _, c := range tab.shows {
					if !c.visible() {
						hidden++
					}
				}
				for j, other := range win.pages {
					if j != i && other.visible() {
						hidden++
					}
				}
			})
			if !page || hidden > 0 {
				t.Errorf("tab %s: page shown %v, %d things wrongly hidden or shown", tab.name, page, hidden)
			}
			shot(fmt.Sprintf("%02d-%s", 4+i, tab.name))
		}
		var accounts string
		on(func() { accounts = win.accList.lines })
		if !strings.Contains(accounts, "tester (you)") || strings.Contains(accounts, "no 2-step code") {
			t.Errorf("Accounts lists %q", accounts)
		}
		press(idDashSignOut)
		if !waitFor("the sign-in screen after signing out", screen("login")) {
			return
		}
		typeIn(win.loginUser, "tester")
		typeIn(win.loginPass, "not the password")
		press(idLoginButton)
		waitFor("a wrong password being refused", func() bool { return !win.busy && win.loginError.text != "" })
		shot("10-sign-in")
		typeIn(win.loginPass, testPassword)
		press(idLoginButton)
		waitFor("the control panel after signing in", screen("dash"))
	}()
	go func() {
		time.Sleep(3 * time.Minute)
		u.post(u.close)
	}()
	u.run()
	select {
	case msg := <-failed:
		t.Fatal(msg)
	default:
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) == 0 || calls[0] != "GET /api/state" {
		t.Errorf("first request: %v", calls)
	}
	t.Logf("%d requests", len(calls))
}

// wrongCode is a 6-digit code the server will not accept now.
func wrongCode(secret string) string {
	valid := map[string]bool{}
	for _, d := range []time.Duration{-90 * time.Second, -60 * time.Second, -30 * time.Second, 0, 30 * time.Second, 60 * time.Second, 90 * time.Second} {
		c, _ := auth.TOTPCode(secret, time.Now().Add(d))
		valid[c] = true
	}
	for i := 0; ; i++ {
		if c := fmt.Sprintf("%06d", 123456+i); !valid[c] {
			return c
		}
	}
}

// Runs the built exe as the window process (`--panel`) over its pipe, like
// the server does, against a real control panel with no account yet, and
// sets up the first account in that window from outside (as the user's
// clicks and keys arrive: by window messages). The window must ask for
// the state first, show the control panel once the account exists, and
// close when the server goes away. CI sets WINDSTREAM_TEST_EXE after
// building.
func TestPanelProcessOverPipe(t *testing.T) {
	exe := os.Getenv("WINDSTREAM_TEST_EXE")
	if exe == "" {
		t.Skip("set WINDSTREAM_TEST_EXE to a built Windstream.exe")
	}
	bridge := testBridge(t)
	cmd := exec.Command(exe, panelFlag)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	defer func() {
		if !killed {
			_ = cmd.Process.Kill()
		}
	}()
	// The server's side of the pipe, noting what the window asks first.
	first := make(chan string, 1)
	pr, pw := io.Pipe()
	go func() {
		buf := make([]byte, 64<<10)
		noted := false
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				if !noted {
					noted = true
					line := string(buf[:n])
					if strings.Contains(line, `"method":"GET"`) && strings.Contains(line, `"path":"/api/state"`) {
						line = "GET /api/state"
					}
					first <- line
				}
				_, _ = pw.Write(buf[:n])
			}
			if err != nil {
				_ = pw.Close()
				return
			}
		}
	}()
	go func() { _ = bridge.Serve(pr, window.NewLockedWriter(stdin)) }()

	fail := func(format string, args ...any) {
		t.Helper()
		_ = cmd.Process.Kill()
		killed = true
		t.Fatalf(format+"; window's errors: %s", append(args, stderr.String())...)
	}
	select {
	case got := <-first:
		if got != "GET /api/state" {
			t.Errorf("first request %q", got)
		}
	case <-time.After(60 * time.Second):
		fail("the window never asked for the state")
	}

	pid := uint32(cmd.Process.Pid)
	var hwnd uintptr
	wait := func(what string, cond func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if cond() {
				return
			}
		}
		fail("never happened: %s", what)
	}
	wait("the window opening", func() bool { hwnd = findWindowOf(pid); return hwnd != 0 })
	showing := func(id int) bool {
		c := findControl(hwnd, id)
		if c == 0 {
			return false
		}
		r, _, _ := procIsWindowVisible.Call(c)
		return r != 0
	}
	set := func(id int, text string) {
		t.Helper()
		c := findControl(hwnd, id)
		if c == 0 {
			fail("control %d is not in the window", id)
		}
		const wmSetText = 0x000C
		_, _, _ = procSendMessageW.Call(c, wmSetText, 0, uintptr(unsafe.Pointer(utf16(text))))
	}
	get := func(id int) string {
		c := findControl(hwnd, id)
		if c == 0 {
			return ""
		}
		const wmGetText = 0x000D
		buf := make([]uint16, 512)
		n, _, _ := procSendMessageW.Call(c, wmGetText, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
		return windows.UTF16ToString(buf[:n])
	}
	press := func(id int) { _, _, _ = procSendMessageW.Call(hwnd, wmCommand, uintptr(id), 0) }
	// Pictures of the real app's own window: unlike the test program it
	// carries the manifest (visual styles, display scaling) people get.
	picture := func(name string) {
		if os.Getenv("WINDSTREAM_TEST_SHOTS") == "" && os.Getenv("CI") == "" {
			return
		}
		time.Sleep(400 * time.Millisecond)
		saveShot(t, hwnd, name)
	}

	wait("the first-run screen", func() bool { return showing(idSetupUser) })
	picture("app-01-create-account")
	set(idSetupUser, "tester")
	set(idSetupPass, testPassword)
	set(idSetupConfirm, testPassword)
	press(idSetupContinue)
	wait("the two-step screen with its key", func() bool { return showing(idSetupCode) && len(get(idSetupKey)) >= 32 })
	picture("app-02-two-step")
	secret := strings.ReplaceAll(get(idSetupKey), " ", "")
	code, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		fail("the key on screen is not an authenticator key: %v", err)
	}
	set(idSetupCode, code)
	press(idSetupFinish)
	wait("the control panel after setup", func() bool { return showing(idDashUser) && get(idDashUser) == "Signed in as tester" })
	picture("app-03-home")
	if os.Getenv("WINDSTREAM_TEST_SHOTS") != "" || os.Getenv("CI") != "" {
		// The Settings tab has the most kinds of control; click it the way
		// a mouse would (best effort: the picture is for looking at).
		if tab := findClass(hwnd, "SysTabControl32"); tab != 0 {
			var rc rect
			_, _, _ = procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
			x, y := 130*int(rc.right)/panelW, 12*int(rc.right)/panelW
			at := uintptr(uint32(y)<<16 | uint32(x)&0xFFFF)
			const wmKeyDown, wmLButtonDown, wmLButtonUp, vkRight = 0x0100, 0x0201, 0x0202, 0x27
			_, _, _ = procPostMessageW.Call(tab, wmLButtonDown, 1, at)
			_, _, _ = procPostMessageW.Call(tab, wmLButtonUp, 0, at)
			onSettings := func() bool {
				c := findClass(hwnd, "msctls_trackbar32")
				if c == 0 {
					return false
				}
				r, _, _ := procIsWindowVisible.Call(c)
				return r != 0
			}
			for i := 0; i < 20 && !onSettings(); i++ {
				time.Sleep(100 * time.Millisecond)
			}
			if !onSettings() {
				_, _, _ = procPostMessageW.Call(tab, wmKeyDown, vkRight, 0)
				_, _, _ = procPostMessageW.Call(tab, wmKeyDown, vkRight, 0)
				for i := 0; i < 20 && !onSettings(); i++ {
					time.Sleep(100 * time.Millisecond)
				}
			}
			t.Logf("settings tab reached from outside: %v", onSettings())
			picture("app-04-settings")
		}
	}
	// The account is really there, with two-step sign-in, and its
	// password works.
	login := control.BridgeRequest{Method: "POST", Path: "/api/login", Body: `{"username":"tester","password":"` + testPassword + `"}`}
	if r := bridge.Call(login); r.Status != 200 {
		t.Errorf("the new account cannot sign in: %+v", r)
	}
	if r := bridge.Call(control.BridgeRequest{Method: "GET", Path: "/api/state"}); !strings.Contains(r.Body, `"totp":true`) {
		t.Errorf("the new account has no two-step sign-in: %s", r.Body)
	}

	_ = stdin.Close() // the server stops
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		killed = true
		if err != nil {
			t.Errorf("window process: %v; stderr: %s", err, stderr.String())
		}
	case <-time.After(15 * time.Second):
		fail("the window stayed open after the server went away")
	}
}

var (
	procEnumWindows              = user32.NewProc("EnumWindows")
	procEnumChildWindows         = user32.NewProc("EnumChildWindows")
	procGetWindowThreadProcessID = user32.NewProc("GetWindowThreadProcessId")
	procGetClassNameW            = user32.NewProc("GetClassNameW")
	procGetDlgCtrlID             = user32.NewProc("GetDlgCtrlID")
	procPrintWindow              = user32.NewProc("PrintWindow")
	procGetClientRect            = user32.NewProc("GetClientRect")
	procCreateCompatibleDC       = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBitmap   = gdi32.NewProc("CreateCompatibleBitmap")
	procSelectObject             = gdi32.NewProc("SelectObject")
	procDeleteDC                 = gdi32.NewProc("DeleteDC")
	procGetDIBits                = gdi32.NewProc("GetDIBits")
	procBitBlt                   = gdi32.NewProc("BitBlt")
	procRedrawWindow             = user32.NewProc("RedrawWindow")
	procClientToScreen           = user32.NewProc("ClientToScreen")
)

// findWindowOf is the Windstream window of process pid, or 0.
func findWindowOf(pid uint32) uintptr {
	var found uintptr
	cb := syscall.NewCallback(func(hwnd, _ uintptr) uintptr {
		var owner uint32
		_, _, _ = procGetWindowThreadProcessID.Call(hwnd, uintptr(unsafe.Pointer(&owner)))
		if owner != pid {
			return 1
		}
		buf := make([]uint16, 64)
		n, _, _ := procGetClassNameW.Call(hwnd, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if windows.UTF16ToString(buf[:n]) == windowClass {
			found = hwnd
			return 0
		}
		return 1
	})
	_, _, _ = procEnumWindows.Call(cb, 0)
	return found
}

// findControl is the control with this id anywhere inside the window.
func findControl(hwnd uintptr, id int) uintptr {
	var found uintptr
	cb := syscall.NewCallback(func(child, _ uintptr) uintptr {
		if got, _, _ := procGetDlgCtrlID.Call(child); int(int32(got)) == id {
			found = child
			return 0
		}
		return 1
	})
	_, _, _ = procEnumChildWindows.Call(hwnd, cb, 0)
	return found
}

// findClass is the first control of this window class inside the window.
func findClass(hwnd uintptr, class string) uintptr {
	var found uintptr
	cb := syscall.NewCallback(func(child, _ uintptr) uintptr {
		buf := make([]uint16, 64)
		n, _, _ := procGetClassNameW.Call(child, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if windows.UTF16ToString(buf[:n]) == class {
			found = child
			return 0
		}
		return 1
	})
	_, _, _ = procEnumChildWindows.Call(hwnd, cb, 0)
	return found
}

// saveShot keeps a picture of the window's contents: as a PNG file in
// WINDSTREAM_TEST_SHOTS, and in the test log on CI, so each screen can be
// looked at.
func saveShot(t *testing.T, hwnd uintptr, name string) {
	dir := os.Getenv("WINDSTREAM_TEST_SHOTS")
	if dir == "" && os.Getenv("CI") == "" {
		return
	}
	img := captureWindow(hwnd)
	if img == nil {
		t.Logf("screenshot %s: could not capture", name)
		return
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return
	}
	if dir != "" {
		_ = os.WriteFile(filepath.Join(dir, name+".png"), buf.Bytes(), 0o644)
	}
	if os.Getenv("CI") != "" {
		t.Logf("SCREENSHOT %s %s", name, base64.StdEncoding.EncodeToString(buf.Bytes()))
	}
}

func captureWindow(hwnd uintptr) *image.RGBA {
	var rc rect
	_, _, _ = procGetClientRect.Call(hwnd, uintptr(unsafe.Pointer(&rc)))
	w, h := int(rc.right), int(rc.bottom)
	if w <= 0 || h <= 0 {
		return nil
	}
	dc, _, _ := procGetDC.Call(hwnd)
	if dc == 0 {
		return nil
	}
	defer procReleaseDC.Call(hwnd, dc)
	mem, _, _ := procCreateCompatibleDC.Call(dc)
	bmp, _, _ := procCreateCompatibleBitmap.Call(dc, uintptr(w), uintptr(h))
	if mem == 0 || bmp == 0 {
		return nil
	}
	defer procDeleteDC.Call(mem)
	defer procDeleteObject.Call(bmp)
	old, _, _ := procSelectObject.Call(mem, bmp)
	const pwClientOnly, pwRenderFull = 1, 2
	printed, _, _ := procPrintWindow.Call(hwnd, mem, pwClientOnly|pwRenderFull)
	read := func() *image.RGBA {
		type bitmapInfoHeader struct {
			size                       uint32
			width, height              int32
			planes, bitCount           uint16
			compression, sizeImage     uint32
			xPelsPerMeter, yPelsPerMtr int32
			clrUsed, clrImportant      uint32
		}
		bi := bitmapInfoHeader{width: int32(w), height: -int32(h), planes: 1, bitCount: 32}
		bi.size = uint32(unsafe.Sizeof(bi))
		pix := make([]byte, w*h*4)
		_, _, _ = procSelectObject.Call(mem, old)
		r, _, _ := procGetDIBits.Call(mem, bmp, 0, uintptr(h), uintptr(unsafe.Pointer(&pix[0])), uintptr(unsafe.Pointer(&bi)), 0)
		_, _, _ = procSelectObject.Call(mem, bmp)
		if r == 0 {
			return nil
		}
		img := image.NewRGBA(image.Rect(0, 0, w, h))
		for i := 0; i < len(pix); i += 4 {
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = pix[i+2], pix[i+1], pix[i], 0xFF
		}
		return img
	}
	img := read()
	if printed == 0 || blank(img) {
		// Where the window cannot print itself with its controls, copy it
		// from the screen.
		const rdwInvalidate, rdwAllChildren, rdwUpdateNow, srcCopy = 0x1, 0x80, 0x100, 0x00CC0020
		_, _, _ = procRedrawWindow.Call(hwnd, 0, 0, rdwInvalidate|rdwAllChildren|rdwUpdateNow)
		var pt struct{ x, y int32 }
		_, _, _ = procClientToScreen.Call(hwnd, uintptr(unsafe.Pointer(&pt)))
		screen, _, _ := procGetDC.Call(0)
		_, _, _ = procBitBlt.Call(mem, 0, 0, uintptr(w), uintptr(h), screen, uintptr(pt.x), uintptr(pt.y), srcCopy)
		_, _, _ = procReleaseDC.Call(0, screen)
		img = read()
	}
	_, _, _ = procSelectObject.Call(mem, old)
	return img
}

// blank reports a picture that is one colour all over.
func blank(img *image.RGBA) bool {
	if img == nil {
		return true
	}
	for i := 4; i < len(img.Pix); i += 4 {
		if img.Pix[i] != img.Pix[0] || img.Pix[i+1] != img.Pix[1] || img.Pix[i+2] != img.Pix[2] {
			return false
		}
	}
	return true
}

// The launcher learns which version is running from what the running
// Windstream publishes, without the registry or a port.
func TestRunningVersionIsPublished(t *testing.T) {
	if v := publishedVersion(); v != "" {
		t.Skipf("a Windstream (%s) is running on this PC", v)
	}
	sid, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	if err := publishRunning(sid, "bad version!"); err == nil {
		t.Error("a version with odd characters was published")
	}
	if err := publishRunning(sid, "9.9.9-test"); err != nil {
		t.Fatal(err)
	}
	if got := publishedVersion(); got != "9.9.9-test" {
		t.Errorf("published version reads %q", got)
	}
	// Another process reads the same.
	if os.Getenv("WINDSTREAM_TEST_READ_RUNNING") != "" {
		return
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run", "TestRunningVersionReadByChild")
	cmd.Env = append(os.Environ(), "WINDSTREAM_TEST_READ_RUNNING=1")
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "CHILD READ 9.9.9-test") {
		t.Errorf("another process read: %v %s", err, out)
	}
}

func TestRunningVersionReadByChild(t *testing.T) {
	if os.Getenv("WINDSTREAM_TEST_READ_RUNNING") == "" {
		t.Skip("run by TestRunningVersionIsPublished")
	}
	fmt.Println("CHILD READ " + publishedVersion())
}
