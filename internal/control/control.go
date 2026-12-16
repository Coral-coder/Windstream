// Package control is the brain of the desktop app: it owns the
// configuration, installs dependencies, keeps the router and certificate
// current, runs the streaming engine and serves the local dashboard.
package control

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/config"
	"github.com/coral-coder/windstream/internal/deps"
	"github.com/coral-coder/windstream/internal/display"
	"github.com/coral-coder/windstream/internal/input"
	"github.com/coral-coder/windstream/internal/media"
	"github.com/coral-coder/windstream/internal/netx"
	"github.com/coral-coder/windstream/internal/power"
	"github.com/coral-coder/windstream/internal/server"
	"github.com/coral-coder/windstream/internal/stream"

	"github.com/coral-coder/windstream/internal/safe"
)

// Platform supplies OS integration (Windows implementation lives in winapp).
type Platform interface {
	// SteamExe returns the Steam executable, or "".
	SteamExe() string
	// Uninstall removes Windstream from the PC (runs after the response).
	Uninstall(removeData bool) error
	// Quit stops the app.
	Quit()
	// PanelReady publishes the browser dashboard's address (it can move
	// off the default port if something else uses it). The address is ""
	// when the control panel is the platform's own window (PanelHost):
	// there is no address then.
	PanelReady(url string)
}

// Options configures a controller.
type Options struct {
	DataDir string
	// PanelAddr forces the dashboard address; empty = 127.0.0.1:<panel_port>,
	// moving to a free port if that one is taken.
	PanelAddr string
	Version   string
	Log       *slog.Logger
	Logs      *LogBuffer
	Platform  Platform
	// Dev runs with the synthetic source and no router/driver changes, for
	// development on any OS.
	Dev bool
	// LastCrash summarizes why the previous server process died, when the
	// supervisor restarted it; the dashboard shows it.
	LastCrash string
}

// Controller runs everything.
type Controller struct {
	opts    Options
	log     *slog.Logger
	cfgPath string
	upd     updater

	mu  sync.Mutex
	cfg *config.Config
	// cfgStamp identifies the settings file as last written or read by
	// us, so a change made by another program (the password reset tool)
	// is noticed.
	cfgStamp fileStamp
	// configNotice explains a settings file that had to be repaired at
	// startup; the dashboard shows it.
	configNotice string

	auth     *auth.Authenticator
	sessions *auth.SessionStore
	limiter  *auth.Limiter
	deps     *deps.Manager
	net      *netx.Manager
	tls      *server.AutoTLS
	srv      *server.Server

	stackMu   sync.Mutex
	disp      *display.Manager
	hub       *stream.Hub
	stackErr  string
	stackMode string
	// audioNotice explains why sound is off (macOS without a loopback
	// device).
	audioNotice string
	restartReq  chan struct{}

	panel     *panel
	panelAddr string

	httpsMu     sync.Mutex // serializes HTTPS server restarts
	httpsCancel context.CancelFunc
	httpsDone   chan struct{}
	httpsErr    atomic.Pointer[string] // separate: the server goroutine sets it

	// identity is a random token the HTTPS server publishes, so the app can
	// check that its public link reaches this PC and not something else.
	identity string
	signIns  *signInLog

	netRestartMu sync.Mutex // serializes restartNetwork
	netMu        sync.Mutex
	netCancel    context.CancelFunc
	netDone      chan struct{}
	runCtx       context.Context
}

