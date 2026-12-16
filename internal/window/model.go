// Package window is what the Windstream window shows and how it talks to
// the server, for both the Windows window (winapp) and the Mac one
// (macapp). It is worked out from the server's answers and kept free of
// system calls, so it is tested everywhere.
package window

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"runtime"
	"strings"
	"time"

	qrcode "github.com/skip2/go-qrcode"

	"github.com/coral-coder/windstream/internal/control"
)

// Mac says the window runs on a Mac: the words then say "Mac" where the
// Windows window says "PC", and lines end the way Mac text fields expect.
var Mac = runtime.GOOS == "darwin"

// pc is the word for the computer Windstream runs on.
func pc() string {
	if Mac {
		return "Mac"
	}
	return "PC"
}

// NL separates lines in text the window shows.
func NL() string {
	if Mac {
		return "\n"
	}
	return "\r\n"
}

// State is the server's answer to GET /api/state. Signed out it
// carries only the first four fields.
type State struct {
	Version      string            `json:"version"`
	SetupNeeded  bool              `json:"setup_needed"`
	LoggedIn     bool              `json:"logged_in"`
	Dev          bool              `json:"dev"`
	User         string            `json:"user"`
	Users        []User            `json:"users"`
	LastCrash    string            `json:"last_crash"`
	ConfigNotice string            `json:"config_notice"`
	SignIns      []SignIn          `json:"sign_ins"`
	Deps         []Dep             `json:"deps"`
	Update       Update            `json:"update"`
	Network      Net               `json:"network"`
	Stream       Stream            `json:"stream"`
	HTTPSError   string            `json:"https_error"`
	Settings     *control.Settings `json:"settings"`
	SteamFound   bool              `json:"steam_found"`
	Monitors     []Monitor         `json:"monitors"`
	Link         string            `json:"link"`
	Logs         []string          `json:"logs"`
}

type User struct {
	Name string `json:"name"`
	TOTP bool   `json:"totp"`
}

type SignIn struct {
	Time   time.Time `json:"time"`
	User   string    `json:"user"`
	IP     string    `json:"ip"`
	Result string    `json:"result"`
	Count  int       `json:"count"`
}

type Dep struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Purpose  string  `json:"purpose"`
	State    string  `json:"state"`
	Progress float64 `json:"progress"`
	Detail   string  `json:"detail"`
	// Action "allow" marks a macOS permission the user still has to give.
	Action string `json:"action"`
}

type Update struct {
	Supported  bool   `json:"supported"`
	Current    string `json:"current"`
	Latest     string `json:"latest"`
	Available  bool   `json:"available"`
	Auto       bool   `json:"auto"`
	Unattended bool   `json:"unattended"`
	State      string `json:"state"`
	Progress   int    `json:"progress"`
	Error      string `json:"error"`
	Checked    string `json:"checked"`
}

type Net struct {
	UPnP               string   `json:"upnp"`
	PublicIP           string   `json:"public_ip"`
	CGNAT              bool     `json:"cgnat"`
	Hostname           string   `json:"hostname"`
	PublicURL          string   `json:"public_url"`
	LANURL             string   `json:"lan_url"`
	Forward            []string `json:"forward"`
	Checked            string   `json:"checked"`
	PublicCheck        string   `json:"public_check"`
	PublicCheckDetail  string   `json:"public_check_detail"`
	PublicCheckForeign bool     `json:"public_check_foreign"`
	SeenFromOutside    bool     `json:"seen_from_outside"`
}

type Stream struct {
	AudioNotice string `json:"audio_notice"`
	Running     bool   `json:"running"`
	Mode        string `json:"mode"`
	Error       string `json:"error"`
	Stats       struct {
		Error      string `json:"error"`
		AudioError string `json:"audio_error"`
		Clients    int    `json:"clients"`
		Encoder    string `json:"encoder"`
	} `json:"stats"`
}

type Monitor struct {
	Index   int    `json:"index"`
	Name    string `json:"name"`
	Monitor string `json:"monitor"`
	Size    string `json:"size"`
	Primary bool   `json:"primary"`
}

// NewAccount is the server's answer to POST /api/setup/begin.
type NewAccount struct {
	Token   string `json:"token"`
	Secret  string `json:"secret"`
	OTPAuth string `json:"otpauth"` // what the authenticator app scans
}

// API talks to the server: over the window process's pipe in the
// app, straight to a control.PanelBridge in tests.
type API func(method, path, body string) (control.BridgeResponse, error)

