package model

import (
	"crypto/sha1"
	"encoding/hex"
	"strings"
	"testing"
)

func TestHeaderScopedChannelKeyKeepsLegacyHashInput(t *testing.T) {
	token := strings.Repeat("value", 64)
	ch := Channel{
		KeyName:          " News ",
		KeyURL:           "https://tv.example/news",
		KeyHTTPHeader:    "X-Token: " + token + "\r\nCookie:",
		KeyHTTPUserAgent: "Guide Agent",
		KeyChannelKey:    "pre-header-key",
	}
	sum := sha1.Sum([]byte("news\x00https://tv.example/news\x00hdr:cookie: \nuser-agent: Guide Agent\nx-token: " + token))
	want := hex.EncodeToString(sum[:8])
	ch.EnsureKey()
	if got := ch[KeyChannelKey]; got != want {
		t.Fatalf("stored channel key = %q, want %q", got, want)
	}
	ch[KeyHTTPHeader] = "cookie:\rx-token: " + token
	if got := ch.Key(); got != want {
		t.Fatalf("reordered header key = %q, want %q", got, want)
	}
}

func TestNormalizeDefaultsKeepsSharedChannelMapsUntouched(t *testing.T) {
	raw := Channel{KeyName: "News", KeyURL: "https://example.com/news"}
	reserved := raw.EntryIdentitySeed()
	withID := raw.Clone()
	withID[KeyEntryID] = reserved

	cfg := Config{Channels: []Channel{raw, raw, withID}}
	cfg.NormalizeDefaults()

	if raw[KeyChannelKey] != "" || raw[KeyEntryID] != "" || withID[KeyChannelKey] != "" {
		t.Fatalf("normalization modified the input maps: %v, %v", raw, withID)
	}
	for i, id := range []string{reserved + "#1", reserved + "#2", reserved} {
		ch := cfg.Channels[i]
		if ch[KeyEntryID] != id || ch[KeyChannelKey] != raw.Key() {
			t.Fatalf("channel %d has key %q and entry ID %q", i, ch[KeyChannelKey], ch[KeyEntryID])
		}
	}
}

func TestDuplicateProviderVODEntryIDsKeepTheirNamespace(t *testing.T) {
	for _, tc := range []struct {
		seed string
		vod  Channel
	}{
		{"xvod:42", Channel{KeyMediaMode: "vod", KeyMediaID: "xtream-vod:https://tv.example:443/panel#abcdef:42", KeyStreamID: "42"}},
		{"svod:42", Channel{KeyMediaMode: "vod", KeyStalkerMediaType: "vod", KeyStreamID: "42"}},
	} {
		t.Run(tc.seed, func(t *testing.T) {
			checkIDs := func(channels []Channel) {
				t.Helper()
				for i, want := range []string{"sid:42", tc.seed, tc.seed + "#1"} {
					if got := channels[i].EntryID(); got != want {
						t.Errorf("channel %d EntryID = %q, want %q", i, got, want)
					}
				}
			}
			live := Channel{KeyMediaMode: "live", KeyStreamID: "42"}
			channels := []Channel{live.Clone(), tc.vod.Clone(), tc.vod.Clone()}
			AssignPlaylistEntryIDs(channels)
			checkIDs(channels)

			// A stored catalog can already contain the same explicit VOD ID twice.
			storedVOD := tc.vod.Clone()
			storedVOD[KeyEntryID] = tc.seed
			cfg := Config{Channels: []Channel{live, storedVOD, storedVOD}}
			cfg.NormalizeDefaults()
			checkIDs(cfg.Channels)
		})
	}
}

func TestReconcileProviderIDsAcrossMergeMembers(t *testing.T) {
	channel := func(sourceID, entryID string) Channel {
		return Channel{KeyStreamID: "42", KeyMergeSourceID: sourceID, KeyEntryID: entryID}
	}
	prev := []Channel{channel("sports", "first"), channel("news", "second")}
	next := []Channel{channel("news", ""), channel("sports", "")}
	ReconcileRefreshedEntryIDs(prev, next)
	if next[0].EntryID() != "second" || next[1].EntryID() != "first" {
		t.Errorf("provider ID reused by independent members lost its entry IDs: %v", next)
	}
	next = []Channel{channel("weather", "")}
	ReconcileRefreshedEntryIDs(prev[:1], next)
	if next[0].EntryID() == "first" {
		t.Error("different member inherited the removed channel's entry ID")
	}
	next = []Channel{channel("sports", "")}
	ReconcileRefreshedEntryIDs([]Channel{channel("", "legacy")}, next)
	if next[0].EntryID() != "legacy" {
		t.Error("unambiguous pre-membership snapshot lost its entry ID")
	}
}

func TestReconcileAmbiguousEntryIDs(t *testing.T) {
	a := Channel{KeyStreamID: "1", KeyEntryID: "legacy"}
	b := Channel{KeyStreamID: "2", KeyEntryID: "legacy"}
	for _, tc := range []struct {
		name       string
		prev, next []Channel
	}{
		{"duplicate legacy IDs", []Channel{a, b}, []Channel{a.Clone(), b.Clone()}},
		{"shared incoming map", nil, []Channel{a, a}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ReconcileRefreshedEntryIDs(tc.prev, tc.next)
			one, two := tc.next[0].EntryID(), tc.next[1].EntryID()
			if one == "legacy" || two == "legacy" || one == two {
				t.Fatalf("ambiguous IDs after reconciliation = %q, %q", one, two)
			}
		})
	}
}

func TestNormalizeDefaultsDetachesSharedChannelSlice(t *testing.T) {
	original := Config{Channels: []Channel{{KeyName: "News", KeyURL: "https://example.com/news"}}}
	working := original
	working.NormalizeDefaults()
	if working.Channels[0][KeyEntryID] == "" || original.Channels[0][KeyEntryID] != "" {
		t.Fatal("normalizing a copy published its entry ID into the original configuration")
	}
}