// New loads (or creates) the configuration in DataDir.
func New(opts Options) (*Controller, error) {
	if err := os.MkdirAll(opts.DataDir, 0o700); err != nil {
		return nil, err
	}
	c := &Controller{opts: opts, log: opts.Log, cfgPath: filepath.Join(opts.DataDir, "windstream.toml"),
		restartReq: make(chan struct{}, 1)}
	var tok [16]byte
	if _, err := rand.Read(tok[:]); err != nil {
		return nil, err
	}
	c.identity = hex.EncodeToString(tok[:])
	c.signIns = newSignInLog(opts.DataDir)
	c.upd.init()
	def := config.AppDefaults()
	if opts.Dev {
		def.Display.Mode = "test"
		def.Audio.Backend = "test"
		def.Network.UPnP = false
		def.Video.Encoder = "x264"
		def.Video.FPS = 30
		def.Video.BitrateKbps = 4000
		def.Display.Width, def.Display.Height = 1280, 720
	}
	cfg, err := config.Load(c.cfgPath)
	switch {
	case errors.Is(err, os.ErrNotExist):
		cfg = &def
		if err := cfg.Save(c.cfgPath); err != nil {
			return nil, err
		}
	case err != nil:
		// Never refuse to start over the settings file: keep a copy of it,
		// repair what is broken (accounts and valid sections survive) and
		// say so on the dashboard.
		data, rerr := os.ReadFile(c.cfgPath)
		if rerr != nil {
			return nil, fmt.Errorf("config %s: %w", c.cfgPath, rerr)
		}
		backup := c.cfgPath + ".broken-" + time.Now().Format("20060102-150405")
		_ = os.WriteFile(backup, data, 0o600)
		repaired, what := config.Repair(data, def)
		cfg = &repaired
		if serr := cfg.Save(c.cfgPath); serr != nil {
			return nil, serr
		}
		c.configNotice = fmt.Sprintf("The settings file had a problem (%s). %s The original was saved as %s.",
			trimErr(err), what, filepath.Base(backup))
		opts.Log.Error("settings file repaired", "error", err, "changes", what, "backup", backup)
	}
	c.cfgStamp = stampOf(c.cfgPath)
	if len(cfg.UnknownKeys) > 0 {
		opts.Log.Warn("ignoring settings this version does not know (from a newer version?)", "keys", cfg.UnknownKeys)
	}
	c.cfg = cfg
	c.auth = auth.NewAuthenticator(nil, true)
	c.auth.SetUsers(server.UsersFromConfig(cfg), cfg.Auth.RequireTOTP)
	c.sessions = auth.NewSessionStore(cfg.Auth.SessionIdleTimeout.Duration, cfg.Auth.SessionMaxAge.Duration)
	// Saved, so viewers stay signed in when Windstream restarts (updates).
	if err := c.sessions.Persist(filepath.Join(opts.DataDir, "sessions.json")); err != nil {
		opts.Log.Warn("saved sign-ins could not be read; viewers sign in again", "error", err)
	}
	c.limiter = auth.NewLimiter(cfg.Auth.LoginRateLimit, cfg.Auth.LoginRateWindow.Duration)
	c.deps = deps.NewManager(opts.DataDir, opts.Log)
	tlsMgr, err := server.NewAutoTLS(filepath.Join(opts.DataDir, "tls"), cfg.Network.ACMEEmail, opts.Log)
	if err != nil {
		return nil, err
	}
	c.tls = tlsMgr
	return c, nil
}

// Config returns a copy of the current configuration.
func (c *Controller) Config() config.Config {
	c.mu.Lock()
	defer c.mu.Unlock()
	return *c.cfg
}

// update mutates, validates and saves the config.
func (c *Controller) update(fn func(*config.Config) error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := *c.cfg
	next.Users = append([]config.User(nil), c.cfg.Users...)
	if err := fn(&next); err != nil {
		return err
	}
	if err := next.Validate(); err != nil {
		return err
	}
	if err := next.Save(c.cfgPath); err != nil {
		return err
	}
	c.cfgStamp = stampOf(c.cfgPath)
	c.cfg = &next
	c.auth.SetUsers(server.UsersFromConfig(&next), next.Auth.RequireTOTP)
	return nil
}

func (c *Controller) ports() netx.Ports {
	cfg := c.Config()
	_, port, _ := net.SplitHostPort(cfg.Server.Listen)
	var p uint16
	fmt.Sscan(port, &p)
	return netx.Ports{HTTPSInternal: p, HTTPSExternal: uint16(cfg.Network.HTTPSExternalPort),
		MediaUDP: uint16(cfg.WebRTC.UDPPort), MediaTCP: uint16(cfg.WebRTC.TCPPort)}
}

// PanelURL is the dashboard address.
func (c *Controller) PanelURL() string { return "http://" + c.panelAddr + "/" }

