package main

import (
	"context"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/egoist/mygo"

	"binggantv/internal/i18n"
	"binggantv/internal/model"
)

const (
	desktopAppName      = "饼干TV"
	desktopAppVersion   = "0.1.10"
	desktopAppCopyright = "© binggantv"
)

// Injectable native OS hooks for headless unit tests; nil in production.
var (
	nativeSetThemeSource        func(mygo.ThemeSource)
	nativeSetLanguages          func([]string)
	nativeSetLocale             func(string)
	nativeAppLocale             func() string
	nativeIsURLSchemeRegistered func(string) bool
	nativeRegisterURLScheme     func(string) error
	nativeSyncFileAssociations  func()
	windowsSyncFileAssociations func()
	windowsRecordURLSchemeOwner func(string)
	nativeSetDockMenu           func(*mygo.Menu)
	nativeSetJumpListTasks      func([]mygo.JumpListTask)
	nativeAddRecentDocument     func(string)
	nativeShowAboutPanel        func(mygo.AboutPanelOptions)
	windowProgressApplier       func(*mygo.Window, mygo.ProgressBar)

	// appWideProgressPlatform reports whether OS progress bars belong to the
	// application icon (macOS Dock, Linux launcher) rather than per-window
	// taskbar buttons (Windows). Overridable in tests.
	appWideProgressPlatform = func() bool {
		return runtime.GOOS == "darwin" || runtime.GOOS == "linux"
	}

	// urlSchemeAutoRegisterOS reports whether startup should ensure URL scheme
	// registrations for portable/dev launches (Windows HKCU). Overridable in tests.
	urlSchemeAutoRegisterOS = func() bool {
		return runtime.GOOS == "windows"
	}

	droppedPlaylistImporter func(a *app, path string, winGen uint64)
	droppedLocalVideoOpener func(a *app, ch model.Channel, playlist []model.Channel, idx int)
	droppedSubtitleLoader   func(a *app, path string, reqID uint64)
	droppedMainWindowOpener func(m *windowManager)
)

var desktopURLSchemes = []string{"aptv", "binggantv", "kankan"}

var desktopFileAssociationExts = []string{
	"m3u", "m3u8", "txt",
	"mp4", "m4v", "mkv", "mov", "ts", "flv", "webm", "avi",
}

type appProgressEntry struct {
	token uint64
	fn    func(windowScope, float64, mygo.ProgressState)
}

var (
	appProgressMu       sync.RWMutex
	appProgressNextTok  uint64
	appProgressHandlers = map[*app]appProgressEntry{}

	desktopReadyMu       sync.Mutex
	pendingAppearanceApp = map[*app]bool{}
	pendingLanguagesApp  = map[*app]bool{}
	pendingLocaleApp     = map[*app]bool{}
	pendingDockMgr       = map[*windowManager]bool{}
	pendingJumpListMgr   = map[*windowManager]bool{}
)

// themeSourceForAppearance maps the persisted Chinese appearance preference to
// MyGo's native ThemeSource.
func themeSourceForAppearance(appearance string) mygo.ThemeSource {
	switch strings.TrimSpace(appearance) {
	case "浅色":
		return mygo.ThemeLight
	case "深色":
		return mygo.ThemeDark
	default:
		return mygo.ThemeSystem
	}
}

func (a *app) reapplyThemeChrome() {
	if a == nil {
		return
	}
	if v, ok := windowManagers.Load(a); ok {
		if m, _ := v.(*windowManager); m != nil {
			m.applyThemeChrome()
		}
	}
}

// applyNativeAppearance synchronizes the app's appearance setting with MyGo's
// native OS theme source. In headless tests without an injected hook it is a
// no-op so unit tests never mutate OS theme state.
func (a *app) applyNativeAppearance() {
	if a == nil {
		return
	}
	src := themeSourceForAppearance(a.settings.appearance)
	if nativeSetThemeSource != nil {
		nativeSetThemeSource(src)
		a.reapplyThemeChrome()
		return
	}
	if mygo.App.IsReady() {
		mygo.Theme.SetSource(src)
		a.reapplyThemeChrome()
		return
	}
	if !a.isLiveUI() {
		return
	}
	desktopReadyMu.Lock()
	if pendingAppearanceApp[a] {
		desktopReadyMu.Unlock()
		return
	}
	pendingAppearanceApp[a] = true
	desktopReadyMu.Unlock()

	mygo.App.WhenReady(func() {
		desktopReadyMu.Lock()
		delete(pendingAppearanceApp, a)
		desktopReadyMu.Unlock()
		mygo.Theme.SetSource(themeSourceForAppearance(a.settings.appearance))
		a.reapplyThemeChrome()
	})
}

// clampProgress01 clamps a progress fraction into [0, 1], mapping NaN and
// negative values to 0 and +Inf or values above 1 to 1.
func clampProgress01(v float64) float64 {
	if math.IsNaN(v) || v <= 0 {
		return 0
	}
	if math.IsInf(v, 1) || v >= 1 {
		return 1
	}
	return v
}

// supportedNativeLanguageTags returns kankan's supported BCP-47 language tags
// in priority order, with the fallback language first.
func supportedNativeLanguageTags() []string {
	supported := i18n.SupportedLanguages()
	tags := make([]string, 0, len(supported))
	for _, opt := range supported {
		if code := strings.TrimSpace(string(opt.Code)); code != "" {
			tags = append(tags, code)
		}
	}
	return tags
}

// nativeLocaleTagForSetting maps kankan's persisted language setting to the
// BCP-47 tag expected by mygo.App.SetLocale ("" for follow-system).
func nativeLocaleTagForSetting(setting string) string {
	lang := strings.TrimSpace(setting)
	if lang == "" || lang == i18n.FollowSystem {
		return ""
	}
	return string(i18n.ResolveLanguage(lang))
}

// registerNativeLanguages registers kankan's supported BCP-47 language tags
// with MyGo so OS locale changes resolve across all supported languages and
// fire App.OnLocaleChanged.
func (a *app) registerNativeLanguages() {
	if a == nil {
		return
	}
	tags := supportedNativeLanguageTags()
	if len(tags) == 0 {
		return
	}
	if nativeSetLanguages != nil {
		nativeSetLanguages(tags)
		return
	}
	if mygo.App.IsReady() {
		mygo.App.SetLanguages(tags...)
		return
	}
	if !a.isLiveUI() {
		return
	}
	desktopReadyMu.Lock()
	if pendingLanguagesApp[a] {
		desktopReadyMu.Unlock()
		return
	}
	pendingLanguagesApp[a] = true
	desktopReadyMu.Unlock()

	mygo.App.WhenReady(func() {
		desktopReadyMu.Lock()
		delete(pendingLanguagesApp, a)
		desktopReadyMu.Unlock()
		mygo.App.SetLanguages(supportedNativeLanguageTags()...)
	})
}

