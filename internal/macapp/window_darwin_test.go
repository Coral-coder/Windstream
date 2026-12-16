//go:build darwin

package macapp

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/control"
	"github.com/coral-coder/windstream/internal/window"
)

// The tests of the Windstream window open real windows, so they run where
// there is a desktop to open them on: on GitHub's Macs (every build and
// every release), and on a Mac with WINDSTREAM_TEST_WINDOW=1.

// appUp: AppKit runs on the program's first thread and the tests beside
// it.
var appUp bool

// quitAsked counts the times the app wanted to quit (the tests say no, or
// the test program would end without a word).
var quitAsked atomic.Int32

func TestMain(m *testing.M) {
	if os.Getenv("WINDSTREAM_TEST_WINDOW") == "" && os.Getenv("GITHUB_ACTIONS") != "true" {
		ReleaseMainThread()
		os.Exit(m.Run())
	}
	if err := appInit(); err != nil {
		fmt.Fprintln(os.Stderr, "the window tests cannot run:", err)
		os.Exit(1)
	}
	appQuitting = func() bool {
		quitAsked.Add(1)
		return false
	}
	appUp = true
	go func() { os.Exit(m.Run()) }()
	appRun() // the first thread belongs to AppKit from here on
}

func needWindow(t *testing.T) {
	t.Helper()
	if !appUp {
		t.Skip("set WINDSTREAM_TEST_WINDOW=1 (opens a window)")
	}
}

// onApp runs fn on the window's thread and waits for it.
func onApp(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan any, 1)
	onMain(func() {
		defer func() { done <- recover() }()
		fn()
	})
	select {
	case r := <-done:
		if r != nil {
			t.Fatalf("on the window's thread: %v", r)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("the window's thread stopped answering")
	}
}

// until waits for cond (checked on the window's thread) to hold.
func until(t *testing.T, what string, cond func() bool) bool {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		ok := false
		onApp(t, func() { ok = cond() })
		if ok {
			return true
		}
	}
	t.Errorf("never happened: %s", what)
	return false
}

// click presses a button, checkbox or tab the way a mouse does.
func click(t *testing.T, c *widget) {
	t.Helper()
	onApp(t, func() { c.view.Send(sel("performClick:"), objc.ID(0)) })
}

// nudge sends the app an event that does nothing. A question on screen
// notices its answer when the next event arrives; a real click is one, a
// click from a test is not.
func nudge() {
	const applicationDefined = 15
	ev := cls("NSEvent").Send(sel("otherEventWithType:location:modifierFlags:timestamp:windowNumber:context:subtype:data1:data2:"),
		applicationDefined, nsPoint{}, 0, 0.0, 0, objc.ID(0), int16(0), 0, 0)
	if ev != 0 {
		app.Send(sel("postEvent:atStart:"), ev, false)
	}
}

// logPictures puts the pictures the tests take into the test log.
var logPictures bool

// keep stores a picture: as a file in WINDSTREAM_TEST_SHOTS, and in the
// test log when that was asked for.
func keep(t *testing.T, name, ext string, data []byte) {
	t.Helper()
	dir := os.Getenv("WINDSTREAM_TEST_SHOTS")
	if dir == "" && !logPictures {
		return
	}
	if len(data) == 0 {
		t.Logf("picture %s: could not be taken", name)
		return
	}
	if dir != "" {
		_ = os.WriteFile(filepath.Join(dir, name+ext), data, 0o644)
	}
	if logPictures {
		t.Logf("SCREENSHOT %s%s %s", name, ext, base64.StdEncoding.EncodeToString(data))
	}
}

// snapshot is a PNG of what the window shows, drawn by the controls
// themselves. Window's thread only.
func snapshot(u *ui) []byte {
	bounds := objc.Send[nsRect](u.content, sel("bounds"))
	rep := u.content.Send(sel("bitmapImageRepForCachingDisplayInRect:"), bounds)
	if rep == 0 {
		return nil
	}
	u.content.Send(sel("cacheDisplayInRect:toBitmapImageRep:"), bounds, rep)
	const pngFile = 4
	data := rep.Send(sel("representationUsingType:properties:"), pngFile, cls("NSDictionary").Send(sel("dictionary")))
	if data == 0 {
		return nil
	}
	file := filepath.Join(os.TempDir(), fmt.Sprintf("windstream-test-%d.png", os.Getpid()))
	defer os.Remove(file)
	if !objc.Send[bool](data, sel("writeToFile:atomically:"), nsString(file), true) {
		return nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	// The controls draw on a clear background (the window's own grey is
	// not theirs): put that grey behind them.
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return raw
	}
	out := image.NewRGBA(img.Bounds())
	draw.Draw(out, out.Bounds(), image.NewUniform(color.RGBA{236, 236, 236, 255}), image.Point{}, draw.Src)
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Over)
	var buf bytes.Buffer
	if png.Encode(&buf, out) != nil {
		return raw
	}
	return buf.Bytes()
}

// screenPicture is a picture of the whole screen (best effort: macOS may
// not allow one).
func screenPicture(t *testing.T, name string) {
	t.Helper()
	if os.Getenv("WINDSTREAM_TEST_SHOTS") == "" && !logPictures {
		return
	}
	file := filepath.Join(t.TempDir(), "screen.jpg")
	out, err := exec.Command("/usr/sbin/screencapture", "-x", "-t", "jpg", file).CombinedOutput()
	if err != nil {
		t.Logf("picture %s: screencapture: %v %s", name, err, out)
		return
	}
	// Smaller, so the log stays readable.
	_ = exec.Command("/usr/bin/sips", "-Z", "1400", "-s", "formatOptions", "60", file).Run()
	data, _ := os.ReadFile(file)
	keep(t, name, ".jpg", data)
}

