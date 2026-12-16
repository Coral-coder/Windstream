//go:build windows

package winapp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/coral-coder/windstream/internal/window"
)

// The screens of the Windstream window: first-run setup, sign-in and the
// control panel, built from ordinary Windows controls (ui_windows.go).
// What they say comes from the window package (shared with the Mac
// window); what they do goes to the server through a window.API.

// Controls the tests drive from outside the process are found by these ids.
const (
	idWaitText = 1101 + iota
	idWaitRetry
	idSetupUser
	idSetupPass
	idSetupConfirm
	idSetupContinue
	idSetupError
	idSetupKey
	idSetupCode
	idSetupFinish
	idSetupBack
	idSetupCodeError
	idLoginUser
	idLoginPass
	idLoginButton
	idLoginError
	idDashUser
	idDashSignOut
)

const (
	panelW = 800
	panelH = 560
	// pageTop is where the tab pages start, under the title and the tabs.
	pageTop = 74
)

const resetHint = "Forgot your password? Run Windstream-Reset-Password.exe on this PC (download it from the same page as Windstream). It sets a new password, and a new authenticator if you need one."

type panelUI struct {
	u   *ui
	api window.API

	screen   string // wait, setup1, setup2, login, dash
	state    window.State
	loading  bool // a state request is under way
	failures int  // state requests that failed in a row
	busy     bool // a button's request is under way
	leaving  bool // uninstalling: nothing more to show

	wait      *widget
	waitTitle *widget
	waitText  *widget
	waitRetry *widget

	setup1                                *widget
	setupUser, setupPass, setupConfirm    *widget
	setupError                            *widget
	setup2                                *widget
	setupQR, setupKey, setupCode          *widget
	setupCodeError                        *widget
	setupToken                            string
	login                                 *widget
	loginUser, loginPass, loginError      *widget
	dash                                  *widget
	dashUser                              *widget
	tabs                                  *widget
	pages                                 []*widget
	homeLink, homeCopied, homeLan         *widget
	homeNotices, homeQR, homeDeps         *widget
	homeEngine, homeClients               *widget
	homeEncoder, homeSound                *widget
	homeThisPC                            *widget
	homeRows                              []homeRow
	netRouter, netIP, netAddr, netForward *widget
	netPublic, netHTTPS, netMedia         *widget
	netNote                               *widget
	portsDirty                            bool
	setRes, setFPS, setBitrate            *widget
	setBitrateLabel                       *widget
	setEncoder, setCodec, setScreen       *widget
	setMonitorLabel, setMonitor           *widget
	setPrimary, setSound, setPads         *widget
	setKeys, setSteam, setUPnP            *widget
	setDomain, setPeople, setNote         *widget
	settingsDirty                         bool
	accMain, accAdd                       *widget
	accList, accSignOut, accDelete        *widget
	accNote                               *widget
	addUser, addPass, addError            *widget
	addQR, addKey, addCode, addCodeError  *widget
	addToken, addName                     string
	signIns, signInsNone                  *widget
	updLine, updError, updNow, updCheck   *widget
	updAuto                               *widget
	helpNote, helpLog, helpRemoveData     *widget
	helpVersion                           *widget
}

// newPanelUI builds the window (hidden until run) and asks the server for
// its state.
func newPanelUI(api window.API) (*panelUI, error) {
	u, err := newUI("Windstream", panelW, panelH)
	if err != nil {
		return nil, err
	}
	p := &panelUI{u: u, api: api}
	p.buildWait()
	p.buildSetup()
	p.buildLogin()
	p.buildDash()
	u.onScale = p.layoutHome
	p.showScreen("wait")
	u.startTimer(2000, p.refresh)
	p.refresh()
	return p, nil
}

// start runs work off the window's thread, then done on it.
func (p *panelUI) start(work func() error, done func(error)) {
	go func() {
		err := work()
		p.u.post(func() { done(err) })
	}()
}

// submit is a button's request: one at a time, the server's error (if any)
// shown in errLabel.
func (p *panelUI) submit(errLabel *widget, work func() error, ok func()) {
	if p.busy {
		return
	}
	p.busy = true
	if errLabel != nil {
		errLabel.setText("")
	}
	p.start(work, func(err error) {
		p.busy = false
		if err != nil {
			if errLabel != nil {
				errLabel.setColor(colError)
				errLabel.setText(err.Error())
			}
			return
		}
		ok()
	})
}

// ---- which screen ----

func (p *panelUI) showScreen(name string) {
	if p.screen == name {
		return
	}
	p.screen = name
	for n, box := range map[string]*widget{"wait": p.wait, "setup1": p.setup1, "setup2": p.setup2, "login": p.login, "dash": p.dash} {
		box.show(n == name)
	}
	p.u.defaultID = 0
	switch name {
	case "wait":
		p.u.defaultID = idWaitRetry
	case "setup1":
		p.u.defaultID = idSetupContinue
		p.setupUser.focus()
	case "setup2":
		p.u.defaultID = idSetupFinish
		p.setupCode.focus()
	case "login":
		p.u.defaultID = idLoginButton
		p.loginUser.focus()
	case "dash":
		p.tabs.focus()
	}
}