// applyNativeLocale synchronizes kankan's language preference with MyGo's
// native locale override ("" follows the OS preferred languages). On startup,
// follow-system skips calling SetLocale("") when MYGO_LOCALE is active so
// `mygo dev -lang` overrides are preserved.
func (a *app) applyNativeLocale(isStartup bool) {
	if a == nil {
		return
	}
	tag := nativeLocaleTagForSetting(a.settings.language)
	if nativeSetLocale != nil {
		nativeSetLocale(tag)
		return
	}
	if isStartup && tag == "" && strings.TrimSpace(os.Getenv("MYGO_LOCALE")) != "" {
		return
	}
	if mygo.App.IsReady() {
		mygo.App.SetLocale(tag)
		return
	}
	if !a.isLiveUI() {
		return
	}
	desktopReadyMu.Lock()
	if pendingLocaleApp[a] {
		desktopReadyMu.Unlock()
		return
	}
	pendingLocaleApp[a] = true
	desktopReadyMu.Unlock()

	mygo.App.WhenReady(func() {
		desktopReadyMu.Lock()
		delete(pendingLocaleApp, a)
		desktopReadyMu.Unlock()
		cur := nativeLocaleTagForSetting(a.settings.language)
		if isStartup && cur == "" && strings.TrimSpace(os.Getenv("MYGO_LOCALE")) != "" {
			return
		}
		mygo.App.SetLocale(cur)
	})
}

func applyWindowProgress(w *mygo.Window, pb mygo.ProgressBar) bool {
	if w == nil || w.IsDestroyed() {
		return false
	}
	if windowProgressApplier != nil {
		windowProgressApplier(w, pb)
		return true
	}
	if !mygo.App.IsReady() {
		return false
	}
	w.SetProgressBar(pb)
	return true
}

type scopedWindowProgress struct {
	bar   mygo.ProgressBar
	order uint64
}

// latestWindowProgressLocked returns the most recently updated active task.
// The zero bar clears an app-wide indicator when all tasks have ended.
func (m *windowManager) latestWindowProgressLocked() (windowScope, mygo.ProgressBar) {
	var scope windowScope
	var latest scopedWindowProgress
	for activeScope, active := range m.progressByScope {
		if active.order > latest.order {
			scope, latest = activeScope, active
		}
	}
	return scope, latest.bar
}

// setWindowProgress updates the native taskbar/Dock progress bar on every live
// window matched by scope. App-wide progress falls back to another managed
// window, or waits for one to open when the app is running without windows.
func (m *windowManager) setWindowProgress(scope windowScope, value float64, state mygo.ProgressState) {
	if m == nil || scope == winScopeNone {
		return
	}
	clamped := clampProgress01(value)
	if state == mygo.ProgressNone {
		clamped = 0
	}
	pb := mygo.ProgressBar{State: state, Value: clamped}
	appWide := appWideProgressPlatform()
	if appWide {
		m.mu.Lock()
		if state == mygo.ProgressNone {
			delete(m.progressByScope, scope)
			if activeScope, activeBar := m.latestWindowProgressLocked(); activeScope != winScopeNone {
				scope, pb = activeScope, activeBar
			}
		} else {
			if m.progressByScope == nil {
				m.progressByScope = make(map[windowScope]scopedWindowProgress)
			}
			m.progressOrder++
			m.progressByScope[scope] = scopedWindowProgress{bar: pb, order: m.progressOrder}
		}
		m.progressPendingSync = false
		m.mu.Unlock()
	}
	applied := false
	for _, w := range m.windowsForScope(scope) {
		if applyWindowProgress(w, pb) {
			applied = true
		}
	}
	if !applied && appWide {
		for _, w := range m.windowsForScope(winScopeAll) {
			if applyWindowProgress(w, pb) {
				return
			}
		}
		m.mu.Lock()
		m.progressPendingSync = true
		m.mu.Unlock()
	}
}

// syncWindowProgressTo sends the current app-wide state on the first show
// after a progress update had no live window to receive it.
func (m *windowManager) syncWindowProgressTo(w *mygo.Window) {
	m.mu.Lock()
	if !m.progressPendingSync {
		m.mu.Unlock()
		return
	}
	_, pb := m.latestWindowProgressLocked()
	m.progressPendingSync = false
	m.mu.Unlock()
	if !applyWindowProgress(w, pb) {
		m.mu.Lock()
		m.progressPendingSync = true
		m.mu.Unlock()
	}
}

// setWindowProgress forwards an app-level progress update to the windowManager
// registered by initDesktopOSIntegration. It is a safe no-op when headless or
// after desktop OS integration cleanup has run.
func (a *app) setWindowProgress(scope windowScope, value float64, state mygo.ProgressState) {
	if a == nil {
		return
	}
	appProgressMu.RLock()
	entry, ok := appProgressHandlers[a]
	appProgressMu.RUnlock()
	if !ok || entry.fn == nil {
		return
	}
	entry.fn(scope, value, state)
}

// initDesktopOSIntegration installs MyGo v0.10.0 desktop OS integrations:
// app version metadata, initial theme sync, Dock menu, Windows JumpList,
// per-app window progress routing, and OS theme/locale/memory-warning
// subscriptions. The returned cleanup function is idempotent.
func (m *windowManager) initDesktopOSIntegration() func() {
	if m == nil || m.app == nil {
		return func() {}
	}
	a := m.app

	mygo.App.SetVersion(settingsAppVersion())

	appProgressMu.Lock()
	appProgressNextTok++
	tok := appProgressNextTok
	appProgressHandlers[a] = appProgressEntry{
		token: tok,
		fn:    m.setWindowProgress,
	}
	appProgressMu.Unlock()

	a.registerNativeLanguages()
	a.applyNativeLocale(true)
	// The menu bar built before this point resolved 跟随系统 against the
	// process environment; seeding the runtime locale can change that language,
	// so rebuild it to keep the OS menu bar in the language the app now shows.
	if m.seedRuntimeSystemLocale() {
		rebuildMenuBar(m)
	}
	m.ensureWindowsURLSchemes()
	a.applyNativeAppearance()
	m.setupDockMenu()
	m.setupJumpList()
	m.syncTray()

	offTheme := mygo.Theme.OnUpdated(func() {
		m.handleNativeThemeUpdated()
	})
	offLocale := mygo.App.OnLocaleChanged(func(locale string) {
		m.handleNativeLocaleChanged(locale)
	})
	offMemory := mygo.App.OnMemoryWarning(func() {
		m.handleNativeMemoryWarning()
	})

	var once sync.Once
	return func() {
		once.Do(func() {
			if offTheme != nil {
				offTheme()
			}
			if offLocale != nil {
				offLocale()
			}
			if offMemory != nil {
				offMemory()
			}
			m.destroyTray()
			appProgressMu.Lock()
			if cur, ok := appProgressHandlers[a]; ok && cur.token == tok {
				delete(appProgressHandlers, a)
			}
			appProgressMu.Unlock()
		})
	}
}

