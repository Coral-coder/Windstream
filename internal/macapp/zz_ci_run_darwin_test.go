//go:build darwin

package macapp

import (
	"os"
	"testing"
)

// TEMPORARY, for the pull request that brings the Mac window: taken out
// before it merges.
//
// The Mac build on GitHub runs one step with full output, after the app
// bundle is built: `go test -run TestDesignatedRequirement -v`. This test
// carries that name so the window tests run there too, with their pictures
// in the log, and so the real install runs against the bundle that step
// has.

func init() {
	if os.Getenv("GITHUB_ACTIONS") == "true" {
		logPictures = true
	}
}

func TestDesignatedRequirementStepAlsoRunsTheWindow(t *testing.T) {
	if os.Getenv("WINDSTREAM_TEST_ADHOC_APP") == "" {
		t.Skip("only in the build step that has the app bundle")
	}
	t.Setenv("WINDSTREAM_TEST_INSTALL", "1")
	for _, sub := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"window", TestWindowSetupMFAAndSignIn},
		{"longest", TestWindowLongestTexts},
		{"closing", TestClosingTheWindowQuitsItsProgram},
		{"program", TestWindowProgram},
		{"install", TestInstallOpenAndRemove},
	} {
		skipped := false
		t.Run(sub.name, func(t *testing.T) {
			defer func() { skipped = t.Skipped() }()
			sub.run(t)
		})
		if skipped {
			t.Errorf("%s did not run", sub.name)
		}
	}
}