// cramped lists the controls on screen whose words do not fit them, and
// the ones that reach past the edge of the screen or tab they sit in.
func cramped(u *ui) []string {
	var out []string
	for _, c := range u.all {
		if !c.visible() {
			continue
		}
		pw, ph := u.clientW, u.clientH
		if c.parent != nil {
			pw, ph = c.parent.w, c.parent.h
		}
		if (c.h > 0 && c.w > 0) && (c.x < 0 || c.y < 0 || c.x+c.w > pw || c.y+c.h > ph) {
			words := c.text
			if len(words) > 50 {
				words = words[:50] + "…"
			}
			out = append(out, fmt.Sprintf("%q at %d,%d (%d by %d) reaches outside its %d by %d area", words, c.x, c.y, c.w, c.h, pw, ph))
		}
		if c.kind == kindBox {
			continue
		}
		if wide, tall := c.overflow(); wide > 1 || tall > 1 {
			words := c.text
			if len(words) > 50 {
				words = words[:50] + "…"
			}
			out = append(out, fmt.Sprintf("%q (%d by %d) is short of %.0f points across and %.0f down", words, c.w, c.h, max(wide, 0), max(tall, 0)))
		}
	}
	return out
}

// Opens the real window against a real control panel on a Mac with no
// account, over the real socket, and goes through what a new user does:
// create the account (username, password), turn on two-step sign-in with
// a code from the authenticator key shown, land on the control panel, look
// at every tab, add and delete a second account, save the logs, sign out,
// and sign in again.
func TestWindowSetupMFAAndSignIn(t *testing.T) {
	needWindow(t)
	dir := t.TempDir()
	srv := startServer(t, dir, testBridge(t, dir))
	link := linkTo(dir)
	defer link.Close()
	var mu sync.Mutex
	var calls []string
	var uninstallAsked string
	api := window.API(func(method, path, body string) (control.BridgeResponse, error) {
		mu.Lock()
		calls = append(calls, method+" "+path)
		if path == "/api/uninstall" {
			// The one request that never reaches the server here: this
			// test's server has no Mac to remove Windstream from
			// (TestInstallOpenAndRemove does that for real).
			uninstallAsked = body
			mu.Unlock()
			return control.BridgeResponse{Status: 200, Body: "{}"}, nil
		}
		mu.Unlock()
		return link.Call(method, path, body)
	})
	downloads := t.TempDir()
	oldDownloads := downloadsDir
	downloadsDir = func() string { return downloads }
	defer func() { downloadsDir = oldDownloads }()

	var win *panelUI
	onApp(t, func() {
		var err error
		if win, err = newPanelUI(api); err != nil {
			t.Errorf("the window could not be made: %v", err)
			return
		}
		win.u.show()
	})
	if win == nil {
		t.FailNow()
	}
	u := win.u
	defer onApp(t, u.close)

	screen := func(name string) func() bool { return func() bool { return win.screen == name && !win.busy } }
	onScreenNow := func() (name string) {
		onApp(t, func() { name = win.screen })
		return name
	}
	typeIn := func(c *widget, text string) { onApp(t, func() { c.setText(text) }) }
	read := func(c *widget) (s string) {
		onApp(t, func() { s = c.value() })
		return s
	}
	shot := func(name string) {
		var data []byte
		onApp(t, func() {
			u.content.Send(sel("display"))
			data = snapshot(u)
		})
		keep(t, name, ".png", data)
	}
	fits := func(where string) {
		t.Helper()
		var bad []string
		onApp(t, func() { bad = cramped(u) })
		for _, b := range bad {
			t.Errorf("%s: %s", where, b)
		}
	}
	shows := func(where string, cs ...*widget) {
		t.Helper()
		hidden := 0
		onApp(t, func() {
			for _, c := range cs {
				if !c.visible() {
					hidden++
				}
			}
		})
		if hidden > 0 {
			t.Errorf("%s: %d of its controls are not on screen", where, hidden)
		}
	}

	// answer presses a button that asks a question first, and answers the
	// question macOS then shows (0: Yes, 1: No). The press comes from a
	// timer, like a press of the mouse: the question gets its own turn.
	answer := func(c *widget, button int) (asks string) {
		t.Helper()
		onApp(t, func() {
			c.view.Send(sel("performSelector:withObject:afterDelay:"), sel("performClick:"), objc.ID(0), 0.0)
		})
		if !until(t, "the question after pressing "+c.text, func() bool { return u.alert != 0 }) {
			return ""
		}
		onApp(t, func() {
			asks = goString(u.alert.Send(sel("messageText")))
			u.alert.Send(sel("buttons")).Send(sel("objectAtIndex:"), button).Send(sel("performClick:"), objc.ID(0))
			nudge()
		})
		until(t, "the question going away", func() bool { return u.alert == 0 })
		return asks
	}
	button := func(text string) (found *widget) {
		t.Helper()
		onApp(t, func() {
			for _, c := range u.all {
				if c.kind == kindButton && c.text == text && c.visible() {
					found = c
				}
			}
		})
		if found == nil {
			t.Fatalf("no %s button on screen", text)
		}
		return found
	}

	// First run: the account.
	if !until(t, "the first-run screen", screen("setup1")) {
		return
	}
	shows("create account", win.setupUser, win.setupPass, win.setupConfirm, u.byID[idSetupContinue])
	fits("create account")
	shot("mac-01-create-account")
	typeIn(win.setupUser, "tester")
	typeIn(win.setupPass, testPassword)
	typeIn(win.setupConfirm, "something else")
	click(t, u.byID[idSetupContinue])
	until(t, "a note that the passwords differ", func() bool { return win.setupError.value() == "Passwords don't match" })
	typeIn(win.setupPass, "short")
	typeIn(win.setupConfirm, "short")
	click(t, u.byID[idSetupContinue])
	until(t, "the server refusing a short password", func() bool {
		return !win.busy && strings.Contains(win.setupError.value(), "at least 12")
	})
	fits("create account, password refused")
	shot("mac-02-short-password")
	typeIn(win.setupPass, testPassword)
	typeIn(win.setupConfirm, testPassword)
	click(t, u.byID[idSetupContinue])

	// First run: two-step sign-in.
	if !until(t, "the two-step screen", screen("setup2")) {
		return
	}
	var modules int
	var drawn bool
	onApp(t, func() {
		modules = len(win.setupQR.qr)
		drawn = win.setupQR.view.Send(sel("image")) != 0
	})
	if modules < 21 || !drawn {
		t.Errorf("no QR code on the two-step screen (%d modules, picture %v)", modules, drawn)
	}
	secret := strings.ReplaceAll(read(win.setupKey), " ", "")
	if len(secret) != 32 {
		t.Errorf("authenticator key on screen has %d characters, want 32", len(secret))
	}
	shows("two-step", win.setupQR, win.setupKey, win.setupCode, u.byID[idSetupFinish], u.byID[idSetupBack])
	fits("two-step")
	shot("mac-03-two-step") // the throwaway key of a temporary account
	good, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Errorf("the key on screen is not an authenticator key: %v", err)
		return
	}
	// The code box takes six digits and nothing else, typed as a person
	// types them.
	var typed string
	onApp(t, func() {
		win.setupCode.focus()
		if ed := win.setupCode.view.Send(sel("currentEditor")); ed != 0 {
			ed.Send(sel("insertText:"), nsString("12ab34 5678"))
		}
		typed = win.setupCode.value()
	})
	if typed != "123456" {
		t.Errorf("typing \"12ab34 5678\" into the code box left %q, want \"123456\"", typed)
	}
	typeIn(win.setupCode, wrongCode(secret))
	click(t, u.byID[idSetupFinish])
	until(t, "a wrong code being refused", func() bool { return !win.busy && win.setupCodeError.value() != "" })
	if now := onScreenNow(); now != "setup2" {
		t.Errorf("a wrong code led to %q", now)
	}
	fits("two-step, code refused")
	typeIn(win.setupCode, good)
	click(t, u.byID[idSetupFinish])

	// The control panel.
	if !until(t, "the control panel after setup", screen("dash")) {
		return
	}
	if got := read(win.dashUser); got != "Signed in as tester" {
		t.Errorf("control panel says %q", got)
	}
	if read(win.setupPass) != "" || read(win.setupConfirm) != "" || read(win.setupKey) != "" || read(win.setupCode) != "" {
		t.Error("the password, the code or the authenticator key stayed in the window after setup")
	}
	tabs := []struct {
		name  string
		shows []*widget
	}{
		{"home", []*widget{win.homeLink, win.homeEngine, win.homeDeps}},
		{"internet", []*widget{win.netRouter, win.netPublic, win.netHTTPS, win.netMedia}},
		{"settings", []*widget{win.setRes, win.setFPS, win.setBitrate, win.setEncoder, win.setCodec, win.setMonitor, win.setPeople}},
		{"accounts", []*widget{win.accList, win.accSignOut, win.accDelete, win.addUser, win.addPass}},
		{"updates", []*widget{win.updLine}},
		{"help", []*widget{win.helpLog, win.helpRemoveData}},
	}
	for i, tab := range tabs {
		var page bool
		var wrong int
		onApp(t, func() {
			// As a click on the tab does it: select, then tell the window.
			win.tabs.view.Send(sel("setSelectedSegment:"), i)
			win.tabs.view.Send(sel("sendAction:to:"), sel("clicked:"), helper)
			page = win.pages[i].visible()
			for j, other := range win.pages {
				if j != i && other.visible() {
					wrong++
				}
			}
		})
		if !page || wrong > 0 {
			t.Errorf("tab %s: page shown %v, %d other pages showing", tab.name, page, wrong)
		}
		shows("tab "+tab.name, tab.shows...)
		fits("tab " + tab.name)
		shot(fmt.Sprintf("mac-%02d-%s", 4+i, tab.name))
	}
	// What the drop-downs offer is what a Mac has.
	var encoders, people string
	onApp(t, func() { encoders, people = win.setEncoder.lines, win.setPeople.choice() })
	if encoders == "" || people == "" {
		t.Errorf("Settings: encoder list %q, people %q", encoders, people)
	}

	// Accounts: add a second one (with its own authenticator), then
	// delete it, answering the real question macOS shows.
	selectTab := func(i int) {
		onApp(t, func() {
			win.tabs.view.Send(sel("setSelectedSegment:"), i)
			win.tabs.view.Send(sel("sendAction:to:"), sel("clicked:"), helper)
		})
	}
	selectTab(3)
	var accounts string
	onApp(t, func() { accounts = win.accList.lines })
	if !strings.Contains(accounts, "tester (you)") || strings.Contains(accounts, "no 2-step code") {
		t.Errorf("Accounts lists %q", accounts)
	}
	typeIn(win.addUser, "second")
	typeIn(win.addPass, testPassword)
	click(t, button("Continue"))
	if until(t, "the new account's authenticator key", func() bool { return win.accAdd.visible() && !win.busy }) {
		fits("add account")
		shot("mac-10-add-account")
		key2 := strings.ReplaceAll(read(win.addKey), " ", "")
		code2, err := auth.TOTPCode(key2, time.Now())
		if err != nil {
			t.Errorf("the second account's key is not an authenticator key: %v", err)
		}
		typeIn(win.addCode, code2)
		click(t, button("Add account"))
		until(t, "the second account in the list", func() bool {
			return !win.busy && win.accMain.visible() && strings.Contains(win.accList.lines, "second")
		})
		if read(win.addPass) != "" || read(win.addKey) != "" {
			t.Error("the new account's password or key stayed in the window")
		}
		// Select it and delete it: first a No, which keeps it, then a Yes.
		onApp(t, func() {
			for i, line := range win.accList.rows {
				if strings.Contains(line, "second") {
					win.accList.selectRow(i)
				}
			}
			win.syncAccounts()
		})
		if asks := answer(win.accDelete, 1); asks != "Delete second?" {
			t.Errorf("the question reads %q", asks)
		}
		time.Sleep(time.Second)
		if r := srvState(t, dir); len(r) != 2 {
			t.Errorf("after answering No, the accounts are %v", r)
		}
		answer(win.accDelete, 0)
		until(t, "the second account gone from the list", func() bool {
			return !win.busy && !strings.Contains(win.accList.lines, "second")
		})
	}
	if r := srvState(t, dir); len(r) != 1 || r[0] != "tester" {
		t.Errorf("accounts on the server after adding and deleting one: %v", r)
	}

	// Help: the logs are saved as a zip file, and copied as text.
	selectTab(5)
	save, copyLog := button("Save logs"), button("Copy recent activity")
	click(t, save)
	until(t, "the logs being saved", func() bool {
		return !win.busy && strings.Contains(win.helpNote.value(), "Saved to your Downloads folder")
	})
	saved, _ := filepath.Glob(filepath.Join(downloads, "*.zip"))
	if len(saved) != 1 {
		t.Errorf("saved logs: %v (%q)", saved, read(win.helpNote))
	} else if zr, err := zip.OpenReader(saved[0]); err != nil || len(zr.File) == 0 {
		t.Errorf("the saved logs are not a zip file with something in it: %v", err)
	} else {
		zr.Close()
	}
	click(t, copyLog)
	var board string
	onApp(t, func() {
		board = goString(cls("NSPasteboard").Send(sel("generalPasteboard")).Send(sel("stringForType:"), nsString("public.utf8-plain-text")))
	})
	if !strings.Contains(board, "Windstream 9.9.9") {
		t.Errorf("Copy recent activity put %q on the clipboard", board[:min(len(board), 80)])
	}
	fits("help after saving")

	// Sign out, a wrong password, and back in.
	click(t, u.byID[idDashSignOut])
	if !until(t, "the sign-in screen after signing out", screen("login")) {
		return
	}
	shows("sign in", win.loginUser, win.loginPass, u.byID[idLoginButton])
	typeIn(win.loginUser, "tester")
	typeIn(win.loginPass, "not the password")
	click(t, u.byID[idLoginButton])
	until(t, "a wrong password being refused", func() bool { return !win.busy && win.loginError.value() != "" })
	if now := onScreenNow(); now != "login" {
		t.Errorf("a wrong password led to %q", now)
	}
	fits("sign in, password refused")
	shot("mac-11-sign-in")
	typeIn(win.loginPass, testPassword)
	click(t, u.byID[idLoginButton])
	if until(t, "the control panel after signing in", screen("dash")) {
		if read(win.loginPass) != "" {
			t.Error("the password stayed in the sign-in box")
		}
	}

	// The server going away is said in the window, and the window finds
	// the next one by itself: signed out, the account kept.
	srv.close()
	until(t, "the window saying the server is gone", func() bool {
		return win.screen == "wait" && strings.Contains(win.waitText.value(), "keeps trying")
	})
	fits("server gone")
	shot("mac-12-server-gone")
	startServer(t, dir, testBridge(t, dir))
	if !until(t, "the sign-in screen once the server is back", screen("login")) {
		return
	}
	typeIn(win.loginUser, "tester")
	typeIn(win.loginPass, testPassword)
	click(t, u.byID[idLoginButton])
	if !until(t, "the control panel on the new server", screen("dash")) {
		return
	}

	// Uninstall, as far as the window goes: the question, a No that sends
	// nothing, then a Yes that asks the server (with the box that also
	// deletes the accounts ticked) and says the window is about to close.
	selectTab(5)
	left := 0
	onApp(t, func() { win.onLeaving = func() { left++ } })
	click(t, win.helpRemoveData)
	if asks := answer(button("Uninstall"), 1); asks != "Uninstall Windstream from this Mac?" {
		t.Errorf("the question reads %q", asks)
	}
	time.Sleep(time.Second)
	mu.Lock()
	asked := uninstallAsked
	mu.Unlock()
	if asked != "" || onScreenNow() != "dash" {
		t.Errorf("answering No still asked the server to uninstall (%q), or left the control panel", asked)
	}
	answer(button("Uninstall"), 0)
	until(t, "the window saying it is about to close", func() bool {
		return win.leaving && win.screen == "wait" && win.waitText.value() == "This window closes by itself."
	})
	mu.Lock()
	asked = uninstallAsked
	mu.Unlock()
	if asked != `{"remove_data":true}` {
		t.Errorf("uninstall asked the server %q", asked)
	}
	var told int
	onApp(t, func() { told = left })
	if told != 1 {
		t.Errorf("the window's program was told %d times that Windstream is being removed", told)
	}
	fits("being removed")
	shot("mac-13-being-removed")

	mu.Lock()
	defer mu.Unlock()
	if len(calls) == 0 || calls[0] != "GET /api/state" {
		t.Errorf("first request: %v", calls[:min(len(calls), 3)])
	}
	t.Logf("%d requests", len(calls))
}

