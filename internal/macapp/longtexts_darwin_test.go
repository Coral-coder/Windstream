//go:build darwin

package macapp

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ebitengine/purego/objc"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/control"
	"github.com/coral-coder/windstream/internal/window"
)

// Fills the control panel with the longest things a Mac's server says (no
// loopback driver for sound, permissions not given, a link that fails from
// outside, a repaired settings file, an update on offer…) and checks on
// every tab that no words are cut off and nothing is pushed off the
// window.
func TestWindowLongestTexts(t *testing.T) {
	needWindow(t)
	dir := t.TempDir()
	startServer(t, dir, testBridge(t, dir))
	link := linkTo(dir)
	defer link.Close()

	// An account, signed in on this connection.
	code, begin := post(t, link, "/api/setup/begin", map[string]string{"username": "tester", "password": testPassword})
	token, _ := begin["token"].(string)
	secret, _ := begin["secret"].(string)
	if code != 200 || token == "" || secret == "" {
		t.Fatalf("setup begin: %d", code)
	}
	totp, err := auth.TOTPCode(secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, m := post(t, link, "/api/setup/finish", map[string]string{"token": token, "code": totp}); code != 200 {
		t.Fatalf("setup finish: %d %v", code, m)
	}

	// The window talks to the real control panel; what the server says
	// about the Mac and its network is swapped for the case being shown.
	var mu sync.Mutex
	tweak := func(*window.State) {}
	answered := 0
	api := window.API(func(method, path, body string) (control.BridgeResponse, error) {
		r, err := link.Call(method, path, body)
		if err != nil || path != "/api/state" || r.Status != 200 {
			return r, err
		}
		var st window.State
		if json.Unmarshal([]byte(r.Body), &st) != nil || !st.LoggedIn {
			return r, err
		}
		mu.Lock()
		tweak(&st)
		answered++
		mu.Unlock()
		raw, _ := json.Marshal(st)
		r.Body = string(raw)
		return r, nil
	})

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
	if !until(t, "the control panel", func() bool { return win.screen == "dash" }) {
		t.FailNow()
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
	notAllowed := []window.Dep{
		{ID: "ffmpeg", Name: "Video & audio encoder", State: "ready"},
		{ID: "perm-screen", Name: "Screen Recording permission", State: "error", Action: "allow",
			Detail: "Needed to stream the screen: System Settings → Privacy & Security → Screen & System Audio Recording → turn on Windstream"},
		{ID: "perm-access", Name: "Accessibility permission", State: "error", Action: "allow",
			Detail: "Needed for mouse and keyboard: System Settings → Privacy & Security → Accessibility → turn on Windstream"},
	}
	noLoopback := func(s *window.State) {
		s.Settings.Audio = true
		s.Stream.AudioNotice = control.LoopbackNotice
		s.Deps = append([]window.Dep(nil), notAllowed...)
	}
	update := func(up window.Update) window.Update {
		up.Supported, up.Current, up.Latest, up.Checked = true, "1.0.21", "1.0.22", "2026-12-16T06:00:00Z"
		return up
	}

	// As wide as a username gets: the most letters, of the widest letter.
	const wideName = "WWWWWWWWWWWWWWWWWWWWWWWWWWWWWWWW"
	// What the Accounts tab has to show whole however long it is: who
	// failed to sign in and from where, and the widest username.
	accountsWhole := func() []string {
		var bad []string
		const line = `Wrong password or code for "a-second-person-with-a-long-name" (12 times) from 2001:0db8:85a3:0000:0000:8a2e:0370:7334`
		if !strings.Contains(win.signIns.text, line) {
			bad = append(bad, fmt.Sprintf("Recent sign-ins says %q, not all of %q", win.signIns.text, line))
		}
		// A sign-in longer than the box is across goes on to the next
		// line: the text is no wider than what shows of it.
		text := objc.Send[nsRect](win.signIns.ctl, sel("frame"))
		shows := objc.Send[nsRect](win.signIns.view, sel("documentVisibleRect"))
		if text.W > shows.W+1 || objc.Send[bool](win.signIns.ctl, sel("isHorizontallyResizable")) ||
			!objc.Send[bool](win.signIns.ctl.Send(sel("textContainer")), sel("widthTracksTextView")) {
			bad = append(bad, fmt.Sprintf("Recent sign-ins is %.0f points across where %.0f show, so a long sign-in runs off the side", text.W, shows.W))
		}
		if !strings.Contains(win.accList.lines, wideName+" ") {
			bad = append(bad, fmt.Sprintf("the accounts list says %q, without %q", win.accList.lines, wideName))
		}
		// The widest username is wider than the list, and the list
		// scrolls sideways to the end of it.
		list := win.accList
		table := objc.Send[nsRect](list.ctl, sel("frame"))
		shows = objc.Send[nsRect](list.view, sel("documentVisibleRect"))
		if table.W <= shows.W+1 {
			bad = append(bad, fmt.Sprintf("the accounts list is %.0f points across and shows %.0f: the widest username never had to scroll", table.W, shows.W))
		}
		list.ctl.Send(sel("scrollPoint:"), nsPoint{table.W, 0})
		there := objc.Send[nsRect](list.view, sel("documentVisibleRect"))
		if there.X+there.W < table.W-1 {
			bad = append(bad, fmt.Sprintf("the accounts list scrolls sideways to %.0f of %.0f points, short of the end of the widest username", there.X+there.W, table.W))
		}
		list.ctl.Send(sel("scrollPoint:"), nsPoint{0, 0})
		return bad
	}

	// Each case names words that have to be in the window once it shows,
	// so that a case that never reached the window cannot pass.
	cases := []struct {
		name  string
		also  func() []string // more to check with the Accounts tab showing
		tabs  []int           // the tabs to keep a picture of
		tweak func(*window.State)
		says  func() (where *widget, words string)
	}{
		{"a new Mac", nil, []int{0}, func(s *window.State) {
			noLoopback(s)
			s.Link = lan
			s.Network = window.Net{}
		}, func() (*widget, string) { return win.homeSound, "choose it as the Mac's output." }},
		{"everything at once", accountsWhole, []int{0, 1, 3, 4}, func(s *window.State) {
			noLoopback(s)
			s.Deps[0] = window.Dep{ID: "ffmpeg", Name: "Video & audio encoder", State: "error",
				Detail: `download failed: Get "https://evermeet.cx/ffmpeg/getrelease/zip": dial tcp: lookup evermeet.cx: no such host`}
			s.Link = lan
			s.Network = network(window.Net{UPnP: "error", PublicCheck: "failed", Forward: forwards,
				PublicCheckDetail: "could not connect (connection refused): the port is not forwarded to this PC, or the router cannot reach its own public address from inside your home"})
			s.ConfigNotice = "The settings file had a problem (invalid character '}' looking for beginning of object key string). Kept the settings that could be read and went back to the defaults for the rest. The original was saved as config.json.broken-20261216-010203."
			s.HTTPSError = "listen tcp :65535: bind: address already in use"
			s.Update = update(window.Update{Available: true,
				Error: "this update is signed with a different certificate, so macOS will ask for Screen Recording and Accessibility again: install it with Update now while you're at the Mac"})
			s.Users = []window.User{{Name: "tester", TOTP: true}, {Name: "a-second-person-with-a-long-name", TOTP: false}, {Name: wideName, TOTP: false}}
			s.SignIns = []window.SignIn{
				{Time: time.Now(), User: "a-second-person-with-a-long-name", IP: "2001:0db8:85a3:0000:0000:8a2e:0370:7334", Result: "bad", Count: 12},
				{Time: time.Now(), User: "tester", IP: "192.168.100.200", Result: "ok"},
			}
		}, func() (*widget, string) { return win.homeNotices, "config.json.broken-20261216-010203." }},
		{"the router answers instead, ports opened", nil, []int{0}, func(s *window.State) {
			noLoopback(s)
			s.Link = pub
			s.Network = network(window.Net{UPnP: "mapped", PublicCheck: "failed", PublicCheckForeign: true, Forward: forwards, SeenFromOutside: true})
		}, func() (*widget, string) { return win.homeNotices, "try it on your phone with Wi-Fi off." }},
		{"the router answers instead", nil, []int{0, 1}, func(s *window.State) {
			noLoopback(s)
			s.Link = pub
			s.Network = network(window.Net{UPnP: "unavailable", PublicCheck: "failed", PublicCheckForeign: true, Forward: forwards})
		}, func() (*widget, string) { return win.homeNotices, "Windstream re-checks every few minutes." }},
		{"the router cannot loop back", nil, []int{0, 1}, func(s *window.State) {
			noLoopback(s)
			s.Link = pub
			s.Network = network(window.Net{UPnP: "mapped", PublicCheck: "failed", Forward: forwards})
		}, func() (*widget, string) { return win.homeNotices, "At home, use " + lan + "." }},
		{"a shared public address", nil, []int{0}, func(s *window.State) {
			noLoopback(s)
			s.Link = lan
			s.Network = network(window.Net{UPnP: "unavailable", CGNAT: true, Forward: forwards})
			s.Network.Hostname, s.Network.PublicURL = "", ""
		}, func() (*widget, string) { return win.homeNotices, "ask your ISP for a public IP." }},
		{"an update that installs by itself", nil, []int{4}, func(s *window.State) {
			s.Update = update(window.Update{Available: true, Unattended: true, Auto: true})
		}, func() (*widget, string) { return win.updLine, "viewers reconnect by themselves." }},
		{"an update downloading", nil, []int{4}, func(s *window.State) {
			s.Update = update(window.Update{Available: true, Unattended: true, Auto: true, State: "downloading", Progress: 45})
		}, func() (*widget, string) { return win.updLine, "Downloading Windstream 1.0.22… 45%" }},
		{"an update installing", nil, []int{4}, func(s *window.State) {
			s.Update = update(window.Update{Available: true, State: "installing"})
		}, func() (*widget, string) { return win.updLine, "this window comes back by itself." }},
	}
	tabNames := []string{"home", "internet", "settings", "accounts", "updates", "help"}
	for i, c := range cases {
		mu.Lock()
		tweak = c.tweak
		want := answered + 2 // one answer may have been on its way already
		mu.Unlock()
		if !until(t, c.name, func() bool {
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
		onApp(t, func() { said = where.text })
		if !strings.Contains(said, words) {
			t.Errorf("%s: the window says %q where it should say %q", c.name, said, words)
		}
		for tab, tabName := range tabNames {
			onApp(t, func() {
				win.tabs.view.Send(sel("setSelectedSegment:"), tab)
				win.tabs.view.Send(sel("sendAction:to:"), sel("clicked:"), helper)
			})
			var bad []string
			var shown bool
			onApp(t, func() {
				shown = win.pages[tab].visible()
				bad = cramped(u)
			})
			if !shown {
				t.Errorf("%s: the %s tab did not open", c.name, tabName)
			}
			if c.also != nil && tabName == "accounts" {
				onApp(t, func() { bad = append(bad, c.also()...) })
			}
			for _, b := range bad {
				t.Errorf("%s, %s tab: %s", c.name, tabName, b)
			}
			for _, keepTab := range c.tabs {
				if keepTab == tab {
					var data []byte
					onApp(t, func() {
						u.content.Send(sel("display"))
						data = snapshot(u)
					})
					keep(t, "mac-long-"+string(rune('a'+i))+"-"+tabName, ".png", data)
				}
			}
		}
	}
}
