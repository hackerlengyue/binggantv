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
	// Evict the older alias with the byte budget. The alias held by the
	// newest response, its reverse lookup and the byte accounting all survive.
	padding := strings.Repeat("z", maxHLSProxyRegistryBytes-2*len(upstream)+1)
	filler := registry.Register(padding, HLSVariables{})
	if _, _, ok := registry.Lookup(secondToken); ok {
		t.Fatal("older alias was not evicted")
	}
	if got, _, ok := registry.Lookup(firstToken); !ok || got != upstream {
		t.Fatalf("recent capability was evicted: %q, %t", got, ok)
	}
	if got := registry.Register(upstream, HLSVariables{}); got != firstToken {
		t.Fatalf("eviction removed the reverse lookup for the recent capability: %s", got)
	}
	if _, _, ok := registry.Lookup(filler); !ok || registry.totalBytes != len(upstream)+len(padding) {
		t.Fatalf("registry bytes = %d, filler present = %t", registry.totalBytes, ok)
	}
}
