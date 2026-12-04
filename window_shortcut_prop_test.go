package main

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"binggantv/internal/browser"
	"binggantv/internal/model"
)

func TestPropCanonicalMenuAccelerator(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xacce1e4a, 0x70905))
	platforms := []string{"darwin", "windows", "linux"}

	cmdAliases := []string{"Cmd", "Command", "Super", "Meta", "Win", "cmd", "COMMAND"}
	ctrlAliases := []string{"Ctrl", "Control", "ctrl", "CONTROL"}
	cmdOrCtrlAliases := []string{"CmdOrCtrl", "CommandOrControl", "cmdorctrl", "COMMANDORCONTROL"}
	altAliases := []string{"Alt", "Option", "AltGr", "alt", "OPTION"}
	shiftAliases := []string{"Shift", "shift", "SHIFT"}
	keyTokens := []string{
		"A", "b", "X", "Y", "Z", "0", "9", "F1", "F12",
		"Plus", "+", "Return", "Enter", "Esc", "Escape",
		"Del", "Delete", "Ins", "Insert", "Spacebar", "Space", "Left", "Right",
	}

	// 1. 300+ random modifier combinations: idempotence + modifier permutation invariance.
	for trial := range 320 {
		goos := platforms[rng.IntN(len(platforms))]
		var mods []string
		if rng.IntN(2) == 0 {
			mods = append(mods, cmdAliases[rng.IntN(len(cmdAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, ctrlAliases[rng.IntN(len(ctrlAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, cmdOrCtrlAliases[rng.IntN(len(cmdOrCtrlAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, altAliases[rng.IntN(len(altAliases))])
		}
		if rng.IntN(2) == 0 {
			mods = append(mods, shiftAliases[rng.IntN(len(shiftAliases))])
		}
		key := keyTokens[rng.IntN(len(keyTokens))]

		// Original order
		raw := strings.Join(append(append([]string(nil), mods...), key), "+")
		if rng.IntN(3) == 0 {
			raw = "  " + raw + "  "
		}
		canon := canonicalMenuAccelerator(raw, goos)
		if canon == "" {
			t.Fatalf("trial %d: canonicalMenuAccelerator(%q, %q) = \"\", want non-empty", trial, raw, goos)
		}
		// Idempotence: f(f(x)) == f(x)
		if again := canonicalMenuAccelerator(canon, goos); again != canon {
			t.Fatalf("trial %d: not idempotent on %q (%s): f=%q f(f)=%q", trial, raw, goos, canon, again)
		}

		// Shuffled modifier order produces identical canonical string.
		perm := append([]string(nil), mods...)
		rng.Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		rawPerm := strings.Join(append(perm, key), "+")
		if gotPerm := canonicalMenuAccelerator(rawPerm, goos); gotPerm != canon {
			t.Fatalf("trial %d: modifier permutation mismatch (%s): %q -> %q vs %q -> %q",
				trial, goos, raw, canon, rawPerm, gotPerm)
		}
	}

	// 2. Idempotence on invalid/malformed inputs too (must return "" and stay "").
	malformed := []string{"", "   ", "++", "Cmd+", "+A", "Bogus+A", "Cmd++A", "Cmd+ +A", "Foo+Bar+X"}
	for _, raw := range malformed {
		for _, goos := range platforms {
			c1 := canonicalMenuAccelerator(raw, goos)
			c2 := canonicalMenuAccelerator(c1, goos)
			if c1 != "" || c2 != "" {
				t.Fatalf("malformed %q (%s): got %q -> %q, want \"\"", raw, goos, c1, c2)
			}
		}
	}

	// 3. Platform semantics:
	//    - ShortcutBinding{Mods: ui.Cmd} (CmdOrCtrl) != ShortcutBinding{Mods: ui.Ctrl} on darwin
	//    - ShortcutBinding{Mods: ui.Cmd} (CmdOrCtrl) == ShortcutBinding{Mods: ui.Ctrl} on windows & linux
	//    - CmdOrCtrl+X == Cmd+X != Ctrl+X on darwin; CmdOrCtrl+X == Ctrl+X on windows & linux.
	shortcutKeys := []ui.Key{
		ui.KeyA, ui.KeyB, ui.KeyF, ui.KeyK, ui.KeyL, ui.KeyM, ui.KeyO,
		ui.KeyP, ui.KeyR, ui.KeyS, ui.KeyT, ui.KeyW, ui.KeyX, ui.KeyY, ui.KeyZ,
	}
	extraMods := []ui.Modifiers{0, ui.Alt, ui.Shift, ui.Alt | ui.Shift}
	for _, k := range shortcutKeys {
		for _, em := range extraMods {
			cmdBind := ShortcutBinding{Mods: ui.Cmd | em, Key: k}
			ctrlBind := ShortcutBinding{Mods: ui.Ctrl | em, Key: k}
			cmdAccel := cmdBind.MenuAccelerator()
			ctrlAccel := ctrlBind.MenuAccelerator()

			// Darwin: Cmd+X != Ctrl+X (only distinct when host ui.Cmd != ui.Ctrl;
			// string-level darwin Cmd vs Ctrl distinction is verified unconditionally below).
			if ui.Cmd != ui.Ctrl {
				darCmd := canonicalMenuAccelerator(cmdAccel, "darwin")
				darCtrl := canonicalMenuAccelerator(ctrlAccel, "darwin")
				if darCmd == "" || darCtrl == "" || darCmd == darCtrl {
					t.Fatalf("darwin collision for %v: Cmd(%q)=%q Ctrl(%q)=%q", k, cmdAccel, darCmd, ctrlAccel, darCtrl)
				}
			}

			// Windows & Linux: Cmd+X (CmdOrCtrl) == Ctrl+X
			for _, nonMac := range []string{"windows", "linux"} {
				cCmd := canonicalMenuAccelerator(cmdAccel, nonMac)
				cCtrl := canonicalMenuAccelerator(ctrlAccel, nonMac)
				if cCmd == "" || cCmd != cCtrl {
					t.Fatalf("%s mismatch for %v: Cmd(%q)=%q != Ctrl(%q)=%q", nonMac, k, cmdAccel, cCmd, ctrlAccel, cCtrl)
				}
			}
		}
	}
	for _, k := range []string{"X", "Y", "L", "Plus", "Return", "Esc"} {
		if canonicalMenuAccelerator("Cmd+"+k, "darwin") == canonicalMenuAccelerator("Ctrl+"+k, "darwin") {
			t.Fatalf("darwin Cmd+%s == Ctrl+%s", k, k)
		}
		if canonicalMenuAccelerator("CmdOrCtrl+"+k, "darwin") != canonicalMenuAccelerator("Cmd+"+k, "darwin") {
			t.Fatalf("darwin CmdOrCtrl+%s != Cmd+%s", k, k)
		}
		for _, nonMac := range []string{"windows", "linux"} {
			if canonicalMenuAccelerator("CmdOrCtrl+"+k, nonMac) != canonicalMenuAccelerator("Ctrl+"+k, nonMac) {
				t.Fatalf("%s CmdOrCtrl+%s != Ctrl+%s", nonMac, k, k)
			}
		}
	}
}

func TestPropWindowsDriveRelativePath(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xd417e7e1, 0x31415926))

	letters := "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	relSegs := []string{"clip.mp4", "movie.mkv", "sub", "dir_1", "a b", "..", "."}
	urlSchemes := []string{"http", "https", "file", "rtsp", "rtmp", "binggantv", "aptv"}

	for trial := range 300 {
		drvChar := letters[rng.IntN(len(letters))]
		upperDrv := strings.ToUpper(string(drvChar)) + ":"
		otherChar := letters[(strings.IndexByte(letters, drvChar)+1)%26]
		otherUpperDrv := strings.ToUpper(string(otherChar)) + ":"

		// Build random relative suffix (possibly empty for bare "X:").
		nSeg := rng.IntN(4)
		parts := make([]string, nSeg)
		for i := range nSeg {
			parts[i] = relSegs[rng.IntN(len(relSegs))]
		}
		sep := `\`
		if rng.IntN(2) == 0 {
			sep = "/"
		}
		rel := strings.Join(parts, sep)
		driveRel := string(drvChar) + ":" + rel

		// 1. isWindowsDriveRelativePath MUST accept X: and X:rel.
		if !isWindowsDriveRelativePath(driveRel) {
			t.Fatalf("trial %d: isWindowsDriveRelativePath(%q) = false, want true", trial, driveRel)
		}

		// 2. Rejects X:\abs, X:/abs, \\unc, //unc, POSIX /abs, URLs, invalid drive prefixes.
		rejects := []string{
			string(drvChar) + `:\` + rel,
			string(drvChar) + ":/" + rel,
			`\\server\share\` + rel,
			"//server/share/" + rel,
			"/" + rel,
			rel,
			"",
			"1:" + rel,
			":" + rel,
			urlSchemes[rng.IntN(len(urlSchemes))] + "://example.test/" + rel,
			"file:///" + upperDrv + "/" + rel,
		}
		for _, rej := range rejects {
			if isWindowsDriveRelativePath(rej) {
				t.Fatalf("trial %d: isWindowsDriveRelativePath(%q) = true, want false", trial, rej)
			}
			if got, ok := resolveWindowsDriveRelativePath(rej, upperDrv+`\work`, nil); ok || got != "" {
				t.Fatalf("trial %d: resolveWindowsDriveRelativePath(%q) = (%q, %v), want (\"\", false)", trial, rej, got, ok)
			}
		}

		// 3. Resolution invariants:
		//    (a) Same-drive workingDir wins over lookupDriveDir.
		sameWD := strings.ToLower(upperDrv) + `\Users\Media\Base`
		lookupCalled := false
		resSame, ok := resolveWindowsDriveRelativePath(driveRel, sameWD, func(d string) string {
			lookupCalled = true
			return d + `\ShouldNotUse`
		})
		if !ok {
			t.Fatalf("trial %d: resolve(%q, sameWD) returned ok=false", trial, driveRel)
		}
		if lookupCalled {
			t.Fatalf("trial %d: lookupDriveDir was called despite same-drive workingDir %q", trial, sameWD)
		}
		if !isWindowsAbsPath(resSame) {
			t.Fatalf("trial %d: resolved path %q is not Windows absolute", trial, resSame)
		}
		if !strings.EqualFold(windowsVolumeName(resSame), upperDrv) {
			t.Fatalf("trial %d: resolved volume %q != %q", trial, windowsVolumeName(resSame), upperDrv)
		}
		if isWindowsDriveRelativePath(resSame) {
			t.Fatalf("trial %d: resolved path %q is still drive-relative!", trial, resSame)
		}
		if again, ok2 := resolveWindowsDriveRelativePath(resSame, sameWD, nil); ok2 || again != "" {
			t.Fatalf("trial %d: re-resolving %q returned (%q, %v), want (\"\", false)", trial, resSame, again, ok2)
		}

		//    (b) Different-drive workingDir delegates to lookupDriveDir(upperDrv).
		diffWD := otherUpperDrv + `\Other`
		gotLookupDrive := ""
		resLookup, ok := resolveWindowsDriveRelativePath(driveRel, diffWD, func(d string) string {
			gotLookupDrive = d
			return d + `\PerDriveDir`
		})
		if !ok || gotLookupDrive != upperDrv || !isWindowsAbsPath(resLookup) {
			t.Fatalf("trial %d: lookup resolution failed: ok=%v drive=%q res=%q", trial, ok, gotLookupDrive, resLookup)
		}
		if !strings.EqualFold(windowsVolumeName(resLookup), upperDrv) {
			t.Fatalf("trial %d: lookup resolved volume %q != %q", trial, windowsVolumeName(resLookup), upperDrv)
		}

		//    (c) Mismatched-drive or empty lookup falls back to DRIVE:\ root.
		resFallback, ok := resolveWindowsDriveRelativePath(driveRel, diffWD, func(d string) string {
			if trial%2 == 0 {
				return ""
			}
			return otherUpperDrv + `\WrongDrive`
		})
		if !ok || !isWindowsAbsPath(resFallback) || !strings.HasPrefix(strings.ToUpper(resFallback), upperDrv+`\`) {
			t.Fatalf("trial %d: fallback resolution failed: ok=%v res=%q", trial, ok, resFallback)
		}
	}
}

func TestPropBrowserCookieRFC6265bis(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x6265c00c, 0x1e575e7))

	// 1. browserCookiePathMatches RFC 6265 §5.1.4 invariants (300+ random paths).
	pathSegs := []string{"video", "live", "hls", "v1", "a", "sub-dir", "stream_2"}
	randPath := func() string {
		n := rng.IntN(5)
		if n == 0 {
			return "/"
		}
		parts := make([]string, n)
		for i := range n {
			parts[i] = pathSegs[rng.IntN(len(pathSegs))]
		}
		p := "/" + strings.Join(parts, "/")
		if rng.IntN(3) == 0 {
			p += "/"
		}
		return p
	}

	for trial := range 300 {
		p := randPath()
		// Reflexivity
		if !browserCookiePathMatches(p, p) {
			t.Fatalf("trial %d: reflexivity failed for %q", trial, p)
		}
		// Root matches every /-rooted path (and "")
		if !browserCookiePathMatches("/", p) || !browserCookiePathMatches("", p) || !browserCookiePathMatches("/", "") {
			t.Fatalf("trial %d: root failed to match %q", trial, p)
		}
		base := strings.TrimRight(p, "/")
		if base != "" {
			// Child segment MUST match both "/base" and "/base/"
			child := base + "/seg.ts"
			if !browserCookiePathMatches(base, child) || !browserCookiePathMatches(base+"/", child) {
				t.Fatalf("trial %d: %q failed to match child %q", trial, base, child)
			}
			// Sibling prefix sharing name without '/' boundary MUST NOT match
			sibling := base + "extra"
			if browserCookiePathMatches(base, sibling) {
				t.Fatalf("trial %d: %q falsely matched sibling %q", trial, base, sibling)
			}
			// Percent-encoded slash inside segment MUST NOT act as directory boundary
			escapedChild := base + "%2Fseg.ts"
			if browserCookiePathMatches(base, escapedChild) {
				t.Fatalf("trial %d: %q falsely matched escaped-slash path %q", trial, base, escapedChild)
			}
		}
	}

	// 2. __Secure- and __Host- prefix invariants across 200 random cookie attribute combinations.
	securePrefixes := []string{"__Secure-", "__secure-", "__SECURE-"}
	hostPrefixes := []string{"__Host-", "__host-", "__HOST-"}
	sameSiteModes := []http.SameSite{
		http.SameSiteDefaultMode,
		http.SameSiteLaxMode,
		http.SameSiteStrictMode,
		http.SameSiteNoneMode,
	}
	httpsURL, _ := url.Parse("https://media.site-a.example/video/live.m3u8")
	httpURL, _ := url.Parse("http://media.site-a.example/video/live.m3u8")
	sameCtx := browserCookieContextFromURLs("https://watch.site-a.example")

	for trial := range 200 {
		useHTTPS := rng.IntN(2) == 0
		reqURL := httpURL
		ctx := browserCookieContextFromURLs("http://watch.site-a.example")
		if useHTTPS {
			reqURL = httpsURL
			ctx = sameCtx
		}
		isSecure := rng.IntN(2) == 0
		ss := sameSiteModes[rng.IntN(len(sameSiteModes))]
		domains := []string{"", "media.site-a.example", "site-a.example"}
		paths := []string{"/", "", "/video", "/video/"}
		dom := domains[rng.IntN(len(domains))]
		pth := paths[rng.IntN(len(paths))]

		// Test __Secure- prefix
		secName := securePrefixes[rng.IntN(len(securePrefixes))] + fmt.Sprintf("tok%d", trial)
		jarSec := newBrowserPlaybackCookieJarWithContext(nil, ctx)
		jarSec.SetCookies(reqURL, []*http.Cookie{{
			Name:     secName,
			Value:    "v1",
			Domain:   dom,
			Path:     pth,
			Secure:   isSecure,
			SameSite: ss,
		}})
		wantSecStored := useHTTPS && isSecure && !(ss == http.SameSiteNoneMode && !isSecure)
		gotSecStored := !jarSec.isEmpty()
		if gotSecStored != wantSecStored {
			t.Fatalf("trial %d __Secure- stored=%v want=%v (https=%v secure=%v ss=%v dom=%q path=%q)",
				trial, gotSecStored, wantSecStored, useHTTPS, isSecure, ss, dom, pth)
		}

		// Test __Host- prefix
		hostName := hostPrefixes[rng.IntN(len(hostPrefixes))] + fmt.Sprintf("tok%d", trial)
		jarHost := newBrowserPlaybackCookieJarWithContext(nil, ctx)
		jarHost.SetCookies(reqURL, []*http.Cookie{{
			Name:     hostName,
			Value:    "v1",
			Domain:   dom,
			Path:     pth,
			Secure:   isSecure,
			SameSite: ss,
		}})
		wantHostStored := useHTTPS && isSecure && dom == "" && pth == "/"
		gotHostStored := !jarHost.isEmpty()
		if gotHostStored != wantHostStored {
			t.Fatalf("trial %d __Host- stored=%v want=%v (https=%v secure=%v ss=%v dom=%q path=%q)",
				trial, gotHostStored, wantHostStored, useHTTPS, isSecure, ss, dom, pth)
		}
	}

	// 3. browserPlaybackCookieJar SameSite + opaque ancestor enforcement (200 random scenarios across both store modes).
	origDarwinMode := browserCookieStoreTreatsUnsetSameSiteAsNone
	t.Cleanup(func() { browserCookieStoreTreatsUnsetSameSiteAsNone = origDarwinMode })

	for trial := range 200 {
		darwinMode := trial%8 >= 4
		browserCookieStoreTreatsUnsetSameSiteAsNone = darwinMode

		seedCookies := []mygo.Cookie{
			{Name: "c_strict", Value: "1", Domain: "media.site-a.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteStrict},
			{Name: "c_lax", Value: "1", Domain: "media.site-a.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteLax},
			{Name: "c_default", Value: "1", Domain: "media.site-a.example", Path: "/", Secure: true, SameSite: ""},
			{Name: "c_none_sec", Value: "1", Domain: "media.site-a.example", Path: "/", Secure: true, SameSite: mygo.CookieSameSiteNone},
			{Name: "c_none_insec", Value: "1", Domain: "media.site-a.example", Path: "/", Secure: false, SameSite: mygo.CookieSameSiteNone},
		}

		var ctx browserCookieContext
		var isFirstParty bool
		switch trial % 4 {
		case 0: // Same-site HTTPS context
			ctx = browserCookieContextFromURLs("https://watch.site-a.example")
			isFirstParty = true
		case 1: // Cross-site context
			ctx = browserCookieContextFromURLs("https://watch.site-b.example")
			isFirstParty = false
		case 2: // Cross-scheme context (http page -> https media on SAME site)
			ctx = browserCookieContextFromURLs("http://watch.site-a.example")
			isFirstParty = false
		case 3: // Opaque ancestor via browser.ParseSniffedJSON (A -> B -> A)
			raw := `[{"url":"https://media.site-a.example/video/live.m3u8","frame":"f2","frameOrigin":"https://watch.site-a.example","frameAncestors":["https://embed.site-b.example"]}]`
			streams := browser.ParseSniffedJSON(raw, "https://watch.site-a.example/p", "", "")
			if len(streams) != 1 {
				t.Fatalf("trial %d: ParseSniffedJSON returned %d streams", trial, len(streams))
			}
			ctx = browserHandoffCookieContext(streams[0], "https://watch.site-a.example/p", model.Channel{model.KeyURL: httpsURL.String()})
			if !ctx.opaque {
				t.Fatalf("trial %d: expected opaque browserCookieContext for A->B->A", trial)
			}
			isFirstParty = false
		}

		jar := newBrowserPlaybackCookieJarWithContext(seedCookies, ctx)
		sent := jar.Cookies(httpsURL)
		sentNames := make(map[string]bool, len(sent))
		for _, c := range sent {
			sentNames[c.Name] = true
		}

		// Strict, Lax, and Default are sent IFF first-party same-site (non-opaque).
		for _, name := range []string{"c_strict", "c_lax", "c_default"} {
			if sentNames[name] != isFirstParty {
				t.Fatalf("trial %d (darwin=%v case=%d): cookie %s sent=%v, want %v", trial, darwinMode, trial%4, name, sentNames[name], isFirstParty)
			}
		}

		if !darwinMode {
			// Non-darwin store distinguishes SameSite=None: insecure SameSite=None is rejected at import;
			// SameSite=None; Secure on HTTPS is sent both same-site and cross-site/opaque.
			if sentNames["c_none_insec"] {
				t.Fatalf("trial %d (non-darwin): SameSite=None without Secure was sent", trial)
			}
			if !sentNames["c_none_sec"] {
				t.Fatalf("trial %d (non-darwin): SameSite=None; Secure on HTTPS was withheld", trial)
			}
		} else {
			// Darwin store fails closed to SameSiteDefaultMode for imported "none" cookies so
			// omitted-SameSite cookies are NEVER promoted to cross-site or opaque contexts.
			if !isFirstParty && len(sent) != 0 {
				t.Fatalf("trial %d (darwin case=%d): cross-site/opaque sent imported cookies %+v, want none", trial, trial%4, sent)
			}
			if isFirstParty && !sentNames["c_none_sec"] {
				t.Fatalf("trial %d (darwin): same-site HTTPS withheld c_none_sec", trial)
			}
		}

		// SetCookies ALWAYS rejects SameSite=None without Secure on every platform.
		jar.SetCookies(httpsURL, []*http.Cookie{
			{Name: "resp_none_insec", Value: "bad", Path: "/", Secure: false, SameSite: http.SameSiteNoneMode},
		})
		jar.mu.Lock()
		for _, c := range jar.cookies {
			if c.Name == "resp_none_insec" {
				jar.mu.Unlock()
				t.Fatalf("trial %d: SetCookies stored SameSite=None without Secure", trial)
			}
		}
		jar.mu.Unlock()

		// Cross-site / opaque SetCookies MUST NOT overwrite or expire existing Strict/Lax/Default cookies!
		if !isFirstParty {
			jar.SetCookies(httpsURL, []*http.Cookie{
				{Name: "c_strict", Value: "evil", Path: "/", Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: -1},
				{Name: "c_lax", Value: "evil", Path: "/", Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: -1},
				{Name: "c_new_lax", Value: "evil", Path: "/", Secure: true, SameSite: http.SameSiteLaxMode, Expires: time.Now().Add(time.Hour)},
			})
			// Flip context temporarily only via direct inspection: c_strict and c_lax must still be intact with value "1", and c_new_lax absent.
			jar.mu.Lock()
			foundStrict, foundLax, foundNew := false, false, false
			for _, c := range jar.cookies {
				switch c.Name {
				case "c_strict":
					foundStrict = c.Value == "1"
				case "c_lax":
					foundLax = c.Value == "1"
				case "c_new_lax":
					foundNew = true
				}
			}
			jar.mu.Unlock()
			if !foundStrict || !foundLax || foundNew {
				t.Fatalf("trial %d (case=%d): cross-site/opaque SetCookies mutated Lax/Strict cookies (strict=%v lax=%v new=%v)",
					trial, trial%4, foundStrict, foundLax, foundNew)
			}
		}

		// Insecure HTTP response MUST NOT overwrite or delete an existing Secure cookie.
		if isFirstParty {
			httpSameCtxJar := newBrowserPlaybackCookieJarWithContext(
				[]mygo.Cookie{{Name: "sec_guard", Value: "orig", Domain: "media.site-a.example", Path: "/video", Secure: true, SameSite: mygo.CookieSameSiteLax}},
				browserCookieContextFromURLs("http://watch.site-a.example"),
			)
			httpSameCtxJar.SetCookies(httpURL, []*http.Cookie{
				{Name: "sec_guard", Value: "hijacked", Path: "/video", Secure: false, SameSite: http.SameSiteLaxMode},
				{Name: "sec_guard", Value: "", Path: "/video", Secure: false, SameSite: http.SameSiteLaxMode, MaxAge: -1},
			})
			httpSameCtxJar.mu.Lock()
			intact := len(httpSameCtxJar.cookies) == 1 && httpSameCtxJar.cookies[0].Value == "orig" && httpSameCtxJar.cookies[0].Secure
			httpSameCtxJar.mu.Unlock()
			if !intact {
				t.Fatalf("trial %d: non-HTTPS SetCookies overwrote/deleted existing Secure cookie", trial)
			}
		}
	}
}
