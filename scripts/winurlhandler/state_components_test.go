package winurlhandler

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestStateDirectoryComponentsAreAppOwned pins the component-by-component walk
// contract on every host: each app-owned directory is a single path element
// below the trusted base, ordered parent before child, so the Windows backend
// can open and validate each one without following a reparse point.
func TestStateDirectoryComponentsAreAppOwned(t *testing.T) {
	components := stateDirectoryComponents()
	want := []string{"BingganTV", "urlscheme-state"}
	if len(components) != len(want) {
		t.Fatalf("stateDirectoryComponents() = %q, want %q", components, want)
	}
	for i, component := range components {
		if component != want[i] {
			t.Errorf("component %d = %q, want %q", i, component, want[i])
		}
		if component == "" || component == "." || component == ".." ||
			strings.ContainsAny(component, `/\`) {
			t.Errorf("component %q must be a single directory name", component)
		}
	}
	base := t.TempDir()
	if got, wantPath := stateDirectoryPath(base), filepath.Join(base, "BingganTV", "urlscheme-state"); got != wantPath {
		t.Errorf("stateDirectoryPath(%q) = %q, want %q", base, got, wantPath)
	}
}

// TestWalkStateDirectoryComponentsVisitsParentsFirst proves the walk reaches
// BingganTV before urlscheme-state, the order the Windows backend needs to
// validate each level before creating anything below it.
func TestWalkStateDirectoryComponentsVisitsParentsFirst(t *testing.T) {
	base := t.TempDir()
	var visited []string
	dir, err := walkStateDirectoryComponents(base, func(path string) error {
		visited = append(visited, path)
		return nil
	})
	if err != nil {
		t.Fatalf("walkStateDirectoryComponents: %v", err)
	}
	want := []string{
		filepath.Join(base, "BingganTV"),
		filepath.Join(base, "BingganTV", "urlscheme-state"),
	}
	if len(visited) != len(want) {
		t.Fatalf("visited %q, want %q", visited, want)
	}
	for i := range want {
		if visited[i] != want[i] {
			t.Errorf("visit %d = %q, want %q", i, visited[i], want[i])
		}
	}
	if dir != want[len(want)-1] {
		t.Errorf("walk returned %q, want %q", dir, want[len(want)-1])
	}
}

// TestWalkStateDirectoryComponentsStopsAtRefusedParent models a junction at
// BingganTV: the walk must stop there and never touch urlscheme-state, so the
// Windows backend cannot follow the junction into its target.
func TestWalkStateDirectoryComponentsStopsAtRefusedParent(t *testing.T) {
	base := t.TempDir()
	refused := errors.New("refusing to use state directory: it is a reparse point")
	var visited []string
	_, err := walkStateDirectoryComponents(base, func(path string) error {
		visited = append(visited, filepath.Base(path))
		if filepath.Base(path) == "BingganTV" {
			return refused
		}
		return nil
	})
	if !errors.Is(err, refused) {
		t.Fatalf("walk error = %v, want the refusal", err)
	}
	if len(visited) != 1 || visited[0] != "BingganTV" {
		t.Errorf("the walk continued into %q after BingganTV was refused", visited)
	}
}
