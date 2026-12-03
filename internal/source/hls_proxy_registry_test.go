package source

import (
	"fmt"
	"strings"
	"testing"
)

func TestHLSRegistryKeepsVideoAndAudioPlaylistWindows(t *testing.T) {
	var registry HLSProxyTargets
	root := registry.RegisterRoot("https://media.example/master.m3u8", HLSVariables{})
	tokens := make(map[string]string)
	for _, rendition := range []string{"video", "audio"} {
		batch := registry.NewBatch()
		for i := range 2500 {
			url := fmt.Sprintf("https://media.example/%s/%d.ts", rendition, i)
			token, err := batch.Register(url, HLSVariables{})
			if err != nil {
				t.Fatal(err)
			}
			tokens[token] = url
		}
		if err := batch.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for token, want := range tokens {
		if got, _, ok := registry.Lookup(token); !ok || got != want {
			t.Fatalf("Lookup(%s) = %q, %t, want %q", token, got, ok, want)
		}
	}
	if _, _, ok := registry.Lookup(root); !ok {
		t.Fatal("root evicted")
	}
}

func TestHLSRegistryInterleavedCommitsKeepOneNodePerToken(t *testing.T) {
	var registry HLSProxyTargets
	const upstream = "https://media.example/segment.ts"
	older := registry.Register("https://media.example/expired.ts", HLSVariables{})
	publish := func(batch *HLSProxyBatch) {
		t.Helper()
		if err := batch.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	stage := func() (*HLSProxyBatch, string) {
		t.Helper()
		batch := registry.NewBatch()
		token, err := batch.Register(upstream, HLSVariables{})
		if err != nil {
			t.Fatal(err)
		}
		return batch, token
	}

	first, firstToken := stage()
	second, secondToken := stage()
	aborted, abortedToken := stage()
	if firstToken != secondToken || firstToken != abortedToken {
		t.Fatal("overlapping batches did not stage the same capability")
	}
	aborted.Abort()
	if _, _, ok := registry.Lookup(firstToken); ok {
		t.Fatal("aborting one batch published the pending capability")
	}
	publish(first)
	reuse, reuseToken := stage()
	if reuseToken != firstToken {
		t.Fatal("third batch must see first batch's published token")
	}
	publish(second)
	publish(reuse)
	if registry.recent.Len() != len(registry.targets) {
		t.Errorf("registry has %d LRU nodes for %d tokens", registry.recent.Len(), len(registry.targets))
	}
	// Evict the older target while keeping the shared capability.
	padding := strings.Repeat("z", maxHLSProxyRegistryBytes-2*len(upstream)+1)
	filler := registry.Register(padding, HLSVariables{})
	if _, _, ok := registry.Lookup(older); ok {
		t.Fatal("older target was not evicted")
	}
	if got, _, ok := registry.Lookup(firstToken); !ok || got != upstream {
		t.Fatalf("recent capability was evicted: %q, %t", got, ok)
	}
	if got := registry.Register(upstream, HLSVariables{}); got != firstToken {
		t.Fatalf("registering the recent target returned a different capability: %s", got)
	}
	if _, _, ok := registry.Lookup(filler); !ok || registry.totalBytes != len(upstream)+len(padding) {
		t.Fatalf("registry bytes = %d, filler present = %t", registry.totalBytes, ok)
	}
}

func TestHLSRegistryConcurrentIdenticalReloadsShareCapabilities(t *testing.T) {
	const segments = 4500
	var registry HLSProxyTargets
	root := registry.RegisterRoot("https://media.example/live.m3u8", HLSVariables{})
	type stagedReload struct {
		batch  *HLSProxyBatch
		tokens []string
		err    error
	}
	reloads := make(chan stagedReload, 2)
	for range 2 {
		go func() {
			reload := stagedReload{batch: registry.NewBatch(), tokens: make([]string, segments)}
			reload.batch.owner = root
			for i := range reload.tokens {
				url := fmt.Sprintf("https://media.example/live/%d.ts", i)
				reload.tokens[i], reload.err = reload.batch.registerReference(url, HLSVariables{}, hlsResourceSegment, hlsReferenceFullSegment)
				if reload.err != nil {
					break
				}
			}
			reloads <- reload
		}()
	}
	first, second := <-reloads, <-reloads
	for _, reload := range []stagedReload{first, second} {
		defer reload.batch.Abort()
		if reload.err != nil {
			t.Fatal(reload.err)
		}
		if err := reload.batch.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	for i, token := range first.tokens {
		if _, _, ok := registry.Lookup(token); !ok {
			t.Fatalf("segment %d from the first reload was evicted", i)
		}
		if token != second.tokens[i] {
			t.Fatalf("segment %d received two capabilities", i)
		}
	}
}