// ensurePorts moves any port another program already uses to a free one and
// saves the choice, so the app starts no matter what else runs on the PC.
func (c *Controller) ensurePorts() error {
	cfg := c.Config()
	https, media, iceTCP, panelPort := cfg.ListenPort(), cfg.WebRTC.UDPPort, cfg.WebRTC.TCPPort, cfg.Server.PanelPort
	changed := false
	if https == 0 || !netx.TCPFree(https) {
		p, err := netx.PickPort(netx.TCPFree, []int{8443, 9443, 10443, 18443, 28443}, panelPort, iceTCP)
		if err != nil {
			return fmt.Errorf("no free port for HTTPS: %w", err)
		}
		c.log.Warn("HTTPS port is in use by another program; switching", "busy", https, "now", p)
		https, changed = p, true
	}
	if !netx.UDPFree(media) {
		p, err := netx.PickPort(netx.UDPFree, []int{8444, 9444, 10444, 18444, 28444})
		if err != nil {
			return fmt.Errorf("no free UDP port for media: %w", err)
		}
		c.log.Warn("media UDP port is in use by another program; switching", "busy", media, "now", p)
		media, changed = p, true
	}
	if iceTCP != 0 && !netx.TCPFree(iceTCP) {
		p, err := netx.PickPort(netx.TCPFree, []int{media, 9445, 10445}, https, panelPort)
		if err != nil {
			return fmt.Errorf("no free TCP port for media fallback: %w", err)
		}
		iceTCP, changed = p, true
	}
	if c.opts.PanelAddr != "" {
		c.panelAddr = c.opts.PanelAddr
	} else if c.windowPanel() {
		// The control panel is the Windstream window: no port is opened
		// for it, so there is none to check or to move. (The address only
		// names the control panel inside this process.)
		c.panelAddr = fmt.Sprintf("127.0.0.1:%d", panelPort)
	} else {
		if !netx.LoopbackTCPFree(panelPort) {
			p, err := netx.PickPort(netx.LoopbackTCPFree, []int{47333, 47334, 47335, 47336, 47337, 47338}, https, iceTCP)
			if err != nil {
				return fmt.Errorf("no free port for the dashboard: %w", err)
			}
			c.log.Warn("dashboard port is in use by another program; switching", "busy", panelPort, "now", p)
			panelPort, changed = p, true
		}
		c.panelAddr = fmt.Sprintf("127.0.0.1:%d", panelPort)
	}
	if !changed {
		return nil
	}
	return c.update(func(cf *config.Config) error {
		cf.Server.Listen = fmt.Sprintf(":%d", https)
		cf.WebRTC.UDPPort, cf.WebRTC.TCPPort, cf.Server.PanelPort = media, iceTCP, panelPort
		return nil
	})
}

// restartHTTPS (re)starts the public HTTPS server on the configured port.
// Failures are shown on the dashboard instead of stopping the app.
func (c *Controller) restartHTTPS() {
	c.httpsMu.Lock()
	defer c.httpsMu.Unlock()
	if c.httpsCancel != nil {
		c.httpsCancel()
		<-c.httpsDone
	}
	cfg := c.Config()
	srv, err := server.New(&cfg, nil, c.log, server.Options{
		Auth: c.auth, Sessions: c.sessions, Limiter: c.limiter, GetCertificate: c.tls.GetCertificate,
		Identity: c.identity,
		OnSignIn: c.signIns.add,
		OnOutsideVisit: func(host string) {
			c.netMu.Lock()
			n := c.net
			c.netMu.Unlock()
			if n != nil {
				n.ConfirmFromOutside(host)
			}
		},
	})
	if err != nil {
		c.setHTTPSErr(err.Error())
		return
	}
	c.stackMu.Lock()
	srv.SetHub(c.hub)
	c.srv = srv
	c.stackMu.Unlock()
	ctx, cancel := context.WithCancel(c.runCtx)
	done := make(chan struct{})
	c.httpsCancel, c.httpsDone = cancel, done
	c.setHTTPSErr("")
	go func() {
		defer close(done)
		defer safe.Recover(c.log, "https server")
		if err := srv.Run(ctx); err != nil && ctx.Err() == nil {
			c.log.Error("HTTPS server stopped", "error", err)
			c.setHTTPSErr(err.Error())
		}
	}()
}

func (c *Controller) setHTTPSErr(s string) { c.httpsErr.Store(&s) }

func (c *Controller) httpsError() string {
	if p := c.httpsErr.Load(); p != nil {
		return *p
	}
	return ""
}