// seedRuntimeSystemLocale seeds i18n's live runtime OS locale from MyGo's
// resolved App.Locale() at startup when the user is following the system
// language, matching OnLocaleChanged updates. It reports whether that seeding
// changed the resolved UI language, so the caller can rebuild the OS menu bar
// that setupMenu built before the runtime locale existed.
func (m *windowManager) seedRuntimeSystemLocale() bool {
	if m == nil || m.app == nil {
		return false
	}
	lang := strings.TrimSpace(m.app.settings.language)
	if lang != "" && lang != i18n.FollowSystem {
		return false
	}
	var tag string
	if nativeAppLocale != nil {
		tag = strings.TrimSpace(nativeAppLocale())
	} else if mygo.App.IsReady() {
		tag = strings.TrimSpace(mygo.App.Locale())
	}
	if tag == "" {
		return false
	}
	before := i18n.ResolveLanguage(m.app.settings.language)
	i18n.SetRuntimeSystemLocale(tag)
	return i18n.ResolveLanguage(m.app.settings.language) != before
}

// parseWindowsCommandExecutable extracts the executable path from a Windows
// shell\open\command value such as `"C:\Program Files\App\binggantv.exe" "%1"`.
func parseWindowsCommandExecutable(command string) string {
	s := strings.TrimSpace(command)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, `"`) {
		rest := s[1:]
		end := strings.IndexByte(rest, '"')
		if end < 0 {
			// An unterminated opening quote has no trustworthy executable
			// boundary; never swallow the rest of the command line into the
			// path.
			return ""
		}
		// The closing quote must be followed by whitespace or end-of-input:
		// `"C:\App\app.exe"junk` is not a valid quoted boundary.
		if end+1 < len(rest) && rest[end+1] != ' ' && rest[end+1] != '\t' {
			return ""
		}
		return strings.TrimSpace(rest[:end])
	}
	// Unquoted command lines (legacy `C:\Program Files\BingganTV\binggantv.exe "%1"`):
	// the executable ends at the FIRST `.exe` token followed by end-of-string or
	// whitespace, and the search stops at argument syntax so a later `.exe`
	// argument is never merged into the executable path. Scanning happens in
	// place on the original bytes because strings.ToLower can change byte
	// lengths (U+023A "Ⱥ" lowercases to the three-byte U+2C65 "ⱥ"), so an
	// offset taken from a lower-cased copy must never slice the original.
	if end, ok := firstUnquotedExecutableEnd(s); ok {
		return strings.TrimSpace(s[:end])
	}
	// Without an executable token, only the first token can be the executable;
	// a quote opens the argument list just like whitespace does.
	end := len(s)
	if idx := strings.IndexAny(s, " \t\""); idx >= 0 {
		end = idx
	}
	return strings.TrimSpace(s[:end])
}

// unquotedExecutableScanLimit returns where the executable portion of an
// unquoted command line ends: at the first quote (the argument list starts) or
// at whitespace that introduces a switch/argument token (`/`, `-`, `%`).
// Scanning past those would merge a later `.exe` argument into the executable
// path, for example `C:\Tools\Launcher "%1" C:\Tools\Helper.exe`.
func unquotedExecutableScanLimit(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] == '"' {
			return i
		}
		if s[i] != ' ' && s[i] != '\t' {
			continue
		}
		j := i
		for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
			j++
		}
		if j == len(s) {
			return len(s)
		}
		switch s[j] {
		case '"', '/', '-', '%':
			return i
		}
	}
	return len(s)
}

// firstUnquotedExecutableEnd returns the end offset of the first `.exe` token
// in an unquoted Windows command line that is followed by end-of-string or
// whitespace. The comparison is ASCII case-insensitive over the original
// bytes: `.` and the continuation bytes inside multi-byte UTF-8 runes can
// never collide, so the returned offset is always a rune boundary.
func firstUnquotedExecutableEnd(s string) (int, bool) {
	limit := unquotedExecutableScanLimit(s)
	isAlphaFold := func(b, lower byte) bool {
		if b == lower {
			return true
		}
		return b == lower-'a'+'A'
	}
	for i := 0; i+4 <= limit; i++ {
		if s[i] != '.' || !isAlphaFold(s[i+1], 'e') || !isAlphaFold(s[i+2], 'x') || !isAlphaFold(s[i+3], 'e') {
			continue
		}
		if end := i + 4; end == limit || s[end] == ' ' || s[end] == '\t' {
			return end, true
		}
	}
	return 0, false
}

// windowsCommandExecutableBoundaryCertain reports whether the executable of a
// registered command can be identified without guessing. Registry repair only
// rewrites commands whose boundary is certain: an ambiguous unquoted command
// with spaces in its path could otherwise be misread as a different
// executable and silently redirected.
func windowsCommandExecutableBoundaryCertain(command string) bool {
	s := strings.TrimSpace(command)
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, `"`) {
		rest := s[1:]
		end := strings.IndexByte(rest, '"')
		if end < 0 {
			// An unterminated opening quote cannot identify the executable with
			// certainty; repair must leave the command untouched.
			return false
		}
		// A closing quote must be followed by whitespace or end-of-input:
		// `"C:\App\app.exe"junk` is not a valid quoted boundary.
		if end+1 < len(rest) && rest[end+1] != ' ' && rest[end+1] != '\t' {
			return false
		}
		return strings.TrimSpace(rest[:end]) != ""
	}
	if !strings.ContainsAny(s, " \t\"") {
		return true
	}
	end, ok := firstUnquotedExecutableEnd(s)
	if !ok {
		return false
	}
	// What follows the executable must look like an argument list. A path
	// component that merely ends in `.exe` (for example a directory named
	// `Apps.exe Tools`) leaves a non-argument remainder behind and the
	// boundary cannot be trusted.
	rest := strings.TrimLeft(s[end:], " \t")
	if rest == "" {
		return true
	}
	switch rest[0] {
	case '"', '%', '/', '-':
		return true
	}
	return false
}