// srvState is the names of the accounts the server at dir has.
func srvState(t *testing.T, dir string) []string {
	t.Helper()
	l := linkTo(dir)
	defer l.Close()
	if code, _ := post(t, l, "/api/login", map[string]string{"username": "tester", "password": testPassword}); code != 200 {
		t.Errorf("the account made in the window cannot sign in: %d", code)
		return nil
	}
	var names []string
	users, _ := state(t, l)["users"].([]any)
	for _, usr := range users {
		m, _ := usr.(map[string]any)
		if m["totp"] != true {
			t.Errorf("account %v has no two-step sign-in", m["name"])
		}
		names = append(names, fmt.Sprint(m["name"]))
	}
	return names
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

// Closing the window (its red button) ends the window's program, and with
// it the sign-in; the streaming server is another program.
func TestClosingTheWindowQuitsItsProgram(t *testing.T) {
	needWindow(t)
	var u *ui
	onApp(t, func() {
		var err error
		if u, err = newUI("Windstream", 320, 200); err != nil {
			t.Errorf("window: %v", err)
			return
		}
		u.show()
	})
	if u == nil {
		t.FailNow()
	}
	defer onApp(t, u.close)
	before := quitAsked.Load()
	onApp(t, func() { u.win.Send(sel("performClose:"), objc.ID(0)) })
	for deadline := time.Now().Add(15 * time.Second); quitAsked.Load() == before; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("closing the window did not make its program quit")
		}
	}
}