// windowPanel reports whether the control panel is the platform's own
// window (the Windows and Mac apps), so that no local port is opened for
// it. Development mode and an address given on the command line serve the
// browser dashboard instead.
func (c *Controller) windowPanel() bool {
	_, ok := c.opts.Platform.(PanelHost)
	return ok && !c.opts.Dev && c.opts.PanelAddr == ""
}

// servePanel serves the dashboard on its loopback port (the browser
// dashboard: development, and platforms without a window of their own).
func (c *Controller) servePanel(ctx context.Context, panelErr chan<- error) error {
	ln, err := c.panel.listen()
	if err != nil && c.opts.PanelAddr == "" {
		// Something grabbed the port since it was checked: move once more.
		c.log.Warn("dashboard port was taken at the last moment; moving", "error", err)
		cfg := c.Config()
		if p, perr := netx.PickPort(netx.LoopbackTCPFree, []int{47334, 47335, 47336, 47337, 47338, 47339}, cfg.ListenPort(), cfg.WebRTC.TCPPort); perr == nil {
			c.panelAddr = fmt.Sprintf("127.0.0.1:%d", p)
			_ = c.update(func(cf *config.Config) error { cf.Server.PanelPort = p; return nil })
			c.panel = newPanel(c)
			ln, err = c.panel.listen()
		}
	}
	if err != nil {
		return err
	}
	go func() {
		defer safe.Recover(c.log, "dashboard server")
		panelErr <- c.panel.serve(ctx, ln)
	}()
	// Published only now that the dashboard is listening, so the launcher
	// and tray never open an address nothing (or something else) answers.
	if c.opts.Platform != nil {
		c.opts.Platform.PanelReady(c.PanelURL())
	}
	return nil
}

// Run blocks until ctx is cancelled.
func (c *Controller) Run(ctx context.Context) error {
	c.runCtx = ctx
	if err := c.ensurePorts(); err != nil {
		return err
	}
	c.panel = newPanel(c)
	panelErr := make(chan error, 1)
	controlPanel := c.PanelURL()
	if c.windowPanel() {
		// The platform shows the control panel in its own window: no
		// dashboard port is opened at all.
		c.opts.Platform.(PanelHost).HostPanel(newPanelBridge(c.panel))
		c.opts.Platform.PanelReady("")
		controlPanel = "the Windstream window (no local port)"
	} else if err := c.servePanel(ctx, panelErr); err != nil {
		return err
	}
	c.restartHTTPS()
	c.restartNetwork()

	safego(c.log, "updates", func() { c.runUpdates(ctx) })

	safego(c.log, "dependency setup", func() {
		if !c.opts.Dev {
			c.writeVDDMode()
		}
		c.deps.EnsureAll(ctx)
		c.requestRestart()
	})

	c.log.Info("windstream running", "control_panel", controlPanel, "https_port", c.Config().ListenPort(),
		"media_udp_port", c.Config().WebRTC.UDPPort, "version", c.opts.Version)
	watch := time.NewTicker(2 * time.Second)
	defer watch.Stop()
	for {
		select {
		case <-watch.C:
			c.reloadAccounts()
		case <-ctx.Done():
			c.sessions.Flush()
			c.stopStack()
			c.httpsMu.Lock()
			if c.httpsDone != nil {
				<-c.httpsDone
			}
			c.httpsMu.Unlock()
			return nil
		case err := <-panelErr:
			if err != nil {
				c.stopStack()
				return fmt.Errorf("dashboard: %w", err)
			}
		case <-c.restartReq:
			// Coalesce bursts (settings save + network change).
			time.Sleep(300 * time.Millisecond)
			select {
			case <-c.restartReq:
			default:
			}
			c.safeRestartStack(ctx)
		}
	}
}