// refresh asks the server where things stand; apply shows the answer.
func (p *panelUI) refresh() {
	if p.loading || p.leaving {
		return
	}
	p.loading = true
	var st window.State
	p.start(func() error { return p.api.Do("/api/state", nil, &st) }, func(err error) {
		p.loading = false
		p.apply(st, err)
	})
}

func (p *panelUI) apply(st window.State, err error) {
	if p.leaving {
		return
	}
	if err != nil {
		p.failures++
		// Never a blank or frozen window: say what is wrong, keep trying.
		if p.screen == "wait" || (p.screen == "dash" && p.failures >= 2) {
			p.waitTitle.setText("Windstream")
			p.waitText.setText(err.Error() + "\r\n\r\nThis window keeps trying by itself.")
			p.waitRetry.show(true)
			p.showScreen("wait")
		}
		return
	}
	p.failures = 0
	p.state = st
	p.waitText.setText("Starting…")
	p.waitRetry.show(false)
	switch {
	case st.SetupNeeded:
		if p.screen != "setup1" && p.screen != "setup2" {
			p.showScreen("setup1")
		}
	case !st.LoggedIn:
		p.clearSecrets()
		p.showScreen("login")
	default:
		p.clearSecrets()
		p.fillDash()
		p.showScreen("dash")
	}
}

// clearSecrets drops what first-run setup had on screen once it is over.
func (p *panelUI) clearSecrets() {
	if p.setupToken == "" && p.setupPass.value() == "" {
		return
	}
	p.setupToken = ""
	for _, c := range []*widget{p.setupPass, p.setupConfirm, p.setupCode, p.setupKey} {
		c.setText("")
	}
	p.setupQR.setQR("")
}

// ---- starting / something is wrong ----

func (p *panelUI) buildWait() {
	u := p.u
	p.wait = u.box(nil, 0, 0, panelW, panelH)
	p.waitTitle = u.centered(p.wait, 100, 170, 600, 40, "Windstream", fontTitle, 0)
	p.waitText = u.create(p.wait, kindLabel, "STATIC", "Starting…", wsVisible|ssNoPrefix|ssCenter, 0, idWaitText, 100, 222, 600, 110, fontBody)
	p.waitText.color = colMuted
	p.waitRetry = u.primary(p.wait, idWaitRetry, 350, 344, 100, 30, "Try again", p.refresh)
	p.waitRetry.show(false)
}

// ---- first run: account, then two-step sign-in ----

func (p *panelUI) buildSetup() {
	u := p.u
	const x, w = 200, 400
	b := u.box(nil, 0, 0, panelW, panelH)
	p.setup1 = b
	u.label(b, x, 34, w, 40, "Welcome to Windstream", fontTitle, 0)
	u.label(b, x, 80, w, 54, "Create the account you'll use to sign in from your phone, laptop or TV. While you do this, Windstream is setting up this PC in the background.", fontBody, colMuted)
	u.label(b, x, 146, w, 18, "Username", fontBody, 0)
	p.setupUser = u.edit(b, idSetupUser, x, 166, w, 26, 0, fontBody)
	p.setupUser.limit(32)
	u.label(b, x, 204, w, 18, "Password", fontBody, 0)
	p.setupPass = u.edit(b, idSetupPass, x, 224, w, 26, esPassword, fontBody)
	p.setupPass.limit(256)
	u.label(b, x, 254, w, 36, "At least 12 characters. This PC will be reachable from the internet, so use a password you don't use anywhere else.", fontBody, colMuted)
	u.label(b, x, 300, w, 18, "Confirm password", fontBody, 0)
	p.setupConfirm = u.edit(b, idSetupConfirm, x, 320, w, 26, esPassword, fontBody)
	p.setupConfirm.limit(256)
	p.setupError = u.create(b, kindLabel, "STATIC", "", wsVisible|ssNoPrefix, 0, idSetupError, x, 356, w, 36, fontBody)
	p.setupError.setColor(colError)
	u.primary(b, idSetupContinue, x, 400, 120, 32, "Continue", p.setupBegin)

	b = u.box(nil, 0, 0, panelW, panelH)
	p.setup2 = b
	const x2 = 110
	u.label(b, x2, 30, 580, 40, "Turn on two-step sign-in", fontTitle, 0)
	u.label(b, x2, 76, 580, 40, "Scan this with an authenticator app (Google Authenticator, Microsoft Authenticator, 1Password, Authy…). You'll enter a code from it each time you sign in.", fontBody, colMuted)
	p.setupQR = u.picture(b, x2, 128, 240, 240)
	const xr = x2 + 270
	u.label(b, xr, 136, 310, 18, "Can't scan? Enter this key:", fontBody, colMuted)
	p.setupKey = u.plainText(b, idSetupKey, xr, 158, 310, 20, fontMono, 0)
	u.label(b, xr, 204, 310, 18, "6-digit code from the app", fontBody, 0)
	p.setupCode = u.edit(b, idSetupCode, xr, 224, 140, 30, esNumber, fontBig)
	p.setupCode.limit(6)
	p.setupCodeError = u.create(b, kindLabel, "STATIC", "", wsVisible|ssNoPrefix, 0, idSetupCodeError, xr, 262, 310, 54, fontBody)
	p.setupCodeError.setColor(colError)
	u.primary(b, idSetupFinish, xr, 324, 120, 32, "Finish setup", p.setupFinish)
	u.button(b, idSetupBack, xr+130, 324, 80, 32, "Back", func() {
		if !p.busy {
			p.showScreen("setup1")
		}
	})
	u.label(b, x2, 400, 580, 54, resetHint, fontBody, colMuted)
}