// do sends one request. in (if not nil) is sent as JSON with POST; out (if
// not nil) receives the JSON answer. The server's own words are the error.
func (api API) Do(path string, in, out any) error {
	method, body := "GET", ""
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		method, body = "POST", string(b)
	}
	r, err := api(method, path, body)
	if err != nil {
		return err
	}
	if r.Status >= 400 {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal([]byte(r.Body), &e)
		if e.Error == "" {
			e.Error = fmt.Sprintf("Windstream answered with error %d", r.Status)
		}
		return errors.New(e.Error)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal([]byte(r.Body), out); err != nil {
		return errors.New("Windstream gave an answer this window does not understand")
	}
	return nil
}

// logsZip fetches the troubleshooting bundle.
func (api API) LogsZip() (name string, data []byte, err error) {
	r, err := api("GET", "/api/logs.zip", "")
	if err != nil {
		return "", nil, err
	}
	if r.Status >= 400 || !r.Base64 {
		return "", nil, errors.New("Could not collect the logs")
	}
	data, err = base64.StdEncoding.DecodeString(r.Body)
	if err != nil {
		return "", nil, errors.New("Could not collect the logs")
	}
	name = r.Filename
	if name == "" || strings.ContainsAny(name, `/\:*?"<>|`) {
		name = "windstream-logs.zip"
	}
	return name, data, nil
}

// ---- words on the Home tab ----

func (s *State) LinkText() string {
	if s.Link == "" {
		return "Working out your address…"
	}
	return s.Link
}

// lanLine says where else the stream can be opened.
func (s *State) LanLine() string {
	n := s.Network
	switch {
	case n.PublicURL != "" && s.Link != n.PublicURL:
		return "This link works on your home network. Away from home, try " + n.PublicURL +
			" on your phone with Wi-Fi off: this " + pc() + " can't test that one from inside your home, but once it's used from outside, Windstream confirms it here."
	case n.LANURL != "" && n.LANURL != s.Link && n.SeenFromOutside:
		return "Confirmed working from outside your home. On your home Wi-Fi use " + n.LANURL +
			" (your browser will show a certificate warning for this one)."
	case n.LANURL != "" && n.LANURL != s.Link:
		return "On your home Wi-Fi you can also use " + n.LANURL +
			" (your browser will show a certificate warning for this one)."
	}
	return ""
}

// netWarning explains why the link may not work from outside, or "".
func (s *State) NetWarning() string {
	n := s.Network
	failed := n.PublicCheck == "failed"
	switch {
	case n.CGNAT:
		return "Your internet provider shares your public IP with other customers (CGNAT), so this " + pc() + " can't be reached directly from outside. It works on your home network; for outside access ask your ISP for a public IP."
	case failed && n.PublicCheckForeign && n.UPnP == "mapped":
		return "When this " + pc() + " opens its own internet link (" + n.PublicURL + "), your router answers itself instead (that's the \"no-man zone\" page). Many routers do this for devices at home, so the link may still work from outside: try it on your phone with Wi-Fi off."
	case failed && n.PublicCheckForeign:
		return "At your internet address (" + n.PublicURL + ") another device answers instead of this " + pc() + ", usually the router's own page (for example a \"no-man zone\" error). Make sure the port forwards on the Internet tab point to this " + pc() + ". Windstream re-checks every few minutes."
	case failed && n.UPnP == "mapped":
		return "Your router opened the ports, but this " + pc() + " can't reach its own internet link (" + n.PublicURL + "). Many routers can't loop back to themselves, so it should still work from outside your home: try it on your phone with Wi-Fi off. At home, use " + n.LANURL + "."
	case failed:
		// The server's own words for what went wrong say "this PC".
		detail := strings.ReplaceAll(n.PublicCheckDetail, "this PC", "this "+pc())
		if detail == "" {
			detail = "something else answered"
		}
		return "Your internet link (" + n.PublicURL + ") doesn't reach this " + pc() + " yet: " + detail + ". Until it does, the link only works on your home network. Add the port forwards shown on the Internet tab (Windstream re-checks every few minutes)."
	case n.UPnP != "" && n.UPnP != "mapped" && n.UPnP != "disabled":
		return "Automatic router setup failed. Add the port forwards shown on the Internet tab so the link works outside your home."
	case n.PublicURL == "" && !s.Dev && n.Checked != "":
		return "Couldn't detect your public address. The home-network link still works."
	case n.PublicURL == "" && !s.Dev:
		return "Still detecting your public address…"
	}
	return ""
}

func (s *State) CrashNote() string {
	if s.LastCrash == "" {
		return ""
	}
	return "Windstream hit a problem and restarted itself automatically (" + s.LastCrash + "). Use \"Save logs\" on the Help tab to send the details."
}

// notices is everything on the Home tab that needs attention, one
// paragraph each.
func (s *State) Notices() string {
	var out []string
	for _, t := range []string{s.NetWarning(), s.CrashNote(), s.ConfigNotice} {
		if t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, NL()+NL())
}

