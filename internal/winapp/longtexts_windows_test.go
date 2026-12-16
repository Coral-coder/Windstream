//go:build windows

package winapp

import (
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/control"
	"github.com/coral-coder/windstream/internal/deps"
	"github.com/coral-coder/windstream/internal/window"
)

var procDrawTextW = user32.NewProc("DrawTextW")

// cramped lists the labels on screen whose words need more room than the
// label has: Windows cuts off what does not fit without a word.
func cramped(u *ui) []string {
	const dtWordBreak, dtExpandTabs, dtCalcRect, dtNoPrefix = 0x10, 0x40, 0x400, 0x800
	var out []string
	hdc, _, _ := procGetDC.Call(u.hwnd)
	defer func() { _, _, _ = procReleaseDC.Call(u.hwnd, hdc) }()
	for _, c := range u.all {
		if c.kind != kindLabel || c.text == "" || !c.visible() {
			continue
		}
		old, _, _ := procSelectObject.Call(hdc, u.fonts[c.font])
		rc := rect{right: int32(u.px(c.w))}
		_, _, _ = procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(utf16(c.text))), ^uintptr(0), uintptr(unsafe.Pointer(&rc)),
			dtCalcRect|dtWordBreak|dtExpandTabs|dtNoPrefix)
		_, _, _ = procSelectObject.Call(hdc, old)
		if wide, tall := int(rc.right)-u.px(c.w), int(rc.bottom)-u.px(c.h); wide > 0 || tall > 0 {
			words := c.text
			if len(words) > 50 {
				words = words[:50] + "…"
			}
			out = append(out, fmt.Sprintf("%q (%d by %d) is short of %d pixels across and %d down", words, c.w, c.h, max(wide, 0), max(tall, 0)))
		}
	}
	return out
}