func (p *panelUI) setupBegin() {
	name, pass := strings.TrimSpace(p.setupUser.value()), p.setupPass.value()
	if pass != p.setupConfirm.value() {
		p.setupError.setText("Passwords don't match")
		return
	}
	var acc window.NewAccount
	p.submit(p.setupError, func() error {
		return p.api.Do("/api/setup/begin", map[string]string{"username": name, "password": pass}, &acc)
	}, func() {
		p.setupToken = acc.Token
		p.setupQR.setQR(acc.OTPAuth)
		p.setupKey.setText(window.GroupSecret(acc.Secret))
		p.setupCode.setText("")
		p.setupCodeError.setText("")
		p.showScreen("setup2")
	})
}

func (p *panelUI) setupFinish() {
	token, code := p.setupToken, strings.TrimSpace(p.setupCode.value())
	p.submit(p.setupCodeError, func() error {
		return p.api.Do("/api/setup/finish", map[string]string{"token": token, "code": code}, nil)
	}, p.refresh)
}

// ---- sign in ----

func (p *panelUI) buildLogin() {
	u := p.u
	const x, w = 200, 400
	b := u.box(nil, 0, 0, panelW, panelH)
	p.login = b
	u.label(b, x, 90, w, 40, "Sign in", fontTitle, 0)
	u.label(b, x, 146, w, 18, "Username", fontBody, 0)
	p.loginUser = u.edit(b, idLoginUser, x, 166, w, 26, 0, fontBody)
	u.label(b, x, 204, w, 18, "Password", fontBody, 0)
	p.loginPass = u.edit(b, idLoginPass, x, 224, w, 26, esPassword, fontBody)
	p.loginError = u.create(b, kindLabel, "STATIC", "", wsVisible|ssNoPrefix, 0, idLoginError, x, 260, w, 36, fontBody)
	p.loginError.setColor(colError)
	u.primary(b, idLoginButton, x, 304, 120, 32, "Sign in", p.signIn)
	u.label(b, x, 372, w, 70, resetHint, fontBody, colMuted)
}

func (p *panelUI) signIn() {
	name, pass := p.loginUser.value(), p.loginPass.value()
	p.submit(p.loginError, func() error {
		return p.api.Do("/api/login", map[string]string{"username": name, "password": pass}, nil)
	}, func() {
		p.loginUser.setText("")
		p.loginPass.setText("")
		p.refresh()
	})
}

// ---- the control panel ----

func (p *panelUI) buildDash() {
	u := p.u
	d := u.box(nil, 0, 0, panelW, panelH)
	p.dash = d
	u.label(d, 16, 12, 200, 22, "Windstream", fontBig, 0)
	p.dashUser = u.create(d, kindLabel, "STATIC", "", wsVisible|ssNoPrefix|0x0002 /* SS_RIGHT */, 0, idDashUser, 380, 15, 310, 18, fontBody)
	p.dashUser.color = colMuted
	u.button(d, idDashSignOut, 700, 9, 84, 26, "Sign out", func() {
		p.submit(nil, func() error { return p.api.Do("/api/logout", struct{}{}, nil) }, p.refresh)
	})
	p.tabs = u.tabs(d, 8, 44, 784, 26, []string{"Home", "Internet", "Settings", "Accounts", "Updates", "Help"})
	for range 6 {
		pg := u.box(d, 8, pageTop, 784, panelH-pageTop-6)
		pg.show(false)
		p.pages = append(p.pages, pg)
	}
	p.pages[0].show(true)
	p.tabs.onChange = func() {
		sel := p.tabs.selected()
		for i, pg := range p.pages {
			pg.show(i == sel)
		}
	}
	p.buildHome(p.pages[0])
	p.buildInternet(p.pages[1])
	p.buildSettings(p.pages[2])
	p.buildAccounts(p.pages[3])
	p.buildUpdates(p.pages[4])
	p.buildHelp(p.pages[5])
}

func (p *panelUI) fillDash() {
	s := &p.state
	p.dashUser.setText("Signed in as " + s.User)
	p.fillHome(s)
	p.fillInternet(s)
	p.fillSettings(s)
	p.fillAccounts(s)
	p.fillUpdates(s)
	p.fillHelp(s)
}

// ---- Home ----