func TestWindowLockAllowsOneWindow(t *testing.T) {
	dir := t.TempDir()
	first, holder, err := lockWindow(dir)
	if err != nil || first == nil || holder != 0 {
		t.Fatalf("first window: %v, holder %d, %v", first, holder, err)
	}
	second, holder, err := lockWindow(dir)
	if err != nil || second != nil || holder != os.Getpid() {
		t.Fatalf("second window: %v, holder %d (want none, and this program %d), %v", second, holder, os.Getpid(), err)
	}
	first.release()
	first.release() // twice does no harm
	third, _, err := lockWindow(dir)
	if err != nil || third == nil {
		t.Fatalf("a window after the first one closed: %v %v", third, err)
	}
	third.release()
}

// buildProgram builds the Windstream program the way a release does, as a
// bare program, or inside an app bundle when bundleVersion is given.
func buildProgram(t *testing.T, version, bundleDir string) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go tool to build Windstream with")
	}
	out := filepath.Join(t.TempDir(), "Windstream")
	if bundleDir != "" {
		out = filepath.Join(bundleDir, AppName, "Contents", "MacOS", "Windstream")
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, AppName, "Contents", "Info.plist"), []byte(InfoPlist(version)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(goTool, "build", "-trimpath", "-ldflags", "-X main.version="+version, "-o", out, "github.com/coral-coder/windstream/cmd/windstream")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building Windstream: %v\n%s", err, b)
	}
	if bundleDir != "" {
		if b, err := exec.Command("/usr/bin/codesign", "--force", "--deep", "--sign", "-", filepath.Join(bundleDir, AppName)).CombinedOutput(); err != nil {
			t.Fatalf("signing the test app: %v\n%s", err, b)
		}
		return filepath.Join(bundleDir, AppName)
	}
	return out
}

