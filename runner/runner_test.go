package runner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/afero"

	"github.com/filebrowser/filebrowser/v2/settings"
	"github.com/filebrowser/filebrowser/v2/users"
)

// newHookUser returns a user whose filesystem is rooted at scope, so
// user.FullPath resolves a virtual path against that real scope exactly as it
// does in production.
func newHookUser(scope string) *users.User {
	u := &users.User{Scope: scope}
	u.Fs = afero.NewBasePathFs(afero.NewOsFs(), scope)
	return u
}

// RunHookAt must evaluate the destination separately for the before hook, the
// wrapped action and the after hook. The move handler only learns the final
// suffixed path inside the action, so the after hook has to observe that path
// rather than the originally requested one.
func TestRunHookAtUsesFinalDestinationForAfterHook(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "hook.log")

	// A portable hook that appends TRIGGER and DESTINATION on each invocation.
	script := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(script, []byte(
		"#!/bin/sh\n"+
			"printf '%s %s\\n' \"$TRIGGER\" \"$DESTINATION\" >> \""+logFile+"\"\n",
	), 0o755); err != nil {
		t.Fatal(err)
	}

	r := &Runner{
		Enabled: true,
		Settings: &settings.Settings{
			Commands: map[string][]string{
				"before_rename": {script},
				"after_rename":  {script},
			},
		},
	}

	user := newHookUser("/srv")

	finalDst := ""
	err := r.RunHookAt(func() error {
		// Simulate the allocate-and-move sequence discovering the real suffix.
		finalDst = "/target(1).txt"
		return nil
	}, "rename", "/alpha.txt", func() string {
		if finalDst == "" {
			return "/target.txt"
		}
		return finalDst
	}, user)
	if err != nil {
		t.Fatalf("RunHookAt failed: %v", err)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("hook did not run: %v", err)
	}
	got := string(data)
	want := "before_rename /srv/target.txt\nafter_rename /srv/target(1).txt\n"
	if got != want {
		t.Fatalf("hook log mismatch:\ngot:\n%q\nwant:\n%q", got, want)
	}
}

// RunHook keeps its original static-destination behavior: before and after
// hooks both receive the same, eagerly supplied path.
func TestRunHookKeepsStaticDestination(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "hook.log")
	script := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(script, []byte(
		"#!/bin/sh\n"+
			"printf '%s %s\\n' \"$TRIGGER\" \"$DESTINATION\" >> \""+logFile+"\"\n",
	), 0o755); err != nil {
		t.Fatal(err)
	}

	r := &Runner{
		Enabled: true,
		Settings: &settings.Settings{
			Commands: map[string][]string{
				"before_rename": {script},
				"after_rename":  {script},
			},
		},
	}

	if err := r.RunHook(func() error { return nil }, "rename", "/a.txt", "/b.txt", newHookUser("/srv")); err != nil {
		t.Fatalf("RunHook failed: %v", err)
	}

	data, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("hook did not run: %v", err)
	}
	got := string(data)
	want := "before_rename /srv/b.txt\nafter_rename /srv/b.txt\n"
	if got != want {
		t.Fatalf("hook log mismatch:\ngot:\n%q\nwant:\n%q", got, want)
	}
}