func (p *panelUI) buildHome(b *widget) {
	u := p.u
	u.label(b, 12, 8, 460, 24, "Play from anywhere", fontBig, 0)
	u.label(b, 12, 34, 460, 18, "Open this link on any device and sign in.", fontBody, colMuted)
	p.homeLink = u.plainText(b, 0, 12, 58, 470, 24, fontBig, colLink)
	u.button(b, 0, 12, 90, 80, 28, "Copy", func() {
		if p.state.Link == "" {
			return
		}
		if err := u.copyText(p.state.Link); err != nil {
			p.homeCopied.setText(err.Error())
			return
		}
		p.homeCopied.setText("Copied")
	})
	u.button(b, 0, 100, 90, 80, 28, "Open", func() {
		if strings.HasPrefix(p.state.Link, "https://") {
			openURL(p.state.Link)
		}
	})
	p.homeCopied = u.label(b, 192, 96, 280, 18, "", fontBody, colMuted)
	// From here down the left side is stacked by layoutHome: each text
	// gets the room its words need, and what is under it moves.
	p.homeLan = u.label(b, 12, 128, 470, 0, "", fontBody, colMuted)
	p.homeNotices = u.label(b, 12, 128, 470, 0, "", fontBody, colWarn)
	p.homeThisPC = u.label(b, 12, 132, 460, 24, "This PC", fontBig, 0)
	row := func(name string) *widget {
		r := homeRow{u.label(b, 12, 162, 130, 18, name, fontBody, colMuted), u.label(b, 146, 162, 336, 18, "", fontBody, 0)}
		p.homeRows = append(p.homeRows, r)
		return r.value
	}
	p.homeEngine = row("Streaming engine")
	p.homeClients = row("Connected now")
	p.homeEncoder = row("Encoder")
	p.homeSound = row("Sound")
	p.homeQR = u.picture(b, 510, 8, 256, 256)
	u.label(b, 510, 276, 256, 18, "Set up on this PC", fontBold, 0)
	p.homeDeps = u.label(b, 510, 298, 262, 18, "", fontBody, colMuted)
	p.layoutHome()
}

// homeRow is one line of "This PC": what it is and how it stands.
type homeRow struct{ name, value *widget }

// layoutHome stacks the Home tab's texts under each other, each as tall
// as its words need: a long notice pushes down what is under it instead
// of losing its last lines. If that takes more room than the window has,
// the window grows.
func (p *panelUI) layoutHome() {
	for range 3 {
		scale := p.u.scale
		y := 128
		for _, c := range []*widget{p.homeLan, p.homeNotices} {
			h := c.need()
			c.moveTo(y, h)
			if h > 0 {
				y += h + 6
			}
		}
		p.homeThisPC.moveTo(y+2, 24)
		y += 32
		for _, r := range p.homeRows {
			h := max(r.value.need(), 18)
			r.name.moveTo(y, 18)
			r.value.moveTo(y, h)
			y += h + 4
		}
		p.homeDeps.moveTo(298, max(p.homeDeps.need(), 18))
		p.roomFor(max(y, p.homeDeps.y+p.homeDeps.h+4))
		if p.u.scale == scale {
			return
		}
		// The window had to grow past the screen and draws everything
		// smaller now: the words break elsewhere, so stack again.
	}
}

// roomFor makes the tab pages at least h layout units tall, and the
// window with them. The window never gets smaller again: it would jump
// each time a notice comes or goes.
func (p *panelUI) roomFor(h int) {
	if len(p.pages) == 0 || h <= p.pages[0].h || !p.u.grow(h+pageTop+6) {
		return
	}
	for _, pg := range p.pages {
		pg.h = max(pg.h, h)
	}
	p.dash.h = max(p.dash.h, h+pageTop+6)
	p.dash.place()
	for _, pg := range p.pages {
		pg.place()
	}
}

func (p *panelUI) fillHome(s *window.State) {
	p.homeLink.setText(s.LinkText())
	p.homeQR.setQR(s.Link)
	p.homeLan.setText(s.LanLine())
	p.homeNotices.setText(s.Notices())
	p.homeEngine.setText(s.EngineText())
	p.homeClients.setText(strconv.Itoa(s.Stream.Stats.Clients))
	p.homeEncoder.setText(s.EncoderText())
	p.homeSound.setText(s.AudioText())
	p.homeDeps.setText(s.DepsText())
	p.layoutHome()
}

// ---- Internet ----

func (p *panelUI) buildInternet(b *widget) {
	u := p.u
	u.label(b, 12, 8, 460, 24, "Internet access", fontBig, 0)
	row := func(y int, name string) *widget {
		u.label(b, 12, y, 130, 18, name, fontBody, colMuted)
		return u.label(b, 146, y, 620, 18, "", fontBody, 0)
	}
	p.netRouter = row(40, "Router")
	p.netIP = row(62, "Public IP")
	p.netAddr = row(84, "Address")
	p.netForward = u.label(b, 12, 114, 756, 100, "", fontBody, colWarn)
	port := func(x int, name string) *widget {
		u.label(b, x, 224, 240, 18, name, fontBody, 0)
		e := u.edit(b, 0, x, 244, 120, 26, esNumber, fontBody)
		e.limit(5)
		e.onChange = func() { p.portsDirty = true; p.netNote.setText("") }
		return e
	}
	p.netPublic = port(12, "Public port (the one in your link)")
	p.netHTTPS = port(266, "HTTPS port on this PC (TCP)")
	p.netMedia = port(520, "Video/audio port on this PC (UDP)")
	u.label(b, 12, 278, 756, 36, "Pick a public port your router doesn't use itself (many routers keep 8443 for their own settings page). 443 gives a link without a port number.", fontBody, colMuted)
	u.button(b, 0, 12, 324, 110, 30, "Save ports", p.savePorts)
	u.button(b, 0, 130, 324, 100, 30, "Re-check", func() {
		p.submit(p.netNote, func() error { return p.api.Do("/api/network/refresh", struct{}{}, nil) }, func() {
			p.note(p.netNote, "Checking again…")
		})
	})
	p.netNote = u.label(b, 242, 330, 520, 36, "", fontBody, colMuted)
}

