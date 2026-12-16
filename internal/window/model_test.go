package window

import (
	"encoding/json"
	"io"
	"log/slog"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/coral-coder/windstream/internal/auth"
	"github.com/coral-coder/windstream/internal/control"
)

const modelPassword = "a-long-test-password"

// modelBridge is the real control panel of a controller that is not
// running, and the window's way of calling it.
func modelBridge(t *testing.T) API {
	t.Helper()
	b, err := control.NewOfflineBridge(control.Options{DataDir: t.TempDir(), Dev: true, Version: "9.9.9",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Logs: control.NewLogBuffer(50)})
	if err != nil {
		t.Fatal(err)
	}
	return func(method, path, body string) (control.BridgeResponse, error) {
		return b.Call(control.BridgeRequest{Method: method, Path: path, Body: body}), nil
	}
}

// First-run setup the way the window does it: username and password, then
// a code from the authenticator, against the real handlers.
func TestModelFirstRunSetup(t *testing.T) {
	api := modelBridge(t)
	var st State
	if err := api.Do("/api/state", nil, &st); err != nil {
		t.Fatal(err)
	}
	if !st.SetupNeeded || st.LoggedIn {
		t.Fatalf("a new install: setup needed %v, signed in %v", st.SetupNeeded, st.LoggedIn)
	}
	var acct NewAccount
	err := api.Do("/api/setup/begin", map[string]string{"username": "tester", "password": "short"}, &acct)
	if err == nil || !strings.Contains(err.Error(), "12 characters") {
		t.Fatalf("a short password: %v", err)
	}
	if err := api.Do("/api/setup/begin", map[string]string{"username": "tester", "password": modelPassword}, &acct); err != nil {
		t.Fatal(err)
	}
	if acct.Token == "" || len(acct.Secret) != 32 || !strings.HasPrefix(acct.OTPAuth, "otpauth://totp/") {
		t.Fatalf("new account answer lacks a token, key or authenticator link")
	}
	if qr, err := QRModules(acct.OTPAuth); err != nil || len(qr) < 21 || len(qr[0]) != len(qr) {
		t.Fatalf("QR code: %d modules, %v", len(qr), err)
	}
	if s := GroupSecret(acct.Secret); strings.ReplaceAll(s, " ", "") != acct.Secret || !strings.Contains(s, " ") {
		t.Errorf("key shown as %d characters in groups", len(s))
	}
	// Not an account until the code is confirmed.
	if err := api.Do("/api/state", nil, &st); err != nil || !st.SetupNeeded {
		t.Fatalf("before the code: setup needed %v, %v", st.SetupNeeded, err)
	}
	if err := api.Do("/api/setup/finish", map[string]string{"token": acct.Token, "code": "000000x"}, nil); err == nil {
		t.Fatal("a wrong code was accepted")
	}
	code, err := auth.TOTPCode(acct.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Do("/api/setup/finish", map[string]string{"token": acct.Token, "code": code}, nil); err != nil {
		t.Fatal(err)
	}
	st = State{}
	if err := api.Do("/api/state", nil, &st); err != nil {
		t.Fatal(err)
	}
	if st.SetupNeeded || !st.LoggedIn || st.User != "tester" || len(st.Users) != 1 || !st.Users[0].TOTP {
		t.Fatalf("after setup: setup needed %v, signed in %v as %q, accounts %+v", st.SetupNeeded, st.LoggedIn, st.User, st.Users)
	}
	if st.Settings == nil || st.Version != "9.9.9" {
		t.Fatalf("signed-in state lacks settings or version %q", st.Version)
	}
	if got := st.UserLine(st.Users[0]); got != "tester (you)" {
		t.Errorf("account line %q", got)
	}
	// Sign out, then back in with the password.
	if err := api.Do("/api/logout", struct{}{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.Do("/api/login", map[string]string{"username": "tester", "password": "not the password"}, nil); err == nil {
		t.Fatal("a wrong password signed in")
	}
	if err := api.Do("/api/login", map[string]string{"username": "tester", "password": modelPassword}, nil); err != nil {
		t.Fatal(err)
	}
}

// Every field the window reads is one the server sends under that name.
func TestModelMatchesServerState(t *testing.T) {
	api := modelBridge(t)
	var acct NewAccount
	if err := api.Do("/api/setup/begin", map[string]string{"username": "tester", "password": modelPassword}, &acct); err != nil {
		t.Fatal(err)
	}
	code, _ := auth.TOTPCode(acct.Secret, time.Now())
	if err := api.Do("/api/setup/finish", map[string]string{"token": acct.Token, "code": code}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := api("GET", "/api/state", "")
	if err != nil || r.Status != 200 {
		t.Fatalf("state: %v %d", err, r.Status)
	}
	var real map[string]any
	if err := json.Unmarshal([]byte(r.Body), &real); err != nil {
		t.Fatal(err)
	}
	var missing []string
	var check func(path string, typ reflect.Type, have map[string]any)
	check = func(path string, typ reflect.Type, have map[string]any) {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				continue
			}
			v, ok := have[name]
			if !ok {
				missing = append(missing, path+name)
				continue
			}
			ft := f.Type
			if ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if sub, isObj := v.(map[string]any); isObj && ft.Kind() == reflect.Struct && ft != reflect.TypeOf(time.Time{}) {
				check(path+name+".", ft, sub)
			}
		}
	}
	check("", reflect.TypeOf(State{}), real)
	sort.Strings(missing)
	// Sent only when there is something to say.
	sometimes := map[string]bool{}
	for _, name := range optionalStateFields {
		sometimes[name] = true
	}
	for _, name := range missing {
		if !sometimes[name] {
			t.Errorf("the window reads %q, which the server's state does not have", name)
		}
	}
}

func TestModelTexts(t *testing.T) {
	s := &State{User: "Ana", Users: []User{{Name: "Ana", TOTP: true}, {Name: "Bo"}}}
	if got := s.UserLine(s.Users[1]); !strings.Contains(got, "Bo") || !strings.Contains(got, "no 2-step code") {
		t.Errorf("an account without a code reads %q", got)
	}
	if s.LinkText() == "" {
		t.Error("no text while the link is being worked out")
	}
	s.Link = "https://example.invalid/"
	if got := s.LinkText(); got != s.Link {
		t.Errorf("link reads %q", got)
	}
	if got := WithChoice([]Choice{{"a", "A"}}, "zz"); len(got) != 2 || got[1].Value != "zz" {
		t.Errorf("a value outside the list is dropped: %v", got)
	}
	if got := WithChoice([]Choice{{"a", "A"}}, "a"); len(got) != 1 {
		t.Errorf("a listed value is added twice: %v", got)
	}
	if !isHomeIP("192.168.1.20") || isHomeIP("8.8.8.8") {
		t.Error("home addresses are told apart wrongly")
	}
	u := Update{Supported: true, Current: "1.0.0", Latest: "1.0.1", Available: true}
	if got := u.Line(); !strings.Contains(got, "1.0.1") {
		t.Errorf("update line %q", got)
	}
	if !(Update{State: "downloading"}).Busy() || (Update{}).Busy() {
		t.Error("update busy state is wrong")
	}
}

// optionalStateFields are sent by the server only when they apply (their
// tags there say omitempty or omitzero).
var optionalStateFields = []string{
	"network.public_check_detail", "network.public_check_foreign", "network.seen_from_outside",
	"stream.audio_notice", "stream.error", "stream.stats.audio_error", "stream.stats.error",
	"update.checked", "update.error", "update.latest", "update.progress", "update.state",
}

// The same words serve the Windows window and the Mac one; only the name
// of the computer and the line ends differ.
func TestModelWordsForMacAndPC(t *testing.T) {
	was := Mac
	defer func() { Mac = was }()
	s := &State{Deps: []Dep{
		{ID: "ffmpeg", Name: "Encoder", State: "ready"},
		{ID: "perm-screen", Name: "Screen Recording permission", State: "error", Action: "allow",
			Detail: "Needed to stream the screen: System Settings and so on"},
		{ID: "x", Name: "Other", State: "error", Detail: "it broke"},
	}}
	s.Network.CGNAT = true

	Mac = true
	if NL() != "\n" {
		t.Errorf("Mac line end %q", NL())
	}
	mac := s.DepsText()
	if want := "Encoder: ready\nScreen Recording permission: not allowed yet\nOther: problem: it broke"; mac != want {
		t.Errorf("Mac setup list reads\n%q\nwant\n%q", mac, want)
	}
	if strings.Contains(mac, "\r") {
		t.Errorf("Mac text has a Windows line end: %q", mac)
	}
	if got := s.NetWarning(); !strings.Contains(got, "this Mac") || strings.Contains(got, "PC") {
		t.Errorf("Mac wording %q", got)
	}

	Mac = false
	if NL() != "\r\n" {
		t.Errorf("Windows line end %q", NL())
	}
	if got := s.DepsText(); got != strings.ReplaceAll(mac, "\n", "\r\n") {
		t.Errorf("Windows setup list reads %q", got)
	}
	if got := s.NetWarning(); !strings.Contains(got, "this PC") || strings.Contains(got, "Mac") {
		t.Errorf("Windows wording %q", got)
	}
}
