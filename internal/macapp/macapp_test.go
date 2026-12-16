package macapp

import (
	"encoding/xml"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBundlePath(t *testing.T) {
	b, ok := BundlePath("/Applications/Windstream.app/Contents/MacOS/Windstream")
	if !ok || b != "/Applications/Windstream.app" {
		t.Fatalf("got %q %v", b, ok)
	}
	// A translocated copy (launched straight from Downloads) is a bundle too.
	if b, ok := BundlePath("/private/var/folders/x/AppTranslocation/ABC/d/Windstream.app/Contents/MacOS/Windstream"); !ok || !strings.HasSuffix(b, "/d/Windstream.app") {
		t.Fatalf("translocated: %q %v", b, ok)
	}
	for _, exe := range []string{"/usr/local/bin/windstream", "/tmp/Contents/MacOS/x"} {
		if _, ok := BundlePath(exe); ok {
			t.Errorf("%s taken for a bundle", exe)
		}
	}
}

func TestPlistsAreWellFormed(t *testing.T) {
	for name, doc := range map[string]string{
		"agent": AgentPlist("/Applications/Windstream.app/Contents/MacOS/Windstream", "/Users/a b/Library/Application Support/Windstream/logs"),
		"info":  InfoPlist("1.0.15"),
	} {
		d := xml.NewDecoder(strings.NewReader(doc))
		d.Strict = false
		for {
			if _, err := d.Token(); err != nil {
				if err.Error() != "EOF" {
					t.Errorf("%s: %v", name, err)
				}
				break
			}
		}
	}
	a := AgentPlist("/Applications/Windstream.app/Contents/MacOS/Windstream", "/l")
	for _, want := range []string{"<string>--agent</string>", "<key>SuccessfulExit</key><false/>", "RunAtLoad", Label} {
		if !strings.Contains(a, want) {
			t.Errorf("agent plist lacks %q", want)
		}
	}
	// The app is marked as a background one for the login item's sake;
	// the window's process makes itself a regular app when it starts.
	if !strings.Contains(InfoPlist("1.2.3"), "<key>LSUIElement</key><true/>") {
		t.Error("the login item (the streaming server) would show a Dock icon")
	}
}

// The window finds out which version is installed, and where, from the
// files the app itself wrote.
func TestPlistReaders(t *testing.T) {
	if got := plistVersion(InfoPlist("1.0.21")); got != "1.0.21" {
		t.Errorf("version read back as %q", got)
	}
	if got := plistVersion(InfoPlist("1.0.21-a&b")); got != "1.0.21-a&b" {
		t.Errorf("version with a special character read back as %q", got)
	}
	if got := plistVersion("<plist></plist>"); got != "" {
		t.Errorf("no version read as %q", got)
	}
	const exe = "/Users/a & b/Applications/Windstream.app/Contents/MacOS/Windstream"
	if got := plistProgram(AgentPlist(exe, "/l")); got != exe {
		t.Errorf("program read back as %q", got)
	}
	if got := plistProgram("<plist></plist>"); got != "" {
		t.Errorf("no program read as %q", got)
	}

	bundle := filepath.Join(t.TempDir(), "Windstream.app")
	if got := bundleVersion(bundle); got != "" {
		t.Errorf("a missing app has version %q", got)
	}
	if err := os.MkdirAll(filepath.Join(bundle, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "Contents", "Info.plist"), []byte(InfoPlist("2.3.4")), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := bundleVersion(bundle); got != "2.3.4" {
		t.Errorf("installed version read as %q", got)
	}
}