// note shows a quiet confirmation in a label that also carries errors.
func (p *panelUI) note(l *widget, text string) {
	l.setColor(colGood)
	l.setText(text)
}

func (p *panelUI) fillInternet(s *window.State) {
	n := s.Network
	p.netRouter.setText(n.UPnPText())
	p.netIP.setText(n.PublicIPText())
	p.netAddr.setText(n.HostnameText())
	p.netForward.setText(n.ForwardText())
	if s.Settings == nil || p.portsDirty || p.netPublic.hasFocus() || p.netHTTPS.hasFocus() || p.netMedia.hasFocus() {
		return
	}
	p.netPublic.setText(strconv.Itoa(s.Settings.PublicPort))
	p.netHTTPS.setText(strconv.Itoa(s.Settings.HTTPSPort))
	p.netMedia.setText(strconv.Itoa(s.Settings.MediaPort))
}

func (p *panelUI) savePorts() {
	pub, e1 := strconv.Atoi(strings.TrimSpace(p.netPublic.value()))
	https, e2 := strconv.Atoi(strings.TrimSpace(p.netHTTPS.value()))
	media, e3 := strconv.Atoi(strings.TrimSpace(p.netMedia.value()))
	if e1 != nil || e2 != nil || e3 != nil {
		p.netNote.setColor(colError)
		p.netNote.setText("Ports must be between 1 and 65535")
		return
	}
	p.submit(p.netNote, func() error {
		return p.api.Do("/api/ports", map[string]int{"public_port": pub, "https_port": https, "media_port": media}, nil)
	}, func() {
		p.portsDirty = false
		p.note(p.netNote, "Saved")
		p.refresh()
	})
}

// ---- Settings ----

func (p *panelUI) buildSettings(b *widget) {
	u := p.u
	dirty := func() {
		p.settingsDirty = true
		p.setNote.setText("")
		p.syncSettings()
	}
	combo := func(x, y, w int, name string) *widget {
		u.label(b, x, y, max(w, 240), 18, name, fontBody, 0)
		c := u.combo(b, x, y+20, w, 26)
		c.onChange = dirty
		return c
	}
	check := func(x, y, w int, name string) *widget {
		c := u.check(b, x, y, w, 22, name)
		c.onChange = dirty
		return c
	}
	const l, lw = 12, 360
	p.setRes = combo(l, 8, 200, "Resolution")
	p.setFPS = combo(l+214, 8, 146, "Frame rate")
	p.setBitrateLabel = u.label(b, l, 66, lw, 18, "Quality (bitrate)", fontBody, 0)
	p.setBitrate = u.slider(b, l-6, 86, lw+12, 30, window.BitrateMin, window.BitrateMax)
	p.setBitrate.onChange = dirty
	p.setEncoder = combo(l, 124, lw, "Encoder")
	p.setCodec = combo(l, 182, lw, "Video codec")
	p.setScreen = combo(l, 240, lw, "Screen")
	p.setMonitorLabel = u.label(b, l, 298, lw, 18, "Monitor", fontBody, 0)
	p.setMonitor = u.combo(b, l, 318, lw, 26)
	p.setMonitor.onChange = dirty
	p.setPrimary = check(l, 356, lw, "Make the streamed screen the main display")

	const r, rw = 410, 360
	p.setSound = check(r, 28, rw, "Stream sound")
	p.setPads = check(r, 54, rw, "Controllers")
	p.setKeys = check(r, 80, rw, "Keyboard && mouse")
	p.setSteam = check(r, 106, rw, "Open Steam Big Picture automatically")
	u.label(b, r, 148, rw, 18, "Advanced", fontBold, 0)
	p.setUPnP = check(r, 172, rw, "Open router ports automatically (UPnP)")
	u.label(b, r, 204, rw, 18, "Own domain (optional)", fontBody, 0)
	p.setDomain = u.edit(b, 0, r, 224, 300, 26, 0, fontBody)
	p.setDomain.limit(253)
	p.setDomain.onChange = dirty
	p.setPeople = combo(r, 262, 100, "People streaming at once")

	u.button(b, 0, l, 420, 110, 30, "Save", p.saveSettings)
	p.setNote = u.label(b, l+124, 420, 620, 36, "", fontBody, colMuted)
}