func normalizeWindowsExePath(p string) string {
	s := strings.Trim(strings.TrimSpace(p), `"`)
	if s == "" {
		return ""
	}
	s = stripWindowsExtendedPrefix(s)
	s = strings.ReplaceAll(s, "/", `\`)
	// Collapse redundant backslashes while preserving a leading UNC prefix.
	prefix := ""
	if strings.HasPrefix(s, `\\`) {
		prefix = `\\`
		s = strings.TrimLeft(s, `\`)
	}
	parts := strings.Split(s, `\`)
	var cleaned []string
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." && len(cleaned) > 0 && cleaned[len(cleaned)-1] != ".." &&
			!(len(cleaned) == 1 && strings.HasSuffix(cleaned[0], ":")) {
			cleaned = cleaned[:len(cleaned)-1]
			continue
		}
		cleaned = append(cleaned, part)
	}
	if len(cleaned) == 0 {
		return ""
	}
	return strings.ToLower(prefix + strings.Join(cleaned, `\`))
}

func sameWindowsExePath(a, b string) bool {
	na := normalizeWindowsExePath(a)
	nb := normalizeWindowsExePath(b)
	return na != "" && na == nb
}

func windowsURLProtocolMarkerKey(scheme string) string {
	return `Software\binggantv\UrlProtocols\` + scheme
}

func windowsFileAssocMarkerKey(ext string) string {
	return `Software\binggantv\FileAssociations\binggantv.` + ext
}

// windowsCommandMatchesRecorded reports whether hkcuCmd is verified as owned
// by BingganTV because it matches the exact command recorded in our ownership
// marker key (written by our MSI installer or our own previous registration).
// A matching executable basename (e.g. another app's binggantv.exe) or a
// retained friendly URL label ("URL:饼干TV") is NOT proof of ownership.
func windowsCommandMatchesRecorded(hkcuCmd, recordedCmd string) bool {
	cmd := strings.TrimSpace(hkcuCmd)
	rec := strings.TrimSpace(recordedCmd)
	if cmd == "" || rec == "" {
		return false
	}
	if strings.EqualFold(cmd, rec) {
		return true
	}
	regExe := parseWindowsCommandExecutable(cmd)
	recExe := parseWindowsCommandExecutable(rec)
	if regExe == "" || recExe == "" || !sameWindowsExePath(regExe, recExe) {
		return false
	}
	return strings.EqualFold(cmd, windowsOpenCommandForExe(regExe)) &&
		strings.EqualFold(rec, windowsOpenCommandForExe(recExe))
}

// windowsRegisteredExeMissing reports whether registeredExe is verified to no
// longer exist on disk. A nil predicate is treated conservatively as existing
// so a working installed handler is never redirected.
func windowsRegisteredExeMissing(registeredExe string, exeExists func(string) bool) bool {
	if strings.TrimSpace(registeredExe) == "" || exeExists == nil {
		return false
	}
	return !exeExists(registeredExe)
}

// windowsURLSchemeClaimedState reports whether a Windows URL scheme should be
// left untouched (true) or registered/refreshed (false).
//
// A scheme is claimed (returns true) unless either:
//  1. HKCR has no open command at all (unclaimed), OR
//  2. HKCU holds a command matching our exact recorded ownership marker
//     (recordedCmd), pointing to a different path than currentExe, AND that
//     old executable no longer exists on disk (stale/moved portable folder).
//
// Launching a portable build therefore never redirects a working installed
// handler, and a foreign command with a matching basename or friendly label is
// never overwritten.
func windowsURLSchemeClaimedState(hkcrCmd, hkcuCmd, recordedCmd, currentExe string, exeExists func(string) bool) bool {
	if strings.TrimSpace(hkcrCmd) == "" {
		return false
	}
	if strings.TrimSpace(hkcuCmd) == "" || strings.TrimSpace(currentExe) == "" {
		return true
	}
	// An unquoted command whose executable boundary cannot be identified is
	// left untouched: repairing from a guessed path could redirect a foreign
	// handler that happens to share a prefix with ours.
	if !windowsCommandExecutableBoundaryCertain(hkcuCmd) {
		return true
	}
	registeredExe := parseWindowsCommandExecutable(hkcuCmd)
	if registeredExe == "" || sameWindowsExePath(registeredExe, currentExe) {
		return true
	}
	if !windowsCommandMatchesRecorded(hkcuCmd, recordedCmd) {
		return true
	}
	if !windowsRegisteredExeMissing(registeredExe, exeExists) {
		return true
	}
	return false
}

// windowsFileAssocCommandNeedsUpdate reports whether an existing per-user
// binggantv.<ext> file-association command matches our exact recorded
// ownership marker AND points to a stale executable that no longer exists on
// disk, so startup should rewrite it to currentExe.
func windowsFileAssocCommandNeedsUpdate(hkcuCmd, recordedCmd, currentExe string, exeExists func(string) bool) bool {
	if strings.TrimSpace(hkcuCmd) == "" || strings.TrimSpace(currentExe) == "" {
		return false
	}
	// Same conservatism as the URL-scheme state: never rewrite an association
	// whose recorded executable cannot be identified with certainty.
	if !windowsCommandExecutableBoundaryCertain(hkcuCmd) {
		return false
	}
	registeredExe := parseWindowsCommandExecutable(hkcuCmd)
	if registeredExe == "" || sameWindowsExePath(registeredExe, currentExe) {
		return false
	}
	if !windowsCommandMatchesRecorded(hkcuCmd, recordedCmd) {
		return false
	}
	return windowsRegisteredExeMissing(registeredExe, exeExists)
}

func windowsOpenCommandForExe(exe string) string {
	return `"` + exe + `" "%1"`
}

func windowsDefaultIconForExe(exe string) string {
	return `"` + exe + `",0`
}

func (m *windowManager) refreshWindowsFileAssociationCommands() {
	if m == nil || m.app == nil || !urlSchemeAutoRegisterOS() {
		return
	}
	if nativeSyncFileAssociations != nil {
		nativeSyncFileAssociations()
		return
	}
	if windowsSyncFileAssociations != nil && mygo.App.IsReady() && m.app.isLiveUI() {
		windowsSyncFileAssociations()
	}
}

// ensureWindowsURLSchemes fills unclaimed schemes and refreshes moved portable
// registrations for Windows launches. In headless unit tests without injected
// hooks it is a no-op.
func (m *windowManager) ensureWindowsURLSchemes() {
	if m == nil || m.app == nil || !urlSchemeAutoRegisterOS() {
		return
	}
	isReg := nativeIsURLSchemeRegistered
	reg := nativeRegisterURLScheme
	recordOwner := false
	if isReg == nil && reg == nil {
		if !mygo.App.IsReady() || !m.app.isLiveUI() {
			return
		}
		reg = mygo.App.RegisterURLScheme
		recordOwner = true
	}
	if isReg == nil {
		isReg = windowsURLSchemeClaimed
	}
	if reg == nil {
		return
	}
	for _, scheme := range desktopURLSchemes {
		if isReg(scheme) {
			continue
		}
		if err := reg(scheme); err != nil {
			log.Printf("kankan: register URL scheme %q: %v", scheme, err)
			continue
		}
		if recordOwner && windowsRecordURLSchemeOwner != nil {
			windowsRecordURLSchemeOwner(scheme)
		}
	}
	m.refreshWindowsFileAssociationCommands()
}

func (m *windowManager) handleNativeThemeUpdated() {
	if m == nil || m.app == nil {
		return
	}
	m.applyThemeChrome()
	m.app.publishUI(changeAppearance)
}

func (m *windowManager) handleNativeLocaleChanged(locale string) {
	if m == nil || m.app == nil {
		return
	}
	m.runDispatchOnMain(func() {
		if m.app == nil {
			return
		}
		lang := strings.TrimSpace(m.app.settings.language)
		if lang != "" && lang != i18n.FollowSystem {
			return
		}
		if tag := strings.TrimSpace(locale); tag != "" {
			i18n.SetRuntimeSystemLocale(tag)
		}
		m.refreshLocalizedChrome()
	})
}

func (m *windowManager) handleNativeMemoryWarning() {
	if m == nil || m.app == nil {
		return
	}
	m.runDispatchOnMain(func() {
		if m.app == nil {
			return
		}
		m.app.trimDesktopMemoryCaches()
		m.app.publishUI(changeCatalog | changeCatalogCards | changeAppearance)
	})
}

// trimDesktopMemoryCaches releases decoded preview thumbnails, in-memory logo
// bitmaps, and inactive VOD/Series catalog caches without touching disk caches,
// interrupting active playback, or clearing the currently visible catalog.
// Must run on the UI thread.
func (a *app) trimDesktopMemoryCaches() {
	if a == nil {
		return
	}
	a.trimVODSeriesCaches()
	a.clearThumbBitmaps()
	a.clearManualPreviewKeys()
	a.clearSearchCaches(false)
	clear(a.logoBitmaps)
	extra := a.pagesExtra()
	extra.logoLRU.reset()
	extra.resetLogoDecodes()
	// Preview captures hold decoded frames in the manager's own memory cache and
	// in-flight decode buffers, and the built-in logo resolver keeps decoded
	// images next to the on-disk assets. Drop both on an OS pressure warning;
	// disk caches stay so previews/logo art reload lazily. Neither touches the
	// live playback pipeline.
	if a.previewMgr != nil {
		a.previewMgr.HandleMemoryPressure()
	}
	if a.logoResolver != nil {
		a.logoResolver.ClearDecodedCache()
	}

	a.remoteLogoMu.Lock()
	a.remoteLogoEpoch++
	clear(a.remoteLogoBitmaps)
	clear(a.remoteLogoLastUsed)
	a.remoteLogoAccessSeq = 0
	clear(a.remoteLogoInFlight)
	a.remoteLogoMu.Unlock()
	clearLogoAdaptedBitmaps()
}

func desktopAboutPanelOptions(lang string) mygo.AboutPanelOptions {
	return mygo.AboutPanelOptions{
		ApplicationName:    i18n.T(lang, desktopAppName),
		ApplicationVersion: settingsAppVersion(),
		Copyright:          desktopAppCopyright,
	}
}

func (m *windowManager) showAboutPanel() {
	lang := ""
	if m != nil && m.app != nil {
		lang = m.app.settings.language
	}
	opts := desktopAboutPanelOptions(lang)
	if nativeShowAboutPanel != nil {
		nativeShowAboutPanel(opts)
		return
	}
	if !mygo.App.IsReady() {
		return
	}
	mygo.App.ShowAboutPanel(opts)
}

func (m *windowManager) buildDockMenu() *mygo.Menu {
	lang := m.app.settings.language
	return mygo.NewMenu([]*mygo.MenuItem{
		{
			ID:    "dock-main-window",
			Label: i18n.T(lang, "主窗口"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.openMainWindow()
			},
		},
		{
			ID:    "dock-quick-play",
			Label: i18n.T(lang, "快速播放"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.app.quickPlayError = ""
				m.openQuickPlayWindow()
			},
		},
		{
			ID:    "dock-browser",
			Label: i18n.T(lang, "网页嗅探浏览器"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.openBrowserFromMenu()
			},
		},
		{
			ID:    "dock-split",
			Label: i18n.T(lang, "多画面分屏"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.openSplitFromMenu()
			},
		},
		mygo.Separator(),
		{
			ID:    "dock-settings",
			Label: i18n.T(lang, "设置…"),
			Click: func(_ *mygo.MenuItem, _ *mygo.Window) {
				m.openSettingsWindow()
			},
		},
	})
}

// setupDockMenu installs the localized macOS Dock menu. It is a no-op on
// non-macOS platforms (unless a test hook is installed).
func (m *windowManager) setupDockMenu() {
	if m == nil || m.app == nil {
		return
	}
	menu := m.buildDockMenu()
	if nativeSetDockMenu != nil {
		nativeSetDockMenu(menu)
		return
	}
	if runtime.GOOS != "darwin" {
		return
	}
	if mygo.App.IsReady() {
		mygo.App.Dock.SetMenu(menu)
		return
	}
	if !m.app.isLiveUI() {
		return
	}
	desktopReadyMu.Lock()
	if pendingDockMgr[m] {
		desktopReadyMu.Unlock()
		return
	}
	pendingDockMgr[m] = true
	desktopReadyMu.Unlock()

	mygo.App.WhenReady(func() {
		desktopReadyMu.Lock()
		delete(pendingDockMgr, m)
		desktopReadyMu.Unlock()
		m.setupDockMenu()
	})
}

func (m *windowManager) buildJumpListTasks() []mygo.JumpListTask {
	lang := m.app.settings.language
	return []mygo.JumpListTask{
		{
			Title:       i18n.T(lang, "快速播放"),
			Description: i18n.T(lang, "快速播放"),
			Args:        []string{"--quick-play"},
		},
		{
			Title:       i18n.T(lang, "网页嗅探浏览器"),
			Description: i18n.T(lang, "网页嗅探浏览器"),
			Args:        []string{"--browser"},
		},
		{
			Title:       i18n.T(lang, "多画面分屏"),
			Description: i18n.T(lang, "多画面分屏"),
			Args:        []string{"--split"},
		},
		{
			Title:       i18n.T(lang, "设置"),
			Description: i18n.T(lang, "设置"),
			Args:        []string{"--settings"},
		},
	}
}

// setupJumpList installs the localized Windows taskbar JumpList tasks. It is a
// no-op on non-Windows platforms (unless a test hook is installed).
func (m *windowManager) setupJumpList() {
	if m == nil || m.app == nil {
		return
	}
	tasks := m.buildJumpListTasks()
	if nativeSetJumpListTasks != nil {
		nativeSetJumpListTasks(tasks)
		return
	}
	if runtime.GOOS != "windows" {
		return
	}
	if mygo.App.IsReady() {
		if err := mygo.App.JumpList.SetTasks(tasks); err != nil {
			log.Printf("kankan: set jump list tasks: %v", err)
		}
		return
	}
	if !m.app.isLiveUI() {
		return
	}
	desktopReadyMu.Lock()
	if pendingJumpListMgr[m] {
		desktopReadyMu.Unlock()
		return
	}
	pendingJumpListMgr[m] = true
	desktopReadyMu.Unlock()

	mygo.App.WhenReady(func() {
		desktopReadyMu.Lock()
		delete(pendingJumpListMgr, m)
		desktopReadyMu.Unlock()
		m.setupJumpList()
	})
}

// recordRecentDocument registers an existing local file with the OS recent
// documents list (macOS Dock/Open Recent, Windows JumpList Recent, Linux XBEL).
func recordRecentDocument(path string) {
	if clean := existingDocumentPath(path); clean != "" {
		publishRecentDocument(clean)
	}
}

func existingDocumentPath(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	clean := normalizeLocalVideoPath(path)
	if clean == "" {
		return ""
	}
	info, err := os.Stat(clean)
	if err != nil || info.IsDir() {
		return ""
	}
	if abs, err := filepath.Abs(clean); err == nil && abs != "" {
		clean = abs
	}
	return clean
}

var fileMetadataSlots = make(chan struct{}, 4)

// A blocked network share can occupy a slot until the OS returns. A superseded
// request waiting for a slot exits without starting another filesystem call.
func runFileMetadata(ctx context.Context, fn func()) {
	go func() {
		select {
		case fileMetadataSlots <- struct{}{}:
			defer func() { <-fileMetadataSlots }()
		case <-ctx.Done():
			return
		}
		if ctx.Err() == nil {
			fn()
		}
	}()
}

func (m *windowManager) cancelDrop(scope windowScope) {
	if cancel := m.dropCancel[scope]; cancel != nil {
		cancel()
		delete(m.dropCancel, scope)
	}
}

func (m *windowManager) dropContext(scope windowScope) context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dropCancel == nil {
		m.dropCancel = make(map[windowScope]context.CancelFunc)
	}
	m.cancelDrop(scope)
	ctx, cancel := context.WithCancel(m.app.baseContext())
	m.dropCancel[scope] = cancel
	return ctx
}

func (a *app) recordRecentFiles(ctx context.Context, paths []string, scope windowScope) {
	if len(paths) == 0 || (nativeAddRecentDocument == nil && !mygo.App.IsReady()) {
		return
	}
	if !a.hasDispatcher() {
		for _, p := range paths {
			recordRecentDocument(p)
		}
		return
	}
	runFileMetadata(ctx, func() {
		var valid []string
		for _, p := range paths {
			if ctx.Err() != nil {
				return
			}
			if clean := existingDocumentPath(p); clean != "" {
				valid = append(valid, clean)
			}
		}
		a.dispatchUI(0, func() {
			if ctx.Err() == nil {
				for _, p := range valid {
					publishRecentDocument(p)
				}
			}
		})
	})
}

func publishRecentDocument(clean string) {
	if nativeAddRecentDocument != nil {
		nativeAddRecentDocument(clean)
		return
	}
	if !mygo.App.IsReady() {
		return
	}
	if err := mygo.App.AddRecentDocument(clean); err != nil {
		log.Printf("kankan: add recent document: %v", err)
	}
}

type droppedFileKind uint8

const (
	droppedFileUnknown droppedFileKind = iota
	droppedFilePlaylist
	droppedFileVideo
	droppedFileSubtitle
)

func classifyDroppedFile(path string) droppedFileKind {
	switch strings.ToLower(filepath.Ext(strings.TrimSpace(path))) {
	case ".m3u", ".m3u8", ".txt":
		return droppedFilePlaylist
	case ".mp4", ".m4v", ".mkv", ".mov", ".ts", ".flv", ".webm", ".avi":
		return droppedFileVideo
	case ".srt", ".ass", ".ssa", ".vtt":
		return droppedFileSubtitle
	default:
		return droppedFileUnknown
	}
}

type droppedFile struct {
	path string
	kind droppedFileKind
}

func uniqueDroppedFiles(paths []string) []droppedFile {
	return filterDroppedFiles(context.Background(), paths, os.Stat)
}

func isRejectedDropPath(path string) bool {
	if strings.TrimSpace(path) == "" {
		return true
	}
	// Check before Clean, which can collapse the leading double slash.
	sharePath := stripWindowsExtendedPrefix(path)
	return strings.HasPrefix(sharePath, `\\`) || strings.HasPrefix(filepath.ToSlash(sharePath), "//")
}

func filterDroppedFiles(ctx context.Context, paths []string, stat func(string) (os.FileInfo, error)) []droppedFile {
	seen := make(map[string]struct{}, len(paths))
	var files []droppedFile
	for _, path := range paths {
		if ctx.Err() != nil {
			return nil
		}
		if isRejectedDropPath(path) {
			continue
		}
		path = filepath.Clean(path)
		kind := classifyDroppedFile(path)
		if kind == droppedFileUnknown {
			continue
		}
		key := normalizeLocalVideoPath(path)
		if abs, err := filepath.Abs(key); err == nil {
			key = abs
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if info, err := stat(path); err == nil && info.IsDir() {
			continue
		}
		files = append(files, droppedFile{path: path, kind: kind})
	}
	return files
}

type dropPlaybackSnapshot struct {
	intentGen  uint64
	loadReqID  uint64
	storeEpoch uint64
}

func (a *app) isVideoDropFresh(snap dropPlaybackSnapshot) bool {
	if a == nil {
		return false
	}
	return a.playbackIntentGen.Load() == snap.intentGen && a.player.loadReqID == snap.loadReqID
}

func hasNonEmptyDropPath(paths []string) bool {
	for _, path := range paths {
		if strings.TrimSpace(path) != "" {
			return true
		}
	}
	return false
}

func unsupportedDropNotice(lang string, scope windowScope) string {
	if scope == winScopePlayer {
		return i18n.T(lang, "拖入导入失败：") +
			i18n.T(lang, "本地视频") + " / " +
			i18n.T(lang, "M3U 播放列表") + " / " +
			i18n.T(lang, "字幕文件 (SRT / WebVTT / ASS)")
	}
	return i18n.T(lang, "拖入导入失败：") +
		i18n.T(lang, "M3U 播放列表") + " / " +
		i18n.T(lang, "本地视频")
}

func (m *windowManager) withDroppedFiles(scope windowScope, paths []string, route func(context.Context, []droppedFile, dropPlaybackSnapshot)) {
	if !hasNonEmptyDropPath(paths) {
		return
	}
	// A later media drop owns playback even while its own metadata is pending.
	// Reject UNC/network-share and empty paths before advancing playbackIntentGen
	// so a rejected drop never cancels pending video playback.
	hasVideo := false
	hasPlaylist := false
	for _, path := range paths {
		if isRejectedDropPath(path) {
			continue
		}
		switch classifyDroppedFile(filepath.Clean(path)) {
		case droppedFileVideo:
			hasVideo = true
		case droppedFilePlaylist:
			hasPlaylist = true
		}
	}
	if hasVideo || (hasPlaylist && m.app.launchFileCancel != nil) {
		m.app.noteLaunchIntent()
	}
	snap := dropPlaybackSnapshot{
		intentGen:  m.app.playbackIntentGen.Load(),
		loadReqID:  m.app.player.loadReqID,
		storeEpoch: m.app.storeEpoch.Load(),
	}
	ctx := m.dropContext(scope)
	apply := func(files []droppedFile) {
		if ctx.Err() != nil || m.app.isShuttingDown() {
			return
		}
		if m.app.storeRestorePending.Load() || m.app.storeEpoch.Load() != snap.storeEpoch {
			filtered := make([]droppedFile, 0, len(files))
			for _, f := range files {
				if f.kind != droppedFilePlaylist {
					filtered = append(filtered, f)
				}
			}
			if len(filtered) == 0 {
				return
			}
			files = filtered
		}
		route(ctx, files, snap)
	}
	if !m.app.hasDispatcher() {
		apply(uniqueDroppedFiles(paths))
		return
	}

	// The OS owns the event slice. Only the copied paths leave the UI thread.
	paths = slices.Clone(paths)
	runFileMetadata(ctx, func() {
		files := filterDroppedFiles(ctx, paths, os.Stat)
		if ctx.Err() == nil {
			m.app.dispatchUI(0, func() { apply(files) })
		}
	})
}

func buildDroppedLocalVideoChannel(path string, language ...string) (model.Channel, string, bool) {
	if strings.TrimSpace(path) == "" {
		return nil, "", false
	}
	cleanPath := normalizeLocalVideoPath(path)
	if cleanPath == "" {
		return nil, "", false
	}
	lang := string(i18n.LangZhHans)
	if len(language) != 0 {
		lang = language[0]
	}
	ch := model.Channel{
		model.KeyName:       localVideoDisplayName(cleanPath),
		model.KeyURL:        filePathToURL(cleanPath),
		model.KeyGroupTitle: i18n.T(lang, "本地视频"),
	}
	ch.EnsureKey()
	return ch, cleanPath, true
}

func importDroppedPlaylist(a *app, path string, winGen uint64) {
	importDroppedPlaylistForEpoch(a, path, winGen, a.storeEpoch.Load())
}

func importDroppedPlaylistForEpoch(a *app, path string, winGen uint64, expectedEpoch uint64) {
	if a.storeRestorePending.Load() || a.storeEpoch.Load() != expectedEpoch {
		return
	}
	if droppedPlaylistImporter != nil {
		droppedPlaylistImporter(a, path, winGen)
		return
	}
	a.importDroppedFileForEpochAsync(path, winGen, expectedEpoch)
}

func openDroppedLocalVideo(a *app, ch model.Channel, playlist []model.Channel, idx int) {
	if droppedLocalVideoOpener != nil {
		droppedLocalVideoOpener(a, ch, playlist, idx)
		return
	}
	a.openTrustedLocalVideo(ch, playlist, idx)
}

func loadDroppedSubtitle(a *app, path string, reqID uint64) {
	if droppedSubtitleLoader != nil {
		droppedSubtitleLoader(a, path, reqID)
		return
	}
	ctx, seq := a.beginSidecarImport()
	go a.loadSidecarSubtitleFile(ctx, path, reqID, seq)
}

func openDroppedMainWindow(m *windowManager) {
	if droppedMainWindowOpener != nil {
		droppedMainWindowOpener(m)
		return
	}
	m.openMainWindow()
}

// handleMainWindowFileDrop routes files dropped onto the Main window:
// playlists are imported and local videos open in the player.
func (m *windowManager) handleMainWindowFileDrop(e *mygo.FileDropEvent, winGen uint64) {
	if m == nil || m.app == nil || m.app.isShuttingDown() || e == nil || len(e.Paths) == 0 {
		return
	}
	if winGen == 0 {
		winGen = m.app.currentMainWinGen()
	}
	m.withDroppedFiles(winScopeMain, e.Paths, func(ctx context.Context, files []droppedFile, snap dropPlaybackSnapshot) {
		m.routeMainWindowDrop(ctx, files, winGen, snap)
	})
}

func (m *windowManager) routeMainWindowDrop(ctx context.Context, files []droppedFile, winGen uint64, snap dropPlaybackSnapshot) {
	var recent []string
	var videos []model.Channel
	playlists := 0
	for _, file := range files {
		switch file.kind {
		case droppedFilePlaylist:
			playlists++
			importDroppedPlaylistForEpoch(m.app, file.path, winGen, snap.storeEpoch)
		case droppedFileVideo:
			if ch, cleanPath, ok := buildDroppedLocalVideoChannel(file.path, m.app.settings.language); ok {
				recent = append(recent, cleanPath)
				videos = append(videos, ch)
			}
		}
	}
	if playlists == 0 && len(videos) == 0 {
		m.app.setNoticeFor(winScopeMain, unsupportedDropNotice(m.app.settings.language, winScopeMain), true)
		return
	}
	if len(videos) > 0 {
		if m.app.isVideoDropFresh(snap) {
			openDroppedLocalVideo(m.app, videos[0], videos, 0)
		} else {
			recent = nil
		}
	}
	m.app.recordRecentFiles(ctx, recent, winScopeMain)
}

// handlePlayerWindowFileDrop routes files dropped onto the Player window:
// videos open in the player, sidecar subtitles load into the active player, and
// playlists open the Main window and import asynchronously.
func (m *windowManager) handlePlayerWindowFileDrop(e *mygo.FileDropEvent) {
	if m == nil || m.app == nil || m.app.isShuttingDown() || e == nil || len(e.Paths) == 0 {
		return
	}
	m.withDroppedFiles(winScopePlayer, e.Paths, func(ctx context.Context, files []droppedFile, snap dropPlaybackSnapshot) {
		m.routePlayerWindowDrop(ctx, files, snap)
	})
}

func (m *windowManager) routePlayerWindowDrop(ctx context.Context, files []droppedFile, snap dropPlaybackSnapshot) {
	var (
		recent    []string
		videos    []model.Channel
		subtitles []string
		playlists []string
	)
	for _, file := range files {
		switch file.kind {
		case droppedFileVideo:
			if ch, cleanPath, ok := buildDroppedLocalVideoChannel(file.path, m.app.settings.language); ok {
				recent = append(recent, cleanPath)
				videos = append(videos, ch)
			}
		case droppedFileSubtitle:
			subtitles = append(subtitles, file.path)
		case droppedFilePlaylist:
			playlists = append(playlists, file.path)
		}
	}
	if len(videos) == 0 && len(subtitles) == 0 && len(playlists) == 0 {
		m.app.setNoticeFor(winScopePlayer, unsupportedDropNotice(m.app.settings.language, winScopePlayer), true)
		return
	}
	// A subtitle-only drop still belongs to the playback request it landed on.
	canLoadSubtitle := m.app.player.loadReqID == snap.loadReqID && m.app.player.sessionActive && m.app.player.channel != nil
	if len(videos) > 0 {
		if !m.app.isVideoDropFresh(snap) {
			recent = nil
			canLoadSubtitle = false
		} else {
			oldReqID := m.app.player.loadReqID
			openDroppedLocalVideo(m.app, videos[0], videos, 0)
			// An external handoff may leave the old built-in request in place or
			// close it. Attach the sidecar only when this video owns a new request.
			canLoadSubtitle = m.app.player.loadReqID != oldReqID &&
				m.app.player.channel != nil && m.app.player.channel.URL() == videos[0].URL()
		}
	}
	if len(subtitles) > 0 && canLoadSubtitle {
		loadDroppedSubtitle(m.app, subtitles[0], m.app.player.loadReqID)
	}
	if len(playlists) > 0 && !m.app.storeRestorePending.Load() && m.app.storeEpoch.Load() == snap.storeEpoch {
		openDroppedMainWindow(m)
		if !m.app.storeRestorePending.Load() && m.app.storeEpoch.Load() == snap.storeEpoch {
			winGen := m.app.currentMainWinGen()
			for _, p := range playlists {
				importDroppedPlaylistForEpoch(m.app, p, winGen, snap.storeEpoch)
			}
		}
	}
	m.app.recordRecentFiles(ctx, recent, winScopePlayer)
}

// handleQuickPlayWindowFileDrop routes files dropped onto the Quick Play
// window: local videos open in the player and playlists open the Main window
// and import asynchronously.
func (m *windowManager) handleQuickPlayWindowFileDrop(e *mygo.FileDropEvent) {
	if m == nil || m.app == nil || m.app.isShuttingDown() || e == nil || len(e.Paths) == 0 {
		return
	}
	m.withDroppedFiles(winScopeQuick, e.Paths, m.routeQuickPlayWindowDrop)
}

func (m *windowManager) routeQuickPlayWindowDrop(ctx context.Context, files []droppedFile, snap dropPlaybackSnapshot) {
	var (
		recent    []string
		videos    []model.Channel
		playlists []string
	)
	for _, file := range files {
		switch file.kind {
		case droppedFileVideo:
			if ch, cleanPath, ok := buildDroppedLocalVideoChannel(file.path, m.app.settings.language); ok {
				recent = append(recent, cleanPath)
				videos = append(videos, ch)
			}
		case droppedFilePlaylist:
			playlists = append(playlists, file.path)
		}
	}
	if len(videos) == 0 && len(playlists) == 0 {
		m.app.setNoticeFor(winScopeQuick, unsupportedDropNotice(m.app.settings.language, winScopeQuick), true)
		return
	}
	if len(videos) > 0 {
		if m.app.isVideoDropFresh(snap) {
			openDroppedLocalVideo(m.app, videos[0], videos, 0)
		} else {
			recent = nil
		}
	}
	if len(playlists) > 0 && !m.app.storeRestorePending.Load() && m.app.storeEpoch.Load() == snap.storeEpoch {
		openDroppedMainWindow(m)
		if !m.app.storeRestorePending.Load() && m.app.storeEpoch.Load() == snap.storeEpoch {
			winGen := m.app.currentMainWinGen()
			for _, p := range playlists {
				importDroppedPlaylistForEpoch(m.app, p, winGen, snap.storeEpoch)
			}
		}
	}
	m.app.recordRecentFiles(ctx, recent, winScopeQuick)
}