// restartNetwork (re)creates the router/public-address manager from the
// current settings; the old one removes its port mappings on the way out.
func (c *Controller) restartNetwork() {
	c.netRestartMu.Lock()
	defer c.netRestartMu.Unlock()
	c.netMu.Lock()
	oldCancel, oldDone := c.netCancel, c.netDone
	c.netMu.Unlock()
	if oldCancel != nil {
		oldCancel()
		// Let the old manager remove its router mappings before the new one
		// adds its own (they may be the same ports). netMu is not held, so
		// the dashboard keeps answering meanwhile.
		select {
		case <-oldDone:
		case <-time.After(15 * time.Second):
		}
	}
	cfg := c.Config()
	ctx, cancel := context.WithCancel(c.runCtx)
	done := make(chan struct{})
	var lastMu sync.Mutex // onChange runs from the refresh loop and from visits
	var last netx.Status
	n := netx.NewManager(c.log, c.ports(), cfg.Network.UPnP && !c.opts.Dev, cfg.Network.CustomDomain, func(st netx.Status) {
		lastMu.Lock()
		defer lastMu.Unlock()
		c.tls.SetHost(st.Hostname)
		// Let's Encrypt validates on port 443 only; anywhere else it can
		// only fail (and repeated failures get the address rate limited).
		// A failed self-check with the router mapped is most likely the
		// router not looping back to itself, which does not stop the link
		// (or Let's Encrypt) from working from outside.
		c.tls.SetACME(st.HTTPSExternal == 443 && !st.CGNAT && (st.PublicCheck == "ok" || st.UPnP == "mapped"))
		c.tls.Warm(ctx)
		// The streaming engine only cares about the public IP.
		if st.PublicIP != last.PublicIP || st.CGNAT != last.CGNAT {
			c.requestRestart()
		}
		last = st
	})
	n.SetVerifier(func(ctx context.Context, url string) error {
		return netx.CheckIdentity(ctx, url, c.identity)
	})
	c.netMu.Lock()
	c.net, c.netCancel, c.netDone = n, cancel, done
	c.netMu.Unlock()
	safego(c.log, "network", func() {
		defer close(done)
		n.Run(ctx)
	})
}

func (c *Controller) netStatus() netx.Status {
	c.netMu.Lock()
	n := c.net
	c.netMu.Unlock()
	if n == nil {
		return netx.Status{}
	}
	return n.Status()
}

func (c *Controller) requestRestart() {
	select {
	case c.restartReq <- struct{}{}:
	default:
	}
}

func (c *Controller) writeVDDMode() {
	cfg := c.Config()
	c.deps.VDDWidth, c.deps.VDDHeight, c.deps.VDDRefresh = cfg.Display.Width, cfg.Display.Height, cfg.Display.Refresh
}

func (c *Controller) stopStack() {
	c.stackMu.Lock()
	defer c.stackMu.Unlock()
	if c.srv != nil {
		c.srv.SetHub(nil)
	}
	if c.hub != nil {
		c.hub.Close()
		c.hub = nil
	}
	c.disp = nil // the hub released it when its pipelines stopped
}

// displayLease turns the display on when the first viewer starts a capture
// session and restores the desktop when the last one leaves, so the PC's own
// screen layout is untouched while nobody is streaming.
type displayLease struct {
	mu    sync.Mutex
	n     int
	disp  *display.Manager
	ctx   context.Context
	awake func() // ends the keep-awake request while streaming
}

func (l *displayLease) acquire(ctx context.Context) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == 0 {
		// A sleeping monitor has nothing to capture: wake it, and keep it
		// (and the PC) awake while someone is streaming.
		l.awake = power.KeepAwake()
		power.WakeDisplay()
		if err := l.disp.Start(ctx); err != nil {
			l.disp.Stop()
			l.awake()
			return err
		}
	}
	l.n++
	return nil
}

func (l *displayLease) release() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.n == 0 {
		return
	}
	l.n--
	if l.n == 0 {
		l.disp.Stop()
		if l.awake != nil {
			l.awake()
		}
	}
}