// syncSettings updates what depends on other settings on the tab.
func (p *panelUI) syncSettings() {
	p.setBitrateLabel.setText(fmt.Sprintf("Quality (bitrate): %d Mbps", p.setBitrate.pos()))
	real := p.setScreen.choice() == "monitor"
	p.setMonitorLabel.show(real)
	p.setMonitor.show(real)
}

var peopleChoices = func() []window.Choice {
	var out []window.Choice
	for i := 1; i <= 8; i++ {
		out = append(out, window.Choice{Value: strconv.Itoa(i), Label: strconv.Itoa(i)})
	}
	return out
}()

func (p *panelUI) fillSettings(s *window.State) {
	p.setSteam.show(s.SteamFound)
	if s.Settings == nil || p.settingsDirty {
		return
	}
	v := s.Settings
	p.setRes.setChoices(window.WithChoice(window.ResolutionChoices, v.Resolution), v.Resolution)
	p.setFPS.setChoices(window.WithChoice(window.FPSChoices, strconv.Itoa(v.FPS)), strconv.Itoa(v.FPS))
	p.setBitrate.setPos(v.BitrateMbps, window.BitrateMin, window.BitrateMax)
	p.setEncoder.setChoices(window.WithChoice(window.EncoderChoices, v.Encoder), v.Encoder)
	codec := v.Codec
	if codec == "" {
		codec = "auto"
	}
	p.setCodec.setChoices(window.WithChoice(window.CodecChoices, codec), codec)
	screen := "virtual"
	if v.DisplayMode == "monitor" {
		screen = "monitor"
	}
	p.setScreen.setChoices(window.ScreenChoices, screen)
	p.setMonitor.setChoices(window.WithChoice(window.MonitorChoices(s.Monitors), v.Monitor), v.Monitor)
	p.setPrimary.setChecked(v.MakePrimary)
	p.setSound.setChecked(v.Audio)
	p.setPads.setChecked(v.Gamepads)
	p.setKeys.setChecked(v.KeyboardMouse)
	p.setSteam.setChecked(v.LaunchSteam)
	p.setUPnP.setChecked(v.UPnP)
	p.setDomain.setText(v.CustomDomain)
	p.setPeople.setChoices(window.WithChoice(peopleChoices, strconv.Itoa(v.MaxClients)), strconv.Itoa(v.MaxClients))
	p.syncSettings()
}

func (p *panelUI) saveSettings() {
	if p.state.Settings == nil {
		return
	}
	fps, _ := strconv.Atoi(p.setFPS.choice())
	people, _ := strconv.Atoi(p.setPeople.choice())
	if people == 0 {
		people = 2
	}
	monitor := p.setMonitor.choice()
	if monitor == "" {
		monitor = "0"
	}
	// Same request the settings form has always sent; the ports are saved
	// on the Internet tab and left as they are here.
	s := map[string]any{
		"resolution": p.setRes.choice(), "fps": fps, "refresh": max(60, fps),
		"bitrate_mbps": p.setBitrate.pos(), "encoder": p.setEncoder.choice(), "codec": p.setCodec.choice(),
		"display_mode": p.setScreen.choice(), "monitor": monitor,
		"make_primary": p.setPrimary.checked(), "audio": p.setSound.checked(), "gamepads": p.setPads.checked(),
		"keyboard_mouse": p.setKeys.checked(), "launch_steam": p.setSteam.checked() && p.state.SteamFound,
		"upnp": p.setUPnP.checked(), "custom_domain": strings.TrimSpace(p.setDomain.value()), "max_clients": people,
	}
	p.submit(p.setNote, func() error { return p.api.Do("/api/settings", s, nil) }, func() {
		p.settingsDirty = false
		p.note(p.setNote, "Saved")
		p.refresh()
	})
}

// ---- Accounts ----

