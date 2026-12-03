package main

// Wave-5 Lane W5-15 Codex Review #1, P3 #5 and Review #2, P3 #4: bound the
// ephemeral browser handoff cookie jar to the channel identity it was
// registered for and the playback session it was claimed by. The jar helpers
// themselves live in browser_window.go; these wrappers own the player-side
// binding so a distinct channel that happens to share the exact same stream URL
// can never inherit another channel's jar.

import (
	"strings"

	"binggantv/internal/model"
)

// browserHandoffChannelIdentity identifies a channel by its own key and entry
// identity rather than by stream URL alone. Two distinct channel keys can share
// one stream URL, so the URL-scoped jar key cannot tell them apart.
func browserHandoffChannelIdentity(ch model.Channel) string {
	if ch == nil {
		return ""
	}
	return strings.Join([]string{
		ch.EntryID(),
		ch.Key(),
		strings.TrimSpace(ch[model.KeyGroupTitle]),
		ch.URL(),
		strings.TrimSpace(ch[model.KeyFusionAudio]),
	}, "\x00")
}

// registerBrowserHandoffCookies stores a fresh handoff jar together with the
// identity of the channel it was captured for. The registration identity is
// what lets the first open prove it is the handoff's own playback: a distinct
// channel that shares the stream URL (and fusion audio URL) must not claim the
// jar before the registered channel's open runs.
func (a *app) registerBrowserHandoffCookies(ch model.Channel, jar *browserPlaybackCookieJar) {
	ex := a.playerExtra()
	ex.browserCookies, ex.browserCookieKey = jar, browserHandoffChannelKey(ch)
	ex.browserCookieRegJar = jar
	ex.browserCookieRegIdentity = browserHandoffChannelIdentity(ch)
}

// bindPendingBrowserHandoffCookies captures the channel identity of the open
// that immediately follows a legacy jar registration. browser_window.go's
// handoff registers the jar and then opens its channel synchronously on the UI
// thread, so the first open after a fresh registration is the handoff's own
// playback. Recording its identity here lets claimBrowserHandoffCookiesForOpen
// reject a distinct channel that shares the stream URL but opens first in a
// test or a deferred flow.
func (a *app) bindPendingBrowserHandoffCookies(ch model.Channel) {
	ex := a.playerExtra()
	jar := ex.browserCookies
	if jar == nil || ex.browserCookieSeen == jar || ex.browserCookieRegJar == jar {
		return
	}
	if ex.browserCookieKey == "" || ex.browserCookieKey != browserHandoffChannelKey(ch) {
		return
	}
	ex.browserCookieRegJar = jar
	ex.browserCookieRegIdentity = browserHandoffChannelIdentity(ch)
}

// claimBrowserHandoffCookiesForOpen rebinds the ephemeral browser handoff jar
// to exactly the open that is about to start. The handoff registers a freshly
// built jar immediately before it opens its channel; every other open (a
// channel-list pick, quick play, a split-slot open) runs with the jar already
// claimed by the previous playback and therefore drops it, even when the new
// channel shares the exact same stream URL.
func (a *app) claimBrowserHandoffCookiesForOpen(ch model.Channel) {
	ex := a.playerExtra()
	jar, key := ex.browserCookies, ex.browserCookieKey
	if jar == nil {
		return
	}
	if ex.browserCookieRegJar != jar {
		// The registration identity only describes the jar it was captured
		// with; a jar registered through the legacy path has none.
		ex.browserCookieRegJar = nil
		ex.browserCookieRegIdentity = ""
	}
	if ex.browserCookieSeen == jar || key == "" || key != browserHandoffChannelKey(ch) {
		// Already claimed by the playback session that registered it, or the
		// open targets a different stream than the handoff captured.
		a.dropBrowserHandoffCookiesForChannelChange()
		return
	}
	identity := browserHandoffChannelIdentity(ch)
	if ex.browserCookieRegIdentity != "" && ex.browserCookieRegIdentity != identity {
		// The jar was registered for a distinct channel that happens to share
		// this stream key: this open must not claim it.
		a.dropBrowserHandoffCookiesForChannelChange()
		return
	}
	// A freshly registered jar binds to this open's own channel identity and
	// playback session; a later open cannot claim it again.
	ex.browserCookieSeen = jar
	ex.browserCookieIdentity = identity
}

// dropBrowserHandoffCookiesForChannelChange clears the jar on any playback
// channel change and forgets the identity it was bound to.
func (a *app) dropBrowserHandoffCookiesForChannelChange() {
	a.clearBrowserHandoffCookies()
	ex := a.playerExtra()
	ex.browserCookieIdentity = ""
	ex.browserCookieRegJar = nil
	ex.browserCookieRegIdentity = ""
}
