package search

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/spf13/afero"
)

// allowAllChecker is the trivial rules.Checker used by the Search unit tests;
// rule filtering itself is covered through the HTTP handler tests.
type allowAllChecker struct{}

func (allowAllChecker) Check(string) bool { return true }

// faultFs is an afero.Fs backed by an in-memory filesystem with hooks to
// inject filesystem errors (and, via hooks, blocking) at specific paths.
// It intentionally does not implement afero.Lstater, so afero.Walk routes
// lstat/stat calls through the overridden Stat.
type faultFs struct {
	afero.Fs

	mu       sync.Mutex
	statErr  map[string]error
	openErr  map[string]error
	statHook func(name string)
	openHook func(name string)
}

func newFaultFs() *faultFs {
	return &faultFs{
		Fs:      afero.NewMemMapFs(),
		statErr: map[string]error{},
		openErr: map[string]error{},
	}
}

func (f *faultFs) Stat(name string) (os.FileInfo, error) {
	f.mu.Lock()
	hook := f.statHook
	injected := f.statErr[name]
	f.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	if injected != nil {
		return nil, injected
	}
	return f.Fs.Stat(name)
}

func (f *faultFs) Open(name string) (afero.File, error) {
	f.mu.Lock()
	hook := f.openHook
	injected := f.openErr[name]
	f.mu.Unlock()
	if hook != nil {
		hook(name)
	}
	if injected != nil {
		return nil, injected
	}
	return f.Fs.Open(name)
}

func TestSearchRootErrorIsPropagated(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
		want func(error) bool
	}{
		{
			name: "root does not exist",
			err:  os.ErrNotExist,
			want: func(err error) bool { return errors.Is(err, os.ErrNotExist) },
		},
		{
			name: "root permission denied",
			err:  os.ErrPermission,
			want: func(err error) bool { return errors.Is(err, os.ErrPermission) },
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fs := newFaultFs()
			fs.statErr["/search-root"] = tc.err

			var reported []string
			err := Search(context.Background(), fs, "/search-root", "anything", allowAllChecker{},
				func(path string, _ os.FileInfo) error {
					reported = append(reported, path)
					return nil
				})

			if err == nil {
				t.Fatal("Search returned nil for a failing root stat; error was swallowed")
			}
			if !tc.want(err) {
				t.Fatalf("Search error %v does not wrap %v", err, tc.err)
			}
			if len(reported) != 0 {
				t.Fatalf("found callback must not run when the root cannot be stat'd, got %v", reported)
			}
		})
	}
}

func TestSearchSubtreeErrorAbortsAndKeepsEarlierMatches(t *testing.T) {
	t.Parallel()

	fs := newFaultFs()
	if err := fs.MkdirAll("/bad-dir", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/aaa-match.txt", []byte("before"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := afero.WriteFile(fs, "/bad-dir/secret-match.txt", []byte("inside"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Reading the bad directory's entries fails with EACCES.
	fs.openErr["/bad-dir"] = os.ErrPermission

	var matches []string
	err := Search(context.Background(), fs, "/", "match", allowAllChecker{},
		func(path string, _ os.FileInfo) error {
			matches = append(matches, path)
			return nil
		})

	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("expected permission error from traversal, got %v", err)
	}
	if !containsMatch(matches, "aaa-match.txt") {
		t.Fatalf("match before the failing subtree must still be delivered, got %v", matches)
	}
	if containsMatch(matches, "secret-match.txt") {
		t.Fatalf("entries inside the unreadable subtree must not be reported, got %v", matches)
	}
}

func TestSearchZeroMatchesIsCleanSuccess(t *testing.T) {
	t.Parallel()

	fs := afero.NewMemMapFs()
	files := map[string]string{
		"/apple.txt":  "apple",
		"/banana.md":  "banana",
		"/sub/cherry": "cherry",
	}
	for name, content := range files {
		if err := afero.WriteFile(fs, name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	called := false
	err := Search(context.Background(), fs, "/", "zzz-no-such-term", allowAllChecker{},
		func(path string, _ os.FileInfo) error {
			called = true
			return nil
		})
	if err != nil {
		t.Fatalf("genuine zero-match search must succeed, got %v", err)
	}
	if called {
		t.Fatal("found callback must not run when nothing matches")
	}
}

func TestSearchDeliversMatchesAndAppliesTerms(t *testing.T) {
	t.Parallel()

	fs := afero.NewMemMapFs()
	for name, content := range map[string]string{
		"/Report-Q3.txt": "r",
		"/report-q4.txt": "r",
		"/notes.log":     "n",
	} {
		if err := afero.WriteFile(fs, name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var matches []string
	err := Search(context.Background(), fs, "/", "report", allowAllChecker{},
		func(path string, _ os.FileInfo) error {
			matches = append(matches, path)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 2 {
		t.Fatalf("expected both case-insensitive report matches, got %v", matches)
	}

	// Case-sensitive query only matches the exact spelling.
	matches = nil
	err = Search(context.Background(), fs, "/", "case:sensitive Report", allowAllChecker{},
		func(path string, _ os.FileInfo) error {
			matches = append(matches, path)
			return nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 || matches[0] != "Report-Q3.txt" {
		t.Fatalf("case-sensitive Report search expected only Report-Q3.txt, got %v", matches)
	}
}

func TestSearchContextCancellationStopsWalk(t *testing.T) {
	t.Parallel()

	fs := afero.NewMemMapFs()
	for i := 0; i < 10; i++ {
		name := "/match-" + strings.Repeat("x", i) + ".txt"
		if err := afero.WriteFile(fs, name, []byte("m"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var count int
	err := Search(ctx, fs, "/", "match", allowAllChecker{},
		func(path string, _ os.FileInfo) error {
			count++
			if count == 1 {
				// Mimic the HTTP handler's found closure: the callback reports
				// the cancellation cause after the consumer stops.
				cancel()
				return context.Cause(ctx)
			}
			return nil
		})

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled after cancellation, got %v", err)
	}
	if count > 2 {
		t.Fatalf("walk must stop promptly after cancellation, %d callbacks ran", count)
	}
}

func containsMatch(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}