func (s *State) EngineText() string {
	st := s.Stream
	switch {
	case s.HTTPSError != "":
		return "HTTPS server: " + s.HTTPSError
	case st.Error != "":
		return st.Error
	case st.Stats.Error != "":
		return st.Stats.Error
	case !st.Running:
		return "Starting…"
	case st.Mode == "virtual":
		return "Ready (virtual screen, on while streaming)"
	case st.Mode == "test":
		return "Ready (test pattern)"
	}
	return "Ready (monitor)"
}

func (s *State) EncoderText() string {
	if s.Stream.Stats.Encoder != "" {
		return s.Stream.Stats.Encoder
	}
	return "chosen when someone connects"
}

func (s *State) AudioText() string {
	st := s.Stream
	switch {
	case s.Settings == nil || !s.Settings.Audio:
		return "off"
	case st.AudioNotice != "":
		return "needs a loopback driver. " + st.AudioNotice
	case st.Stats.AudioError != "":
		return "no audio device found on this " + pc()
	case st.Running && st.Stats.Clients > 0:
		return "on"
	}
	return "on when streaming"
}

// DepsText lists what Windstream set up on this computer, one line each.
func (s *State) DepsText() string {
	var b strings.Builder
	for _, d := range s.Deps {
		var sub string
		switch d.State {
		case "ready":
			sub = "ready"
		case "error":
			sub = "problem: " + d.Detail
			if d.Action == "allow" {
				// A permission the person at the Mac has not given yet;
				// the window has a button for it.
				sub = "not allowed yet"
			}
		case "pending":
			sub = "waiting…"
		case "skipped":
			sub = "not used. " + d.Detail
		case "downloading":
			sub = fmt.Sprintf("downloading… %d%%", int(d.Progress*100+0.5))
		default: // installing
			sub = d.State + "…"
			if d.Detail != "" {
				sub = d.Detail
			}
		}
		b.WriteString(d.Name + ": " + strings.TrimSpace(sub) + NL())
	}
	return strings.TrimRight(b.String(), NL())
}

// ---- words on the Internet tab ----

func (n Net) UPnPText() string {
	switch n.UPnP {
	case "mapped":
		return "Ports opened automatically"
	case "disabled":
		return "Automatic setup off"
	case "unavailable":
		return "No UPnP router found"
	case "error":
		return "Router refused"
	}
	return "…"
}

func (n Net) PublicIPText() string {
	switch {
	case n.PublicIP != "":
		return n.PublicIP
	case n.Checked != "":
		return "Couldn't detect"
	}
	return "…"
}

func (n Net) HostnameText() string {
	if n.Hostname == "" {
		return "—"
	}
	return n.Hostname
}

// forwardText tells which port forwards the router needs, or "" when the
// server lists none.
func (n Net) ForwardText() string {
	if len(n.Forward) == 0 {
		return ""
	}
	why := "Your router didn't accept automatic setup. Add these port forwards in its settings:"
	switch n.UPnP {
	case "disabled":
		why = "Automatic router setup is off. To use the link outside your home, add these port forwards in your router:"
	case "mapped":
		why = "If the link doesn't work from outside your home, check that your router has these port forwards (and that it is the only router between this " + pc() + " and the internet):"
	}
	return why + NL() + strings.Join(n.Forward, NL())
}

// ---- accounts and sign-ins ----

func (s *State) UserLine(u User) string {
	line := u.Name
	if u.Name == s.User {
		line += " (you)"
	}
	if !u.TOTP {
		line += " · no 2-step code"
	}
	return line
}

var homeIP = regexp.MustCompile(`(?i)^(10\.|192\.168\.|172\.(1[6-9]|2\d|3[01])\.|127\.|::1$|fe80:|f[cd])`)

func isHomeIP(ip string) bool { return homeIP.MatchString(ip) }

// SignInLine is one entry of "Recent sign-ins".
func SignInLine(e SignIn) string {
	var what string
	switch {
	case e.Result == "ok":
		what = e.User + " signed in"
	case e.Result == "rate_limited":
		what = "Too many attempts, blocked for a minute"
	case e.User != "":
		what = `Wrong password or code for "` + e.User + `"`
	default:
		what = "Wrong password or code"
	}
	if e.Count > 1 {
		what += fmt.Sprintf(" (%d times)", e.Count)
	}
	where := "from " + e.IP
	if isHomeIP(e.IP) {
		where = "from your home network"
	}
	return e.Time.Local().Format("Jan 2, 3:04 PM") + "   " + what + " " + where
}

// signInLines is the list as shown: the newest 15, newest first as the
// server sends them.
func (s *State) SignInLines() []string {
	list := s.SignIns
	if len(list) > 15 {
		list = list[:15]
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		out = append(out, SignInLine(e))
	}
	return out
}

// ---- updates ----