// Fills the control panel with the longest things a PC's server says (a
// link that fails from outside, a restart after a crash, a repaired
// settings file, an update on offer…) and checks on every tab that no
// words are cut off. (Named so that CI's window step, which picks its
// tests by name, runs it.)
func TestPanelWindowShowsControlPanelLongTexts(t *testing.T) {
	if os.Getenv("WINDSTREAM_TEST_WINDOW") == "" {
		t.Skip("set WINDSTREAM_TEST_WINDOW=1 (opens a window)")
	}
	bridge := testBridge(t)
	post := func(path string, body any) (int, map[string]any) {
		raw, _ := json.Marshal(body)
		r := bridge.Call(control.BridgeRequest{Method: "POST", Path: path, Body: string(raw)})
		var m map[string]any
		_ = json.Unmarshal([]byte(r.Body), &m)
		return r.Status, m
	}
	// An account, signed in.
	code, begin := post("/api/setup/begin", map[string]string{"username": "tester", "password": testPassword})
	token, _ := begin["token"].(string)
	secret, _ := begin["secret"].(string)
	if code != 200 || token == "" || secret == "" {
		t.Fatalf("setup begin: %d", code)
	}
	totp, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, m := post("/api/setup/finish", map[string]string{"token": token, "code": totp}); code != 200 {
		t.Fatalf("setup finish: %d %v", code, m)
	}

	// The window talks to the real control panel; what the server says
	// about the PC and its network is swapped for the case being shown.
	var mu sync.Mutex
	tweak := func(*window.State) {}
	answered := 0
	api := func(method, path, body string) (control.BridgeResponse, error) {
		r := bridge.Call(control.BridgeRequest{Method: method, Path: path, Body: body})
		if path != "/api/state" || r.Status != 200 {
			return r, nil
		}
		var st window.State
		if json.Unmarshal([]byte(r.Body), &st) != nil || !st.LoggedIn {
			return r, nil
		}
		mu.Lock()
		tweak(&st)
		answered++
		mu.Unlock()
		raw, _ := json.Marshal(st)
		r.Body = string(raw)
		return r, nil
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	win, err := newPanelUI(api)
	if err != nil {
		t.Fatal(err)
	}
	u := win.u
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
	shot := func(name string) {
		if os.Getenv("WINDSTREAM_TEST_SHOTS") == "" && os.Getenv("CI") == "" {
			return
		}
		on(func() {
			const rdwInvalidate, rdwAllChildren, rdwUpdateNow = 0x1, 0x80, 0x100
			_, _, _ = procRedrawWindow.Call(u.hwnd, 0, 0, rdwInvalidate|rdwAllChildren|rdwUpdateNow)
		})
		time.Sleep(300 * time.Millisecond)
		on(func() { saveShot(t, u.hwnd, name) })
	}

	const (
		pub  = "https://203-0-113-254.sslip.io:65535"
		lan  = "https://192.168.100.200:65535"
		host = "203-0-113-254.sslip.io"
	)
	forwards := []string{"TCP 65535 → 192.168.100.200 port 65535 (HTTPS)", "UDP 65535 → 192.168.100.200 port 65535 (video, audio, input)"}
	network := func(n window.Net) window.Net {
		n.PublicIP, n.Hostname, n.PublicURL, n.LANURL, n.Checked = "203.0.113.254", host, pub, lan, "2026-12-16T06:00:00Z"
		return n
	}
	update := func(up window.Update) window.Update {
		up.Supported, up.Current, up.Latest, up.Checked = true, "1.0.21", "1.0.22", "2026-12-16T06:00:00Z"
		return up
	}
	const crash = "Dec 16 01:02:03: panic: runtime error: invalid memory address or nil pointer dereference"
	// What a PC with no internet yet says about its first download, cut
	// the way the server cuts it.
	noHost := `Get "` + deps.FFmpeg.URL + `": dial tcp: lookup github.com: no such host`

	// Each case names words that have to be in the window once it shows,
	// so that a case that never reached the window cannot pass.
	cases := []struct {
		name  string
		tabs  []int // the tabs to keep a picture of
		tweak func(*window.State)
		says  func() (where *widget, words string)
	}{
		{"everything at once", []int{0, 1, 3, 4}, func(s *window.State) {
			s.Deps = []window.Dep{
				{ID: "ffmpeg", Name: deps.FFmpeg.Name, State: "error", Detail: "download failed (" + noHost[:120] + "…); retrying in 5m0s"},
				{ID: "vdd", Name: "Virtual Display Driver 25.7.23", State: "installing", Detail: "installing driver"},
				{ID: "vigem", Name: "ViGEmBus 1.22.0", State: "downloading", Progress: 0.45, Detail: "2 / 5 MB"},
			}
			s.Link = lan
			s.Network = network(window.Net{UPnP: "error", PublicCheck: "failed", Forward: forwards,
				PublicCheckDetail: "could not connect (connection refused): the port is not forwarded to this PC, or the router cannot reach its own public address from inside your home"})
			s.LastCrash = crash
			s.ConfigNotice = "The settings file had a problem (invalid character '}' looking for beginning of object key string). Kept the settings that could be read and went back to the defaults for the rest. The original was saved as config.json.broken-20261216-010203."
			s.HTTPSError = "listen tcp :65535: bind: An attempt was made to access a socket in a way forbidden by its access permissions."
			s.Stream.Stats.AudioError = "no device"
			s.Update = update(window.Update{Available: true,
				Error: `download failed: Get "https://github.com/Coral-coder/Windstream/releases/download/v1.0.22/Windstream.exe": dial tcp: lookup github.com: no such host`})
			s.Users = []window.User{{Name: "tester", TOTP: true}, {Name: "a-second-person-with-a-long-name", TOTP: false}}
			s.SignIns = []window.SignIn{
				{Time: time.Now(), User: "a-second-person-with-a-long-name", IP: "2001:0db8:85a3:0000:0000:8a2e:0370:7334", Result: "bad", Count: 12},
				{Time: time.Now(), User: "tester", IP: "192.168.100.200", Result: "ok"},
			}
		}, func() (*widget, string) { return win.homeNotices, "config.json.broken-20261216-010203." }},
		{"a link that fails from outside, after a crash", []int{0}, func(s *window.State) {
			s.Link = lan
			s.Network = network(window.Net{UPnP: "error", PublicCheck: "failed", Forward: forwards,
				PublicCheckDetail: "could not connect (connection refused): the port is not forwarded to this PC, or the router cannot reach its own public address from inside your home"})
			s.LastCrash = crash
		}, func() (*widget, string) { return win.homeNotices, "on the Help tab to send the details." }},
		{"the router answers instead, ports opened", []int{0}, func(s *window.State) {
			s.Link = pub
			s.Network = network(window.Net{UPnP: "mapped", PublicCheck: "failed", PublicCheckForeign: true, Forward: forwards, SeenFromOutside: true})
		}, func() (*widget, string) { return win.homeNotices, "try it on your phone with Wi-Fi off." }},
		{"the router answers instead", []int{0, 1}, func(s *window.State) {
			s.Link = pub
			s.Network = network(window.Net{UPnP: "unavailable", PublicCheck: "failed", PublicCheckForeign: true, Forward: forwards})
		}, func() (*widget, string) { return win.homeNotices, "Windstream re-checks every few minutes." }},
		{"the router cannot loop back", []int{0, 1}, func(s *window.State) {
			s.Link = pub
			s.Network = network(window.Net{UPnP: "mapped", PublicCheck: "failed", Forward: forwards})
		}, func() (*widget, string) { return win.homeNotices, "At home, use " + lan + "." }},
		{"a shared public address", []int{0}, func(s *window.State) {
			s.Link = lan
			s.Network = network(window.Net{UPnP: "unavailable", CGNAT: true, Forward: forwards})
			s.Network.Hostname, s.Network.PublicURL = "", ""
		}, func() (*widget, string) { return win.homeNotices, "ask your ISP for a public IP." }},
		{"an update that installs by itself", []int{4}, func(s *window.State) {
			s.Update = update(window.Update{Available: true, Unattended: true, Auto: true})
		}, func() (*widget, string) { return win.updLine, "viewers reconnect by themselves." }},
		{"an update downloading", []int{4}, func(s *window.State) {
			s.Update = update(window.Update{Available: true, Unattended: true, Auto: true, State: "downloading", Progress: 45})
		}, func() (*widget, string) { return win.updLine, "Downloading Windstream 1.0.22… 45%" }},
		{"an update installing", []int{4}, func(s *window.State) {
			s.Update = update(window.Update{Available: true, Unattended: true, State: "installing"})
		}, func() (*widget, string) { return win.updLine, "this window comes back by itself." }},
	}
	tabNames := []string{"home", "internet", "settings", "accounts", "updates", "help"}

	failed := make(chan string, 1)
	go func() {
		defer u.post(u.close)
		defer func() {
			if r := recover(); r != nil {
				failed <- fmt.Sprint(r)
			}
		}()
		if !waitFor("the control panel", func() bool { return win.screen == "dash" }) {
			return
		}
		for i, c := range cases {
			mu.Lock()
			tweak = c.tweak
			want := answered + 2 // one answer may have been on its way already
			mu.Unlock()
			if !waitFor(c.name, func() bool {
				mu.Lock()
				done := answered >= want
				mu.Unlock()
				if !done {
					win.refresh()
				}
				return done && !win.loading
			}) {
				continue
			}
			var said string
			where, words := c.says()
			on(func() { said = where.text })
			if !strings.Contains(said, words) {
				t.Errorf("%s: the window says %q where it should say %q", c.name, said, words)
			}
			for tab, tabName := range tabNames {
				var bad []string
				var shown bool
				on(func() {
					win.tabs.selectTab(tab)
					shown = win.pages[tab].visible()
					bad = cramped(u)
				})
				if !shown {
					t.Errorf("%s: the %s tab did not open", c.name, tabName)
				}
				for _, b := range bad {
					t.Errorf("%s, %s tab: %s", c.name, tabName, b)
				}
				for _, keepTab := range c.tabs {
					if keepTab == tab {
						shot("long-" + string(rune('a'+i)) + "-" + tabName)
					}
				}
			}
		}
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
}