// restartStack (re)builds the display + capture/encode + WebRTC engine from
// the current settings.
func (c *Controller) restartStack(ctx context.Context) {
	c.stopStack()
	c.stackMu.Lock()
	defer c.stackMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	cfg := c.Config()
	if !c.deps.Ready("ffmpeg") {
		c.stackErr = "Waiting for the encoder (ffmpeg) to be installed"
		return
	}

	// Pick the display mode that can actually work right now.
	mode := cfg.Display.Mode
	if mode == "virtual" && !c.deps.Ready("vdd") {
		c.log.Warn("virtual display driver not ready; streaming the primary monitor instead")
		mode = "monitor"
		cfg.Display.Monitor = "0"
		for i, o := range listOutputs() {
			if o.Primary {
				cfg.Display.Monitor = fmt.Sprint(i)
			}
		}
	}
	cfg.Display.Mode = mode
	c.audioNotice = ""
	if cfg.Audio.Enabled && cfg.Audio.Backend == "avfoundation" && cfg.Audio.Device == "" {
		// macOS only lets apps hear what the Mac plays through a loopback
		// device; use one if it is installed.
		if dev := media.PickLoopback(media.AVFoundationAudioDevices(ctx, c.deps.FFmpegPath())); dev != "" {
			cfg.Audio.Device = dev
			c.log.Info("capturing sound through loopback device", "device", dev)
		} else {
			cfg.Audio.Enabled = false
			c.audioNotice = LoopbackNotice
		}
	}
	if mode == "virtual" {
		if changed, err := deps.WriteVDDSettings(deps.VDDConfigDir, cfg.Display.Width, cfg.Display.Height, cfg.Display.Refresh); err == nil && changed {
			c.log.Info("virtual display modes updated")
		}
	}
	if _, err := os.Stat(filepath.Join(c.opts.DataDir, "vdd.installed")); err == nil {
		cfg.Display.VirtualOwned = true
	}
	disp := display.New(cfg.Display, c.log)
	// Nothing streams yet: undo anything a crashed previous run left behind
	// (virtual monitor still on, primary display moved).
	disp.RecoverUnclean()
	lease := &displayLease{disp: disp, ctx: ctx}
	webrtcCfg := cfg.WebRTC
	if st := c.netStatus(); st.PublicIP != "" && !st.CGNAT {
		webrtcCfg.PublicIPs = []string{st.PublicIP}
	}
	hcfg := HubConfig(&cfg, disp, c.deps.FFmpegPath(), webrtcCfg)
	hcfg.Acquire, hcfg.Release = lease.acquire, lease.release
	hcfg.Fit = func(maxW, maxH int) {
		if _, err := disp.Fit(maxW, maxH); err != nil {
			c.log.Warn("could not switch the screen to fit the viewer; streaming it as it is", "error", err)
		}
	}
	hcfg.Wake = power.WakeDisplay
	hub, err := stream.NewHub(ctx, hcfg, c.log)
	if err != nil {
		c.stackErr = "Streaming engine: " + err.Error()
		c.log.Error("hub start failed", "error", err)
		return
	}
	c.disp, c.hub, c.stackErr, c.stackMode = disp, hub, "", mode
	c.srv.SetHub(hub)
	c.log.Info("streaming engine ready", "display", mode)
}

// safeRestartStack restarts the engine, turning a panic into a dashboard
// error instead of a crash.
func (c *Controller) safeRestartStack(ctx context.Context) {
	defer func() {
		if r := recover(); r != nil {
			c.log.Error("engine restart crashed (recovered)", "panic", r, "stack", string(debug.Stack()))
			c.stackMu.Lock()
			c.stackErr = fmt.Sprintf("internal error starting the stream engine: %v", r)
			c.stackMu.Unlock()
		}
	}()
	c.restartStack(ctx)
}

// HubConfig builds the streaming engine configuration.
func HubConfig(cfg *config.Config, disp *display.Manager, ffmpeg string, webrtcCfg config.WebRTC) stream.Config {
	return stream.Config{
		Video: media.VideoConfig{
			FFmpeg: ffmpeg, Width: cfg.Display.Width, Height: cfg.Display.Height,
			FPS: cfg.Video.FPS, BitrateKbps: cfg.Video.BitrateKbps, GOPFrames: cfg.Video.GOPFrames(),
			Encoder: cfg.Video.Encoder, Preset: cfg.Video.Preset, Profile: cfg.Video.Profile,
			ShowCursor: cfg.Video.ShowCursor, ExtraArgs: cfg.Video.ExtraArgs,
		},
		Source: func() (media.Source, error) {
			t, err := disp.Target()
			if err != nil {
				return media.Source{}, err
			}
			if t.Test {
				return media.Source{Test: true, Adapter: cfg.Video.GPU}, nil
			}
			return media.ScreenSource(t.Adapter, t.Output), nil
		},
		Audio: media.AudioConfig{FFmpeg: ffmpeg, Backend: cfg.Audio.Backend,
			Device: cfg.Audio.Device, BitrateKbps: cfg.Audio.BitrateKbps},
		Codec:        cfg.Video.Codec,
		AudioEnabled: cfg.Audio.Enabled,
		WebRTC:       webrtcCfg,
		Input: input.Options{Gamepads: cfg.Input.Gamepads, Keyboard: cfg.Input.Keyboard,
			Mouse: cfg.Input.Mouse, MaxGamepads: cfg.Input.MaxGamepads},
		InputEnabled: cfg.Input.Enabled,
		PointerMap:   newPointerMapper(disp).Map,
		MaxClients:   cfg.Server.MaxClients,
	}
}

