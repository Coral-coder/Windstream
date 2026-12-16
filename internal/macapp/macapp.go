// Package macapp is Windstream as a Mac app: Windstream.app installs itself
// into Applications, runs the streaming server as a login item (a launchd
// agent that macOS restarts if it ever crashes), and shows the Windstream
// window when opened: an ordinary Mac window with setup, sign-in and the
// control panel (Uninstall is on its Help tab). The window is a second
// process of the same app and reaches the server over a private socket;
// there is no web page, no browser and no local port. It has no menu-bar
// icon.
package macapp

import (
	"fmt"
	"html"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// Identifiers macOS knows the app and its login item by.
const (
	BundleID = "com.windstream.app"
	Label    = "com.windstream.agent"
	AppName  = "Windstream.app"
)

// BundlePath returns the .app bundle that contains executable exe.
func BundlePath(exe string) (string, bool) {
	// macOS paths (slash-separated) whatever OS this is compiled for.
	macOSDir := path.Dir(exe)
	contents := path.Dir(macOSDir)
	bundle := path.Dir(contents)
	if path.Base(macOSDir) != "MacOS" || path.Base(contents) != "Contents" || !strings.HasSuffix(bundle, ".app") {
		return "", false
	}
	return bundle, true
}

// AgentPlist is the launchd definition that runs exe as the server at login
// and restarts it if it crashes (but not after Quit, which exits cleanly).
func AgentPlist(exe, logDir string) string {
	esc := func(s string) string { return html.EscapeString(s) }
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array><string>%s</string><string>--agent</string></array>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key>
	<dict><key>SuccessfulExit</key><false/></dict>
	<key>ThrottleInterval</key><integer>5</integer>
	<key>ProcessType</key><string>Interactive</string>
	<key>LimitLoadToSessionType</key><string>Aqua</string>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, Label, esc(exe), esc(path.Join(logDir, "agent.log")), esc(path.Join(logDir, "agent.log")))
}

// InfoPlist is the app bundle's Info.plist.
func InfoPlist(version string) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleName</key><string>Windstream</string>
	<key>CFBundleDisplayName</key><string>Windstream</string>
	<key>CFBundleIdentifier</key><string>%s</string>
	<key>CFBundleExecutable</key><string>Windstream</string>
	<key>CFBundleIconFile</key><string>Windstream</string>
	<key>CFBundlePackageType</key><string>APPL</string>
	<key>CFBundleShortVersionString</key><string>%s</string>
	<key>CFBundleVersion</key><string>%s</string>
	<key>LSMinimumSystemVersion</key><string>12.0</string>
	<key>LSUIElement</key><true/>
	<key>NSHighResolutionCapable</key><true/>
	<key>NSScreenCaptureUsageDescription</key><string>Windstream streams this Mac's screen to your other devices.</string>
	<key>NSAppleEventsUsageDescription</key><string>Windstream shows messages while installing.</string>
	<key>NSHumanReadableCopyright</key><string>Copyright © 2026 Coral-coder. MIT License.</string>
</dict>
</plist>
`, BundleID, html.EscapeString(version), html.EscapeString(version))
}

var (
	plistVersionRE = regexp.MustCompile(`<key>CFBundleShortVersionString</key>\s*<string>([^<]*)</string>`)
	plistProgramRE = regexp.MustCompile(`<key>ProgramArguments</key>\s*<array>\s*<string>([^<]*)</string>`)
)

// plistVersion reads the version out of an Info.plist as InfoPlist writes
// it ("" if there is none).
func plistVersion(infoPlist string) string {
	if m := plistVersionRE.FindStringSubmatch(infoPlist); m != nil {
		return html.UnescapeString(m[1])
	}
	return ""
}

// plistProgram reads the program out of a login item definition as
// AgentPlist writes it ("" if there is none).
func plistProgram(agentPlist string) string {
	if m := plistProgramRE.FindStringSubmatch(agentPlist); m != nil {
		return html.UnescapeString(m[1])
	}
	return ""
}

// bundleVersion is the version of the app at bundle as it is on disk now
// ("" if it cannot be read).
func bundleVersion(bundle string) string {
	b, err := os.ReadFile(filepath.Join(bundle, "Contents", "Info.plist"))
	if err != nil {
		return ""
	}
	return plistVersion(string(b))
}