func (u Update) Line() string {
	switch {
	case u.State == "downloading":
		return fmt.Sprintf("Downloading Windstream %s… %d%%", u.Latest, u.Progress)
	case u.State == "installing":
		return "Installing Windstream " + u.Latest + ". Windstream restarts in a moment and this window comes back by itself."
	case u.State == "checking":
		return "Checking for updates…"
	case u.Available:
		line := "Windstream " + u.Latest + " is available (you have " + u.Current + ")."
		if u.Unattended && u.Auto {
			line += " It installs by itself when nobody is connected, or nobody has used the mouse, keyboard or a controller for 5 minutes; viewers reconnect by themselves."
		}
		return line
	case u.Checked != "":
		return "Windstream " + u.Current + " is up to date."
	}
	return "Windstream " + u.Current + ". Windstream checks for updates a couple of minutes after it starts."
}

func (u Update) Busy() bool { return u.State == "downloading" || u.State == "installing" }

// ---- settings ----

// Choice is one entry of a drop-down list: what is saved and what is shown.
type Choice struct{ Value, Label string }

var (
	ResolutionChoices = []Choice{{"1280x720", "1280x720"}, {"1600x900", "1600x900"}, {"1920x1080", "1920x1080"},
		{"2560x1440", "2560x1440"}, {"3440x1440", "3440x1440"}, {"3840x2160", "3840x2160"}}
	FPSChoices     = []Choice{{"30", "30 fps"}, {"60", "60 fps"}, {"90", "90 fps"}, {"120", "120 fps"}}
	EncoderChoices = []Choice{{"auto", "Automatic (GPU)"}, {"nvenc", "NVIDIA NVENC"}, {"amf", "AMD AMF"},
		{"qsv", "Intel Quick Sync"}, {"x264", "Software (CPU)"}}
	CodecChoices = []Choice{{"auto", "Automatic (best for the viewer's device)"}, {"av1", "AV1 (most efficient; RTX 40/RX 7000/Arc)"},
		{"h265", "HEVC / H.265"}, {"h264", "H.264 (most compatible)"}}
	ScreenChoices = []Choice{{"virtual", "Virtual screen (no monitor needed)"}, {"monitor", "A real monitor"}}

	// A Mac encodes with Apple's own engine, and has no AV1 encoder.
	MacEncoderChoices = []Choice{{"auto", "Automatic (Apple media engine)"}, {"videotoolbox", "Apple VideoToolbox"},
		{"x264", "Software (CPU)"}}
	MacCodecChoices = []Choice{{"auto", "Automatic (best for the viewer's device)"}, {"h265", "HEVC / H.265"},
		{"h264", "H.264 (most compatible)"}}
)

// WithChoice adds value to the list when the saved setting is not one of
// the usual ones (set in the settings file by hand).
func WithChoice(list []Choice, value string) []Choice {
	if value == "" {
		return list
	}
	for _, c := range list {
		if c.Value == value {
			return list
		}
	}
	return append(append([]Choice(nil), list...), Choice{value, value})
}

func MonitorChoices(monitors []Monitor) []Choice {
	var out []Choice
	for _, m := range monitors {
		name := m.Monitor
		if name == "" {
			name = m.Name
		}
		label := fmt.Sprintf("%d: %s (%s)", m.Index, name, m.Size)
		if m.Primary {
			label += " · main"
		}
		out = append(out, Choice{fmt.Sprint(m.Index), label})
	}
	if len(out) == 0 {
		out = []Choice{{"0", "Primary monitor"}}
	}
	return out
}

// Bitrate slider range; a saved value outside it widens the slider.
const (
	BitrateMin = 5
	BitrateMax = 80
)

// ---- small helpers ----

// GroupSecret splits an authenticator key into groups of four for typing.
func GroupSecret(secret string) string {
	var b strings.Builder
	for i, r := range secret {
		if i > 0 && i%4 == 0 {
			b.WriteByte(' ')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// logsCopyText is what "Copy recent activity" puts on the clipboard.
func (s *State) LogsCopyText() string {
	lines := []string{"Windstream " + s.Version}
	if s.LastCrash != "" {
		lines = append(lines, "Last crash: "+s.LastCrash)
	}
	logs := s.Logs
	if len(logs) > 200 {
		logs = logs[len(logs)-200:]
	}
	return strings.Join(append(lines, logs...), NL())
}

// QRModules is the QR code for text as a grid of dark (true) and light
// squares, quiet border included. The window draws it itself, so it stays
// sharp at any screen scale.
func QRModules(text string) ([][]bool, error) {
	if text == "" {
		return nil, errors.New("nothing to encode")
	}
	q, err := qrcode.New(text, qrcode.Medium)
	if err != nil {
		return nil, err
	}
	return q.Bitmap(), nil
}