// logHas waits for the window's own log to say something.
func logHas(t *testing.T, file, what string, within time.Duration) bool {
	t.Helper()
	for deadline := time.Now().Add(within); ; time.Sleep(100 * time.Millisecond) {
		b, _ := os.ReadFile(file)
		if strings.Contains(string(b), what) {
			return true
		}
		if time.Now().After(deadline) {
			t.Errorf("the window's log never said %q; it says:\n%s", what, b)
			return false
		}
	}
}

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

// Runs the built program as the window (`--window`), as opening the app
// does, against a real control panel with no account behind the real
// socket. The window must come up on the first-run screen, show the
// sign-in screen once the account exists, stay the only window when the
// app is opened again, and leave nothing locked when it ends.
func TestWindowProgram(t *testing.T) {
	needWindow(t)
	exe := buildProgram(t, "9.9.9", "")
	// A home folder of its own: the program keeps its files, and finds the
	// server, under the user's home.
	home, err := os.MkdirTemp("/tmp", "ws-home-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	dataDir := filepath.Join(home, "Library", "Application Support", "Windstream")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	startServer(t, dataDir, testBridge(t, dataDir))
	logFile := filepath.Join(dataDir, "logs", windowLogName)

	start := func() *exec.Cmd {
		cmd := exec.Command(exe, "--window")
		cmd.Env = append(os.Environ(), "HOME="+home)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd
	}
	first := start()
	exited := make(chan error, 1)
	go func() { exited <- first.Wait() }()
	defer func() { _ = first.Process.Kill() }()

	if !logHas(t, logFile, "window showing", 60*time.Second) ||
		!logHas(t, logFile, "talking to the server, version 9.9.9", 30*time.Second) ||
		!logHas(t, logFile, "screen: setup1", 30*time.Second) {
		return
	}
	if b, _ := os.ReadFile(windowLockPath(dataDir)); strings.TrimSpace(string(b)) != strconv.Itoa(first.Process.Pid) {
		t.Errorf("the window lock names %q, want the window's program %d", b, first.Process.Pid)
	}
	time.Sleep(time.Second)
	screenPicture(t, "mac-program-01-first-run")

	// The account is made (here from outside, through the same socket):
	// the window moves on to its sign-in screen.
	l := linkTo(dataDir)
	defer l.Close()
	code, begin := post(t, l, "/api/setup/begin", map[string]string{"username": "tester", "password": testPassword})
	secret, _ := begin["secret"].(string)
	token, _ := begin["token"].(string)
	totp, err := auth.TOTPCode(secret, time.Now())
	if code != 200 || err != nil {
		t.Fatalf("setup begin: %d %v", code, err)
	}
	if code, m := post(t, l, "/api/setup/finish", map[string]string{"token": token, "code": totp}); code != 200 {
		t.Fatalf("setup finish: %d %v", code, m)
	}
	if !logHas(t, logFile, "screen: login", 30*time.Second) {
		return
	}
	time.Sleep(time.Second)
	screenPicture(t, "mac-program-02-sign-in")

	// Opening it again starts no second window: the first one is told to
	// come forward, and the newcomer ends.
	second := start()
	done := make(chan error, 1)
	go func() { done <- second.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("the second window ended with %v", err)
		}
	case <-time.After(30 * time.Second):
		_ = second.Process.Kill()
		t.Error("a second window stayed open beside the first")
	}
	logHas(t, logFile, "opened again: coming to the front", 15*time.Second)
	select {
	case err := <-exited:
		t.Fatalf("the first window ended when the app was opened again: %v", err)
	default:
	}

	// Ending the window leaves the lock free for the next one.
	_ = first.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(15 * time.Second):
		t.Fatal("the window's program did not end")
	}
	lock, holder, err := lockWindow(dataDir)
	if err != nil || lock == nil {
		t.Fatalf("after the window ended its lock is still held (by %d): %v", holder, err)
	}
	lock.release()
}