func (p *panelUI) buildAccounts(b *widget) {
	u := p.u
	m := u.box(b, 0, 0, 392, 480)
	m.show(true)
	p.accMain = m
	u.label(m, 12, 8, 360, 24, "Accounts", fontBig, 0)
	p.accList = u.list(m, 12, 38, 360, 104)
	p.accList.onChange = p.syncAccounts
	p.accSignOut = u.button(m, 0, 12, 150, 130, 28, "Sign out devices", func() {
		name := p.selectedUser()
		if name == "" {
			return
		}
		p.submit(p.accNote, func() error {
			return p.api.Do("/api/users/signout", map[string]string{"name": name}, nil)
		}, func() { p.note(p.accNote, "Signed out everywhere "+name+" was streaming.") })
	})
	p.accDelete = u.button(m, 0, 150, 150, 80, 28, "Delete", func() {
		name := p.selectedUser()
		if name == "" || !u.ask("Delete "+name+"?") {
			return
		}
		p.submit(p.accNote, func() error {
			return p.api.Do("/api/users/delete", map[string]string{"name": name}, nil)
		}, func() {
			p.note(p.accNote, "Deleted "+name+".")
			p.refresh()
		})
	})
	p.accNote = u.label(m, 12, 184, 360, 36, "", fontBody, colMuted)
	u.label(m, 12, 232, 360, 18, "Add an account", fontBold, 0)
	u.label(m, 12, 258, 220, 18, "Username", fontBody, 0)
	p.addUser = u.edit(m, 0, 12, 278, 220, 26, 0, fontBody)
	p.addUser.limit(32)
	u.label(m, 12, 312, 220, 18, "Password", fontBody, 0)
	p.addPass = u.edit(m, 0, 12, 332, 220, 26, esPassword, fontBody)
	p.addPass.limit(256)
	u.button(m, 0, 12, 370, 100, 28, "Continue", p.addBegin)
	p.addError = u.label(m, 12, 406, 360, 54, "", fontBody, colError)

	a := u.box(b, 0, 0, 392, 480) // shown while an account is being added
	p.accAdd = a
	u.label(a, 12, 8, 360, 24, "Add an account", fontBig, 0)
	u.label(a, 12, 36, 360, 36, "Scan with the new person's authenticator app, then enter a code.", fontBody, colMuted)
	p.addQR = u.picture(a, 12, 78, 200, 200)
	u.label(a, 12, 288, 360, 18, "Can't scan? Enter this key:", fontBody, colMuted)
	p.addKey = u.plainText(a, 0, 12, 308, 360, 20, fontMono, 0)
	u.label(a, 12, 338, 120, 18, "Code", fontBody, 0)
	p.addCode = u.edit(a, 0, 12, 358, 120, 28, esNumber, fontBig)
	p.addCode.limit(6)
	u.button(a, 0, 144, 358, 110, 28, "Add account", p.addFinish)
	u.button(a, 0, 262, 358, 80, 28, "Cancel", func() {
		if !p.busy {
			p.addDone("")
		}
	})
	p.addCodeError = u.label(a, 12, 394, 360, 54, "", fontBody, colError)

	u.label(b, 408, 8, 360, 24, "Recent sign-ins", fontBig, 0)
	// (Not a list: a sign-in from outside is longer than a list's row.)
	p.signIns = u.textView(b, 408, 38, 364, 430)
	p.signInsNone = u.label(b, 408, 40, 360, 18, "Nobody has signed in yet.", fontBody, colMuted)
}

func (p *panelUI) selectedUser() string {
	if i := p.accList.selected(); i >= 0 && i < len(p.state.Users) {
		return p.state.Users[i].Name
	}
	return ""
}

func (p *panelUI) syncAccounts() {
	one := p.selectedUser() != ""
	p.accSignOut.enable(one)
	p.accDelete.enable(one && len(p.state.Users) > 1)
}

func (p *panelUI) fillAccounts(s *window.State) {
	lines := make([]string, 0, len(s.Users))
	for _, usr := range s.Users {
		lines = append(lines, s.UserLine(usr))
	}
	p.accList.setLines(lines)
	p.syncAccounts()
	in := s.SignInLines()
	p.signIns.setEntries(in)
	p.signIns.show(len(in) > 0)
	p.signInsNone.show(len(in) == 0)
}

func (p *panelUI) addBegin() {
	name, pass := strings.TrimSpace(p.addUser.value()), p.addPass.value()
	var acc window.NewAccount
	p.submit(p.addError, func() error {
		return p.api.Do("/api/setup/begin", map[string]string{"username": name, "password": pass}, &acc)
	}, func() {
		p.addToken, p.addName = acc.Token, name
		p.addQR.setQR(acc.OTPAuth)
		p.addKey.setText(window.GroupSecret(acc.Secret))
		p.addCode.setText("")
		p.addCodeError.setText("")
		p.accMain.show(false)
		p.accAdd.show(true)
		p.addCode.focus()
	})
}

func (p *panelUI) addFinish() {
	token, code := p.addToken, strings.TrimSpace(p.addCode.value())
	p.submit(p.addCodeError, func() error {
		return p.api.Do("/api/setup/finish", map[string]string{"token": token, "code": code}, nil)
	}, func() {
		p.addDone("Added " + p.addName + ".")
		p.refresh()
	})
}

// addDone leaves the add-account steps and clears what they showed.
func (p *panelUI) addDone(note string) {
	p.addToken = ""
	for _, c := range []*widget{p.addUser, p.addPass, p.addCode, p.addKey, p.addError} {
		c.setText("")
	}
	p.addQR.setQR("")
	p.accAdd.show(false)
	p.accMain.show(true)
	if note != "" {
		p.note(p.accNote, note)
	}
}

// ---- Updates ----

func (p *panelUI) buildUpdates(b *widget) {
	u := p.u
	u.label(b, 12, 8, 460, 24, "Updates", fontBig, 0)
	p.updLine = u.label(b, 12, 40, 756, 54, "", fontBody, 0)
	p.updError = u.label(b, 12, 98, 756, 36, "", fontBody, colError)
	post := func(path string, body any) func() {
		return func() {
			p.submit(p.updError, func() error { return p.api.Do(path, body, nil) }, p.refresh)
		}
	}
	p.updNow = u.button(b, 0, 12, 142, 110, 30, "Update now", post("/api/update/install", struct{}{}))
	p.updCheck = u.button(b, 0, 130, 142, 100, 30, "Check now", post("/api/update/check", struct{}{}))
	p.updAuto = u.check(b, 12, 190, 700, 22, "Install updates automatically (when nobody has played for 5 minutes)")
	p.updAuto.onChange = func() {
		on := p.updAuto.checked()
		p.submit(p.updError, func() error { return p.api.Do("/api/update/auto", map[string]bool{"on": on}, nil) }, p.refresh)
	}
}