func listOutputs() []display.Output {
	outs, _ := display.List()
	return outs
}

// LoopbackNotice is what a Mac without a loopback sound device is told: the
// longest thing the control panel's Sound line has to show.
const LoopbackNotice = "To stream sound, install the free BlackHole 2ch audio driver, then in Audio MIDI Setup create a Multi-Output Device (your speakers + BlackHole) and choose it as the Mac's output."

// stackStatus is shown on the dashboard.
type stackStatus struct {
	AudioNotice string       `json:"audio_notice,omitempty"`
	Running     bool         `json:"running"`
	Mode        string       `json:"mode"`
	Error       string       `json:"error,omitempty"`
	Stats       stream.Stats `json:"stats"`
}

func (c *Controller) stackStatus() stackStatus {
	c.stackMu.Lock()
	defer c.stackMu.Unlock()
	st := stackStatus{Running: c.hub != nil, Mode: c.stackMode, Error: c.stackErr, AudioNotice: c.audioNotice}
	if c.hub != nil {
		st.Stats = c.hub.Stats()
	}
	return st
}

func trimErr(err error) string {
	s := err.Error()
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	return s
}

// Link is the address people play from (public if available, else LAN).
func (c *Controller) Link() string { return c.netStatus().Link() }

// TrayStatus is a one-line status for the tray tooltip.
func (c *Controller) TrayStatus() string {
	if len(c.Config().Users) == 0 {
		return "Windstream – open to finish setup"
	}
	st := c.stackStatus()
	switch {
	case st.Running && st.Stats.Clients > 0:
		return fmt.Sprintf("Windstream – streaming to %d", st.Stats.Clients)
	case st.Running:
		return "Windstream – ready"
	default:
		return "Windstream – setting up"
	}
}

type fileStamp struct {
	mod  time.Time
	size int64
}

func stampOf(path string) fileStamp {
	st, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{st.ModTime(), st.Size()}
}

// reloadAccounts picks up accounts changed in the settings file by another
// program (Windstream-Reset-Password.exe) while Windstream is running. Only
// the accounts are taken from the file; everything else is the dashboard's.
// Anyone signed in to a changed account is signed out.
func (c *Controller) reloadAccounts() {
	c.mu.Lock()
	defer c.mu.Unlock()
	stamp := stampOf(c.cfgPath)
	if stamp == (fileStamp{}) || stamp == c.cfgStamp {
		return
	}
	c.cfgStamp = stamp
	disk, err := config.Load(c.cfgPath)
	if err != nil {
		c.log.Warn("settings file changed outside Windstream but cannot be read; keeping the current accounts", "error", err)
		return
	}
	before := map[string]config.User{}
	for _, u := range c.cfg.Users {
		before[u.Name] = u
	}
	changed := false
	for _, u := range disk.Users {
		if old, ok := before[u.Name]; !ok || old != u {
			changed = true
			c.revokeUser(u.Name)
		}
		delete(before, u.Name)
	}
	for name := range before { // removed
		changed = true
		c.revokeUser(name)
	}
	if !changed {
		return
	}
	next := *c.cfg
	next.Users = append([]config.User(nil), disk.Users...)
	if err := next.Validate(); err != nil {
		c.log.Warn("accounts changed outside Windstream are not valid; ignoring them", "error", err)
		return
	}
	c.cfg = &next
	c.auth.SetUsers(server.UsersFromConfig(&next), next.Auth.RequireTOTP)
	c.limiter.Reset()
	if c.panel != nil {
		c.panel.limiter.Reset()
	}
	c.log.Info("accounts updated from the settings file (password reset)", "accounts", len(next.Users))
}

func (c *Controller) revokeUser(name string) {
	c.sessions.RevokeUser(name)
	if c.panel != nil {
		c.panel.sessions.RevokeUser(name)
	}
}