// processes lists the running programs whose command line holds what.
func processes(what string) (pids []int, lines []string) {
	out, _ := exec.Command("/bin/ps", "-axo", "pid=,command=").Output()
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, what) {
			continue
		}
		pid, err := strconv.Atoi(strings.Fields(line)[0])
		if err != nil || pid == os.Getpid() {
			continue
		}
		pids, lines = append(pids, pid), append(lines, line)
	}
	return pids, lines
}

// lockHolder is the program that holds the window lock in dataDir (0 if
// none does).
func lockHolder(dataDir string) int {
	b, _ := os.ReadFile(windowLockPath(dataDir))
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if !alive(pid) {
		return 0
	}
	return pid
}

func eventually(within time.Duration, ok func() bool) bool {
	for deadline := time.Now().Add(within); ; time.Sleep(250 * time.Millisecond) {
		if ok() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

func tail(file string, lines int) string {
	b, _ := os.ReadFile(file)
	all := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return strings.Join(all, "\n")
}

// Installs the real app on this Mac the way a person does, by opening a
// downloaded copy, and follows it through: the app lands in Applications,
// its login item runs the server, the Windstream window opens on the
// first-run screen with no browser and no local port, the account and its
// authenticator are set up against the installed server, the app opened
// again shows the one window, a closed window opens again, and Uninstall
// removes all of it.
//
// It changes this Mac, so it runs only with WINDSTREAM_TEST_INSTALL=1, and
// never on a Mac that has Windstream.
func TestInstallOpenAndRemove(t *testing.T) {
	needWindow(t)
	if os.Getenv("WINDSTREAM_TEST_INSTALL") == "" {
		t.Skip("set WINDSTREAM_TEST_INSTALL=1 (installs Windstream on this Mac, then removes it)")
	}
	target, dataDir, plist := installTarget(), DataDir(), agentPlistPath()
	for _, p := range []string{target, plist, dataDir} {
		if _, err := os.Lstat(p); err == nil {
			t.Skipf("this Mac already has Windstream (%s): not touching it", p)
		}
	}
	src := os.Getenv("WINDSTREAM_TEST_ADHOC_APP")
	if src == "" {
		src = buildProgram(t, "99.0.0", t.TempDir())
	}
	version := bundleVersion(src)
	if version == "" {
		t.Fatalf("%s is not a Windstream app", src)
	}
	download := filepath.Join(t.TempDir(), "Downloads", AppName)
	if err := os.MkdirAll(filepath.Dir(download), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("/usr/bin/ditto", src, download).CombinedOutput(); err != nil {
		t.Fatalf("copying the app: %v %s", err, out)
	}
	program := filepath.Join(target, "Contents", "MacOS", "Windstream")
	logFile := filepath.Join(dataDir, "logs", windowLogName)
	report := func() {
		_, ps := processes("Windstream")
		t.Logf("programs:\n%s", strings.Join(ps, "\n"))
		t.Logf("the window's log:\n%s", tail(logFile, 40))
		t.Logf("the server's log:\n%s", tail(filepath.Join(dataDir, "logs", "agent.log"), 40))
		out, _ := exec.Command("/bin/launchctl", "print", "gui/"+uid()+"/"+Label).CombinedOutput()
		t.Logf("the login item:\n%s", tail0(string(out), 25))
		out, _ = exec.Command("/usr/bin/lsappinfo", "list").CombinedOutput()
		for _, block := range strings.Split(string(out), "\n\n") {
			if strings.Contains(block, "indstream") {
				t.Logf("as macOS lists it:\n%s", block)
			}
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			report()
		}
		// Whatever happened, this Mac ends up without Windstream.
		_ = exec.Command("/bin/launchctl", "bootout", "gui/"+uid()+"/"+Label).Run()
		for _, dir := range []string{target, download} {
			pids, _ := processes(dir + "/Contents/MacOS/Windstream")
			for _, pid := range pids {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		_ = os.RemoveAll(target)
		_ = os.Remove(plist)
		_ = os.RemoveAll(dataDir)
	})

	// Open the downloaded copy.
	if out, err := exec.Command("/usr/bin/open", download).CombinedOutput(); err != nil {
		t.Fatalf("opening the downloaded app: %v %s", err, out)
	}
	if !eventually(2*time.Minute, func() bool { return socketVersion(dataDir) != "" }) {
		t.Fatal("two minutes after opening the app, its server does not answer")
	}
	if got := socketVersion(dataDir); got != version {
		t.Errorf("the server says it is version %q; the app is %q", got, version)
	}
	if got := bundleVersion(target); got != version {
		t.Errorf("%s holds version %q, want %q", target, got, version)
	}
	if b, _ := os.ReadFile(plist); plistProgram(string(b)) != program {
		t.Errorf("the login item runs %q, want %q", plistProgram(string(b)), program)
	}
	if !logHas(t, logFile, "window showing", time.Minute) ||
		!logHas(t, logFile, "talking to the server, version "+version, 30*time.Second) ||
		!logHas(t, logFile, "screen: setup1", 30*time.Second) {
		return
	}
	first := lockHolder(dataDir)
	if _, lines := processes(program + " --window"); first == 0 || len(lines) != 1 || !strings.HasPrefix(lines[0], strconv.Itoa(first)+" ") {
		t.Errorf("want one window, the installed app's, holding the window lock (%d); running:\n%s", first, strings.Join(lines, "\n"))
	}
	if !eventually(20*time.Second, func() bool {
		pids, _ := processes(download)
		return len(pids) == 0
	}) {
		t.Error("the downloaded copy is still running after it installed the app")
	}
	agents, _ := processes(program + " --agent")
	if len(agents) != 1 {
		t.Errorf("want one server (the login item), found %d", len(agents))
	}
	// The control panel is the window: nothing listens on the old local
	// port, and no address of one is written down.
	if c, err := net.DialTimeout("tcp", "127.0.0.1:47333", 2*time.Second); err == nil {
		c.Close()
		t.Error("something listens on 127.0.0.1:47333: the control panel should have no port")
	}
	if _, err := os.Stat(panelURLFile()); err == nil {
		t.Error("the server wrote down a web address for its control panel")
	}
	time.Sleep(2 * time.Second)
	screenPicture(t, "mac-install-01-first-run")

	// First-run setup against the installed server, over the socket the
	// window uses: the account, its authenticator, and signing in.
	l := linkTo(dataDir)
	defer l.Close()
	if st := state(t, l); st["setup_needed"] != true || st["logged_in"] == true {
		t.Fatalf("a new install answers %v", st)
	}
	code, begin := post(t, l, "/api/setup/begin", map[string]string{"username": "tester", "password": testPassword})
	secret, _ := begin["secret"].(string)
	token, _ := begin["token"].(string)
	if code != 200 || secret == "" {
		t.Fatalf("setup begin: %d", code)
	}
	if code, _ := post(t, l, "/api/setup/finish", map[string]string{"token": token, "code": wrongCode(secret)}); code == 200 {
		t.Fatal("the installed server accepted a wrong authenticator code")
	}
	totp, _ := auth.TOTPCode(secret, time.Now())
	if code, m := post(t, l, "/api/setup/finish", map[string]string{"token": token, "code": totp}); code != 200 {
		t.Fatalf("setup finish: %d %v", code, m["error"])
	}
	if code, _ := post(t, l, "/api/login", map[string]string{"username": "tester", "password": "not the password"}); code == 200 {
		t.Fatal("the installed server accepted a wrong password")
	}
	if code, m := post(t, l, "/api/login", map[string]string{"username": "tester", "password": testPassword}); code != 200 {
		t.Fatalf("sign-in: %d %v", code, m["error"])
	}
	st := state(t, l)
	if st["logged_in"] != true || st["user"] != "tester" || st["setup_needed"] == true {
		t.Errorf("after setup and sign-in: logged_in %v, user %v, setup_needed %v", st["logged_in"], st["user"], st["setup_needed"])
	}
	// The window was only watching: it now asks for the sign-in.
	logHas(t, logFile, "screen: login", 30*time.Second)
	time.Sleep(2 * time.Second)
	screenPicture(t, "mac-install-02-sign-in")

	// The window itself against the installed server. macOS lets no
	// program type into another program's window without the user's say,
	// so this is the app's own window code and socket, made in this test.
	liveWindow(t, dataDir, l)

	// Opening the app again (as from Launchpad) with the window open:
	// still the one window.
	if out, err := exec.Command("/usr/bin/open", target).CombinedOutput(); err != nil {
		t.Errorf("opening the installed app again: %v %s", err, out)
	}
	time.Sleep(5 * time.Second)
	if _, lines := processes(program + " --window"); lockHolder(dataDir) != first || len(lines) != 1 {
		t.Errorf("after opening the app again, want the same one window (%d); running:\n%s", first, strings.Join(lines, "\n"))
	}
	t.Logf("opened again with the window open; the window's log:\n%s", tail(logFile, 6))
	if now, _ := processes(program + " --agent"); len(now) != 1 || len(agents) != 1 || now[0] != agents[0] {
		t.Errorf("opening the app again restarted the server (was %v, now %v)", agents, now)
	}

	// The window is closed (its program ends); the server keeps running.
	// Opening the app brings a new window.
	_ = syscall.Kill(first, syscall.SIGTERM)
	if !eventually(15*time.Second, func() bool { return !alive(first) }) {
		t.Fatal("the window's program did not end")
	}
	if got := socketVersion(dataDir); got != version {
		t.Errorf("with the window closed the server answers %q", got)
	}
	if out, err := exec.Command("/usr/bin/open", target).CombinedOutput(); err != nil {
		t.Errorf("opening the installed app: %v %s", err, out)
	}
	second := 0
	if !eventually(45*time.Second, func() bool {
		second = lockHolder(dataDir)
		return second != 0 && second != first
	}) {
		t.Error("opening the app with its window closed brought no new window")
		report()
	} else if !eventually(30*time.Second, func() bool {
		log := tail(logFile, 200)
		return strings.Count(log, "window showing") == 2 && strings.Count(log, "screen: login") == 2
	}) {
		// The new window asks for the sign-in again: the old window's
		// sign-in ended with it.
		t.Errorf("the new window did not come up asking for the sign-in; the window's log:\n%s", tail(logFile, 20))
	}
	if now, _ := processes(program + " --agent"); len(now) != 1 || len(agents) != 1 || now[0] != agents[0] {
		t.Errorf("opening the window restarted the server (was %v, now %v)", agents, now)
	}
	time.Sleep(2 * time.Second)
	screenPicture(t, "mac-install-03-opened-again")
	_, ps := processes("Windstream.app")
	t.Logf("programs before uninstalling:\n%s", strings.Join(ps, "\n"))

	// Uninstall, as the window's Uninstall button asks for it, accounts
	// and settings included.
	if code, m := post(t, l, "/api/uninstall", map[string]bool{"remove_data": true}); code != 200 {
		t.Fatalf("uninstall: %d %v", code, m["error"])
	}
	gone := func(p string) bool { _, err := os.Lstat(p); return os.IsNotExist(err) }
	if !eventually(45*time.Second, func() bool {
		agents, _ := processes(program + " --agent")
		return gone(target) && gone(plist) && gone(dataDir) && len(agents) == 0 && socketVersion(dataDir) == ""
	}) {
		agents, _ := processes(program + " --agent")
		t.Errorf("after uninstalling: app gone %v, login item gone %v, accounts and settings gone %v, servers running %d",
			gone(target), gone(plist), gone(dataDir), len(agents))
	}
	if out, err := exec.Command("/bin/launchctl", "print", "gui/"+uid()+"/"+Label).CombinedOutput(); err == nil {
		t.Errorf("the login item is still known to macOS after uninstalling:\n%s", tail0(string(out), 12))
	}
}

// liveWindow signs in to the installed server through the Windstream
// window (made in this test), looks at every tab with the running
// server's own answers, saves a setting and signs out. check is a second,
// signed-in connection used to see what the server then holds.
func liveWindow(t *testing.T, dataDir string, check *window.Link) {
	t.Helper()
	link := linkTo(dataDir)
	defer link.Close()
	var win *panelUI
	onApp(t, func() {
		var err error
		if win, err = newPanelUI(window.API(link.Call)); err != nil {
			t.Errorf("the window could not be made: %v", err)
			return
		}
		win.u.show()
	})
	if win == nil {
		return
	}
	u := win.u
	defer onApp(t, u.close)
	screen := func(name string) func() bool { return func() bool { return win.screen == name && !win.busy } }
	typeIn := func(c *widget, text string) { onApp(t, func() { c.setText(text) }) }
	read := func(c *widget) (s string) {
		onApp(t, func() { s = c.value() })
		return s
	}
	shot := func(name string) {
		var data []byte
		onApp(t, func() {
			u.content.Send(sel("display"))
			data = snapshot(u)
		})
		keep(t, name, ".png", data)
	}
	fits := func(where string) {
		t.Helper()
		var bad []string
		onApp(t, func() { bad = cramped(u) })
		for _, b := range bad {
			t.Errorf("%s: %s", where, b)
		}
	}
	button := func(text string) (found *widget) {
		onApp(t, func() {
			for _, c := range u.all {
				if c.kind == kindButton && c.text == text && c.visible() {
					found = c
				}
			}
		})
		if found == nil {
			t.Errorf("no %s button on screen", text)
		}
		return found
	}
	selectTab := func(i int) {
		onApp(t, func() {
			win.tabs.view.Send(sel("setSelectedSegment:"), i)
			win.tabs.view.Send(sel("sendAction:to:"), sel("clicked:"), helper)
		})
	}

	// The account exists: the window asks for the sign-in, and refuses a
	// wrong password.
	if !until(t, "the installed server's sign-in screen", screen("login")) {
		return
	}
	typeIn(win.loginUser, "tester")
	typeIn(win.loginPass, "not the password")
	click(t, u.byID[idLoginButton])
	until(t, "a wrong password being refused", func() bool { return !win.busy && win.loginError.value() != "" })
	var on string
	onApp(t, func() { on = win.screen })
	if on != "login" {
		t.Errorf("a wrong password led to %q", on)
	}
	typeIn(win.loginUser, "tester")
	typeIn(win.loginPass, testPassword)
	click(t, u.byID[idLoginButton])
	if !until(t, "the control panel of the installed server", screen("dash")) {
		return
	}
	if got := read(win.dashUser); got != "Signed in as tester" {
		t.Errorf("control panel says %q", got)
	}

	// Every tab, filled with what the running server says. Give the
	// server a moment to work out its address first (it may not manage on
	// this network; the picture shows what it says then).
	eventually(20*time.Second, func() bool { return !strings.Contains(read(win.homeLink), "Working out") })
	for i, name := range []string{"home", "internet", "settings", "accounts", "updates", "help"} {
		selectTab(i)
		var page bool
		onApp(t, func() { page = win.pages[i].visible() })
		if !page {
			t.Errorf("tab %s is not showing", name)
		}
		fits("installed server, tab " + name)
		shot(fmt.Sprintf("mac-live-%02d-%s", 1+i, name))
	}

	// Settings: pick another frame rate, save, and see that the server
	// holds it.
	serverFPS := func() int {
		st := state(t, check)
		set, _ := st["settings"].(map[string]any)
		fps, _ := set["fps"].(float64)
		return int(fps)
	}
	was := serverFPS()
	want := "60"
	if was == 60 {
		want = "30"
	}
	selectTab(2)
	var picked bool
	onApp(t, func() {
		for i, v := range win.setFPS.values {
			if v == want {
				win.setFPS.view.Send(sel("selectItemAtIndex:"), i)
				picked = true
			}
		}
		// As a pick from the menu does it: tell the window.
		win.setFPS.view.Send(sel("sendAction:to:"), sel("clicked:"), helper)
	})
	if !picked {
		t.Errorf("frame rate %s is not offered (server has %d)", want, was)
	} else if save := button("Save"); save != nil {
		click(t, save)
		until(t, "the settings being saved", func() bool { return !win.busy && win.setNote.value() == "Saved" })
		if now := serverFPS(); strconv.Itoa(now) != want {
			t.Errorf("after saving %s fps in the window the server holds %d (was %d)", want, now, was)
		}
		var chosen string
		onApp(t, func() { chosen = win.setFPS.choice() })
		if chosen != want {
			t.Errorf("after saving, the window shows frame rate %q, want %s", chosen, want)
		}
		fits("installed server, settings saved")
		shot("mac-live-07-settings-saved")
	}

	// Internet: ask the server to check again.
	selectTab(1)
	if again := button("Re-check"); again != nil {
		click(t, again)
		until(t, "the check of the internet access", func() bool { return !win.busy })
		fits("installed server, internet checked again")
		shot("mac-live-08-internet-checked")
	}

	// Sign out: back to the sign-in screen, and this window's connection
	// is signed out at the server.
	if out := button("Sign out"); out != nil {
		click(t, out)
		until(t, "the sign-in screen after signing out", screen("login"))
	}
	if r, err := link.Call("GET", "/api/state", ""); err != nil || !strings.Contains(r.Body, `"logged_in":false`) {
		t.Errorf("after signing out in the window, its connection: %v %.200s", err, r.Body)
	}
}

// tail0 is the first lines of text.
func tail0(text string, lines int) string {
	all := strings.Split(text, "\n")
	if len(all) > lines {
		all = all[:lines]
	}
	return strings.Join(all, "\n")
}