func (p *panelUI) fillUpdates(s *window.State) {
	up := s.Update
	if !up.Supported {
		p.updLine.setText("Windstream " + s.Version + ". This copy does not update itself.")
		for _, c := range []*widget{p.updError, p.updNow, p.updCheck, p.updAuto} {
			c.show(false)
		}
		return
	}
	p.updLine.setText(up.Line())
	if !p.busy {
		p.updError.setColor(colError)
		p.updError.setText(up.Error)
	}
	p.updError.show(true)
	p.updNow.show(up.Available && !up.Busy())
	p.updCheck.show(true)
	p.updCheck.enable(!up.Busy() && up.State != "checking")
	p.updAuto.show(up.Unattended)
	if !p.busy {
		p.updAuto.setChecked(up.Auto)
	}
}

// ---- Help ----

func (p *panelUI) buildHelp(b *widget) {
	u := p.u
	u.label(b, 12, 8, 460, 24, "Troubleshooting", fontBig, 0)
	u.label(b, 12, 36, 756, 36, "Something not working? Save the logs and send the file along with a description of what happened. Passwords and authenticator secrets are never included.", fontBody, colMuted)
	u.button(b, 0, 12, 78, 100, 28, "Save logs", p.saveLogs)
	u.button(b, 0, 120, 78, 130, 28, "Open logs folder", func() {
		p.submit(p.helpNote, func() error { return p.api.Do("/api/logs/open", struct{}{}, nil) }, func() {
			p.note(p.helpNote, "Opened in File Explorer")
		})
	})
	u.button(b, 0, 258, 78, 150, 28, "Copy recent activity", func() {
		if err := u.copyText(p.state.LogsCopyText()); err != nil {
			p.helpNote.setColor(colError)
			p.helpNote.setText("Copy failed; use Save logs instead.")
			return
		}
		p.note(p.helpNote, "Copied the last 200 log lines")
	})
	p.helpNote = u.label(b, 420, 76, 350, 36, "", fontBody, colMuted)
	u.label(b, 12, 116, 460, 18, "Activity log", fontBold, 0)
	p.helpLog = u.logView(b, 12, 138, 758, 196)
	u.label(b, 12, 346, 460, 24, "Remove Windstream", fontBig, 0)
	u.label(b, 12, 374, 756, 36, "Closes router ports, removes the virtual screen, startup entry and firewall rules, then deletes the app.", fontBody, colMuted)
	p.helpRemoveData = u.check(b, 12, 416, 250, 22, "Also delete accounts and settings")
	u.button(b, 0, 270, 412, 100, 28, "Uninstall", p.uninstall)
	p.helpVersion = u.create(b, kindLabel, "STATIC", "", wsVisible|ssNoPrefix|0x0002 /* SS_RIGHT */, 0, 0, 470, 454, 300, 18, fontBody)
	p.helpVersion.color = colMuted
}

func (p *panelUI) fillHelp(s *window.State) {
	p.helpLog.setLog(strings.Join(s.Logs, "\r\n"))
	p.helpVersion.setText("Windstream " + s.Version)
}

func (p *panelUI) saveLogs() {
	var saved string
	p.submit(p.helpNote, func() error {
		name, data, err := p.api.LogsZip()
		if err != nil {
			return err
		}
		saved, err = saveToDownloads(name, data)
		return err
	}, func() { p.note(p.helpNote, "Saved to your Downloads folder as "+filepath.Base(saved)) })
}

// saveToDownloads writes a new file in the user's Downloads folder, never
// over one that is already there.
func saveToDownloads(name string, data []byte) (string, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_Downloads, 0)
	if err != nil || dir == "" {
		return "", errors.New("Could not find your Downloads folder")
	}
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 1; i <= 50; i++ {
		path := filepath.Join(dir, name)
		if i > 1 {
			path = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", errors.New("Could not save the logs to your Downloads folder")
		}
		_, werr := f.Write(data)
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		if werr != nil {
			_ = os.Remove(path)
			return "", errors.New("Could not save the logs to your Downloads folder")
		}
		return path, nil
	}
	return "", errors.New("Could not save the logs to your Downloads folder")
}

func (p *panelUI) uninstall() {
	if p.busy || !p.u.ask("Uninstall Windstream from this PC?") {
		return
	}
	removeData := p.helpRemoveData.checked()
	p.submit(p.helpNote, func() error {
		return p.api.Do("/api/uninstall", map[string]bool{"remove_data": removeData}, nil)
	}, func() {
		p.leaving = true
		p.waitTitle.setText("Windstream is being removed")
		p.waitText.setText("This window closes by itself.")
		p.waitRetry.show(false)
		p.showScreen("wait")
	})
}
