package main

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"binggantv/internal/scan"
)

// rowTextProbe is one rendered row's name/address texts and the truncation
// readers the test took from them while the view was built.
type rowTextProbe struct {
	name, url       ui.Element
	nameCut, urlCut ui.Reader[bool]
}

// captureQuickPlayRowTexts installs the row hook for one mount and collects
// each history row's readback.
func captureQuickPlayRowTexts(t *testing.T) map[string]*rowTextProbe {
	t.Helper()
	probes := map[string]*rowTextProbe{}
	prev := quickPlayRowTextEls
	quickPlayRowTextEls = func(name string, nameEl, urlEl ui.Element) {
		probes[name] = &rowTextProbe{
			name: nameEl, url: urlEl,
			nameCut: nameEl.Truncated(), urlCut: urlEl.Truncated(),
		}
	}
	t.Cleanup(func() { quickPlayRowTextEls = prev })
	return probes
}

// captureScanRowTexts is captureQuickPlayRowTexts for the scanner's rows,
// keyed by candidate index.
func captureScanRowTexts(t *testing.T) map[int]*rowTextProbe {
	t.Helper()
	probes := map[int]*rowTextProbe{}
	prev := scanRowTextEls
	scanRowTextEls = func(index int, nameEl, urlEl ui.Element) {
		probes[index] = &rowTextProbe{
			name: nameEl, url: urlEl,
			nameCut: nameEl.Truncated(), urlCut: urlEl.Truncated(),
		}
	}
	t.Cleanup(func() { scanRowTextEls = prev })
	return probes
}

// textCount counts how many texts Texts lists contain s, so a tooltip showing
// the text whole adds one.
func textCount(tt *ui.Tester, s string) int {
	return strings.Count(strings.Join(tt.Texts(), "\n"), s)
}

// TestQuickPlayAddressAutoFocusOnOpen proves the Quick Play address field takes
// the keyboard focus as the window mounts: typing and Cmd+V land there with no
// click, Enter submits from there, and re-activating a window the user left on
// another field keeps that field instead of stealing the focus back.
func TestQuickPlayAddressAutoFocusOnOpen(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	tt := newUITester(t, a.quickPlayWindowView, 640, 700)
	tt.Frame()
	if active, _ := tt.TextInputActive(); !active {
		t.Fatal("no text input takes typing after the window opened")
	}
	tt.Type("http://quick.example/live.m3u8")
	if a.quickPlayURL != "http://quick.example/live.m3u8" {
		t.Fatalf("typing without a click updated quickPlayURL to %q", a.quickPlayURL)
	}

	// Enter submits the address the focus already holds. An unsupported
	// address fails synchronously, which shows that the key reached submit.
	tt.Command("selectAll")
	tt.Type("not-a-valid-url")
	tt.Key(0, ui.KeyEnter)
	if a.quickPlayError == "" {
		t.Fatal("Enter in the auto-focused address did not reach submit")
	}

	// Cmd+V, as the Edit menu's Paste, fills the same field.
	aPaste := newApp()
	aPaste.settings.language = "简体中文"
	pasteView := newUITester(t, aPaste.quickPlayWindowView, 640, 700)
	pasteView.Frame()
	pasteView.SetClipboard("http://quick.example/pasted.m3u8")
	pasteView.Command("paste")
	if aPaste.quickPlayURL != "http://quick.example/pasted.m3u8" {
		t.Fatalf("Cmd+V without a click updated quickPlayURL to %q", aPaste.quickPlayURL)
	}

	// The Paste button hands the address back to its field, so Enter submits the
	// pasted address instead of pressing Paste again. An unsupported address
	// fails synchronously, which shows that Enter reached submit.
	aButton := newApp()
	aButton.settings.language = "简体中文"
	buttonView := newUITester(t, aButton.quickPlayWindowView, 640, 700)
	buttonView.Frame()
	buttonView.SetClipboard("not-a-valid-url")
	if err := buttonView.Click("粘贴"); err != nil {
		t.Fatalf("click 粘贴: %v", err)
	}
	if aButton.quickPlayURL != "not-a-valid-url" {
		t.Fatalf("Paste button left quickPlayURL %q", aButton.quickPlayURL)
	}
	buttonView.Key(0, ui.KeyEnter)
	if aButton.quickPlayError == "" {
		t.Fatal("Enter after the Paste button did not reach submit")
	}

	// A field the user deliberately took keeps the focus when the window
	// leaves and comes back (minimize/hide then show): AutoFocus runs for the
	// mount only, so re-activation must not pull the focus away from it.
	aKeep := newApp()
	aKeep.settings.language = "简体中文"
	keep := newUITester(t, aKeep.quickPlayWindowView, 640, 700)
	keep.Frame()
	if err := keep.Click("User-Agent"); err != nil {
		t.Fatalf("focus User-Agent: %v", err)
	}
	keep.Type("A")
	if aKeep.quickPlayUA != "A" || aKeep.quickPlayURL != "" {
		t.Fatalf("typing after clicking User-Agent went to UA=%q URL=%q", aKeep.quickPlayUA, aKeep.quickPlayURL)
	}
	keep.SetFocused(false)
	keep.SetFocused(true)
	keep.Type("B")
	if aKeep.quickPlayUA != "AB" {
		t.Fatalf("typing after re-activation went to %q, want User-Agent", aKeep.quickPlayUA)
	}
	if aKeep.quickPlayURL != "" {
		t.Fatalf("re-activation typing reached the address: %q", aKeep.quickPlayURL)
	}

	// A window closed and opened again mounts anew, and the address takes the
	// focus again.
	reopened := newUITester(t, aKeep.quickPlayWindowView, 640, 700)
	reopened.Frame()
	reopened.Type("http://quick.example/reopened.m3u8")
	if aKeep.quickPlayURL != "http://quick.example/reopened.m3u8" {
		t.Fatalf("typing after reopen updated quickPlayURL to %q", aKeep.quickPlayURL)
	}

	// Switching tabs via keyboard (Click Local -> Left -> Right) must NOT let
	// remounting the Network tab steal focus from the segmented tab selector.
	aTab := newApp()
	aTab.settings.language = "简体中文"
	tabView := newUITester(t, aTab.quickPlayWindowView, 640, 700)
	tabView.Frame()
	if err := tabView.Click("本地播放"); err != nil {
		t.Fatalf("switch to local tab: %v", err)
	}
	if aTab.quickPlayTab != 1 {
		t.Fatalf("after clicking 本地播放, quickPlayTab = %d, want 1", aTab.quickPlayTab)
	}
	tabView.Key(0, ui.KeyLeft)
	tabView.Frame()
	if aTab.quickPlayTab != 0 {
		t.Fatalf("after Left from 本地播放, quickPlayTab = %d, want 0", aTab.quickPlayTab)
	}
	tabView.Key(0, ui.KeyRight)
	tabView.Frame()
	if aTab.quickPlayTab != 1 {
		t.Fatalf("after Right from 网络播放, quickPlayTab = %d, want 1 (AutoFocus stole focus from segmented control)", aTab.quickPlayTab)
	}
}

// TestQuickPlayHistoryTruncatedTooltips proves a long history title and its
// redacted address are cut with an ellipsis and show whole in a tooltip on
// hover, while short ones are left alone.
func TestQuickPlayHistoryTruncatedTooltips(t *testing.T) {
	longName := strings.Repeat("超长频道名称", 12)
	longURL := "http://quick.example/" + strings.Repeat("long-path-segment/", 12) + "live.m3u8"
	shortName := "短频道"
	shortURL := "http://q.example/1.m3u8"
	if got := redactDisplayURL(longURL); got != longURL {
		t.Fatalf("long URL is redacted (%q), pick one without credentials", got)
	}

	a := newApp()
	a.settings.language = "简体中文"
	a.quickPlayHistory = []quickPlayRecord{
		{ID: "qp-long", Name: longName, URL: longURL},
		{ID: "qp-short", Name: shortName, URL: shortURL},
	}
	probes := captureQuickPlayRowTexts(t)
	tt := newUITester(t, a.quickPlayWindowView, 640, 700)
	tt.Frame()

	long, ok := probes[longName]
	if !ok {
		t.Fatalf("long history row not rendered: %v", probes)
	}
	if !long.nameCut.Peek() {
		t.Fatalf("long history title %q is not Truncated", longName)
	}
	if !long.urlCut.Peek() {
		t.Fatalf("long history address %q is not Truncated", longURL)
	}
	short, ok := probes[shortName]
	if !ok {
		t.Fatalf("short history row not rendered: %v", probes)
	}
	if short.nameCut.Peek() || short.urlCut.Peek() {
		t.Fatalf("short history row reports truncated (name=%v url=%v)", short.nameCut.Peek(), short.urlCut.Peek())
	}

	// The cut title and address show whole in their tooltip on hover.
	beforeName, beforeURL := textCount(tt, longName), textCount(tt, longURL)
	tt.MoveTo(long.name.Bounds().Center())
	tt.Advance(time.Second)
	if got := textCount(tt, longName); got != beforeName+1 {
		t.Fatalf("hovering the cut title shows %d texts, want %d (tooltip)", got, beforeName+1)
	}
	tt.MoveTo(short.url.Bounds().Center())
	tt.Advance(time.Second)
	beforeURL = textCount(tt, longURL)
	tt.MoveTo(long.url.Bounds().Center())
	tt.Advance(time.Second)
	if got := textCount(tt, longURL); got != beforeURL+1 {
		t.Fatalf("hovering the cut address shows %d texts, want %d (tooltip)", got, beforeURL+1)
	}

	// A short, fitting row shows no tooltip.
	before := textCount(tt, shortURL)
	tt.MoveTo(short.url.Bounds().Center())
	tt.Advance(time.Second)
	if got := textCount(tt, shortURL); got != before {
		t.Fatalf("hovering the fitting address shows %d texts, want %d (no tooltip)", got, before)
	}
}

// TestScanResultHoverEscapeNotIntercepted proves hovering a truncated scan hit
// cell never spawns a tooltip that steals the first Escape press from closing a
// completed scan modal or cancelling a running standalone scanner.
func TestScanResultHoverEscapeNotIntercepted(t *testing.T) {
	longName := strings.Repeat("超长扫描频道", 12)
	longURL := "http://scan.example/" + strings.Repeat("long-path-segment/", 12) + "live.m3u8"
	shortName := "短频道"
	shortURL := "http://s.example/1.m3u8"

	// 1. Completed fallback scan modal: hover truncated name -> single Escape closes modal.
	aModal := newApp()
	aModal.settings.language = "简体中文"
	aModal.scanModalOpen = true
	aModal.scanTemplate = "http://scan.example/ch(1-2).m3u8"
	aModal.scanPhase = scan.PhaseCompleted
	aModal.scanTotal = 2
	aModal.scanCompleted = 2
	aModal.scanFound = 2
	aModal.scanResults = []scan.Result{
		{
			Candidate: scan.Candidate{Index: 0, Name: shortName, URL: shortURL},
			Reachable: true,
			Meta:      scan.ProbeMetadata{Codec: "h264", DPI: "1080P"},
		},
		{
			Candidate: scan.Candidate{Index: 1, Name: longName, URL: longURL},
			Reachable: true,
			Meta:      scan.ProbeMetadata{Codec: "h264", DPI: "1080P"},
		},
	}
	modalProbes := captureScanRowTexts(t)
	ttModal := newUITester(t, aModal.mountWindowUI(windowMain, aModal.mountScanModal), 1080, 720)
	ttModal.Frame()

	longModal, ok := modalProbes[1]
	if !ok {
		t.Fatalf("long scan row not rendered in modal: %v", modalProbes)
	}
	if !longModal.nameCut.Peek() {
		t.Fatalf("long scan channel name %q is not Truncated", longName)
	}
	beforeName := textCount(ttModal, longName)
	ttModal.MoveTo(longModal.name.Bounds().Center())
	ttModal.Advance(time.Second)
	if got := textCount(ttModal, longName); got != beforeName {
		t.Fatalf("hovering truncated scan name spawned tooltip (%d texts, want %d)", got, beforeName)
	}
	ttModal.Key(0, ui.KeyEscape)
	ttModal.Frame()
	if aModal.scanModalOpen {
		t.Fatal("single Escape after hovering truncated scan result did not close completed scan modal")
	}

	// 2. Running standalone scanner: hover truncated name -> single Escape cancels scan.
	aRun := newApp()
	aRun.settings.language = "简体中文"
	aRun.scanTemplate = "http://scan.example/ch(1-2).m3u8"
	aRun.scanRunning = true
	aRun.scanPhase = scan.PhaseRunning
	aRun.scanTotal = 2
	aRun.scanCompleted = 1
	aRun.scanFound = 1
	cancelled := false
	aRun.scanCancel = func() { cancelled = true }
	aRun.scanResults = []scan.Result{
		{
			Candidate: scan.Candidate{Index: 1, Name: longName, URL: longURL},
			Reachable: true,
			Meta:      scan.ProbeMetadata{Codec: "h264", DPI: "1080P"},
		},
	}
	runProbes := captureScanRowTexts(t)
	ttRun := newUITester(t, aRun.scanWindowView, 900, 600)
	ttRun.Frame()

	longRun, ok := runProbes[1]
	if !ok {
		t.Fatalf("long scan row not rendered in standalone scanner: %v", runProbes)
	}
	if !longRun.nameCut.Peek() {
		t.Fatalf("long scan channel name %q is not Truncated in standalone scanner", longName)
	}
	ttRun.MoveTo(longRun.name.Bounds().Center())
	ttRun.Advance(time.Second)
	ttRun.Key(0, ui.KeyEscape)
	ttRun.Frame()
	if !cancelled {
		t.Fatal("single Escape after hovering truncated scan result did not cancel running standalone scanner")
	}
}

// TestQuickPlayHistorySearchEscapeClearsFirst proves the history filter takes
// Escape to clear its non-empty query before the window's Escape closes it: the
// first Escape empties the filter, and only a later one closes the window.
func TestQuickPlayHistorySearchEscapeClearsFirst(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.quickPlayHistory = []quickPlayRecord{
		{ID: "qp-1", Name: "综合频道", URL: "http://quick.example/1.m3u8"},
	}
	a.setWindowHooks(windowHooks{closeQuick: func() { t.Error("Escape closed the window before clearing the filter") }})
	tt := newUITester(t, a.quickPlayWindowView, 640, 700)
	tt.Frame()
	if err := tt.Click("搜索播放历史"); err != nil {
		t.Fatalf("focus history search: %v", err)
	}
	tt.Type("综合")
	if a.quickPlayHistQuery != "综合" {
		t.Fatalf("typed history query = %q", a.quickPlayHistQuery)
	}
	tt.Key(0, ui.KeyEscape)
	if a.quickPlayHistQuery != "" {
		t.Fatalf("first Escape left the query %q, want cleared", a.quickPlayHistQuery)
	}
	if !tt.HasText("综合频道") {
		t.Fatalf("cleared filter did not restore the history row, texts=%q", tt.Texts())
	}
}

// TestScanModalEscapeStillClosesIdleTool proves a plain Escape in the idle
// scanner modal still dismisses it: the scanner has no filter field that would
// take Escape first.
func TestScanModalEscapeStillClosesIdleTool(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.scanModalOpen = true
	a.scanTemplate = "http://scan.example/ch(1-2).m3u8"
	tt := newUITester(t, a.mountWindowUI(windowMain, a.mountScanModal), 1080, 720)
	tt.Frame()
	if !tt.HasText("扫源工具") {
		t.Fatalf("scan modal did not open, texts=%q", tt.Texts())
	}
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if a.scanModalOpen {
		t.Fatal("Escape did not dismiss the idle scanner modal")
	}
	tt.Advance(600 * time.Millisecond)
	if tt.HasText("开始扫描") {
		t.Fatalf("scan modal content stayed mounted after Escape, texts=%q", tt.Texts())
	}
}

func TestScanMulticastProxyDefaultsDirectAndHonorsExplicitChoice(t *testing.T) {
	a := newApp()
	a.settings.language = "en"
	a.settings.useCustomProxy = true
	a.settings.customProxyType = "HTTP"
	a.settings.customProxyAddr = "127.0.0.1:7890"
	a.settings.useSystemHTTPProxy = true

	// Multicast/LAN templates default to direct (no proxy) when no explicit proxy is chosen.
	for _, tpl := range []string{"rtp://239.0.0.(1-2):5140", "udp://239.0.0.(1-2):5140"} {
		if got := a.scanEffectiveProxyChoice(tpl); got != proxyChoiceDirect {
			t.Fatalf("scanEffectiveProxyChoice(%q) = %q, want %q", tpl, got, proxyChoiceDirect)
		}
		proxyURL, disableSys, err := a.resolveScanProxyPolicy(tpl)
		if err != nil || proxyURL != "" || !disableSys {
			t.Fatalf("resolveScanProxyPolicy(%q) = (%q, %v, %v), want (\"\", true, nil)", tpl, proxyURL, disableSys, err)
		}
	}

	// HTTP templates continue to follow the global proxy by default.
	if got := a.scanEffectiveProxyChoice("http://example.com/ch(1-2).m3u8"); got != "" {
		t.Fatalf("scanEffectiveProxyChoice(http) = %q, want \"\"", got)
	}
	if proxyURL, _, err := a.resolveScanProxyPolicy("http://example.com/ch(1-2).m3u8"); err != nil || proxyURL == "" {
		t.Fatalf("resolveScanProxyPolicy(http) = (%q, %v), want global proxy", proxyURL, err)
	}

	// Once the user explicitly chooses global proxy in the scan modal, it is honored even for rtp://.
	a.setScanProxyChoice("")
	if got := a.scanEffectiveProxyChoice("rtp://239.0.0.(1-2):5140"); got != "" {
		t.Fatalf("explicit choice overridden for rtp://: got %q, want \"\"", got)
	}
	if proxyURL, _, err := a.resolveScanProxyPolicy("rtp://239.0.0.(1-2):5140"); err != nil || proxyURL == "" {
		t.Fatalf("resolveScanProxyPolicy(rtp) with explicit global proxy = (%q, %v), want global proxy", proxyURL, err)
	}
}

func TestFormatScanRunErrorLocalized(t *testing.T) {
	got := formatScanRunError("en", &scan.ConfigurationError{
		Detail: "proxy routing is not supported for rtp scan streams",
	})
	if !strings.Contains(got, "Proxy configuration error:") || !strings.Contains(got, "rtp://") {
		t.Fatalf("formatScanRunError(en, unsupported proxy scheme) = %q", got)
	}
	gotInvalid := formatScanRunError("en", &scan.ConfigurationError{
		Detail: "invalid scan proxy: bad port",
	})
	if !strings.Contains(gotInvalid, "Invalid proxy configuration:") || !strings.Contains(gotInvalid, "bad port") {
		t.Fatalf("formatScanRunError(en, invalid proxy) = %q", gotInvalid)
	}
	gotUA := formatScanRunError("简体中文", &scan.ConfigurationError{
		Reason: scan.ConfigurationReasonInvalidUserAgent,
		Detail: "invalid scan user agent: RANDOM(0) count must be positive",
	})
	if strings.Contains(gotUA, "代理配置错误") || strings.Contains(gotUA, "代理配置无效") {
		t.Fatalf("formatScanRunError(zh-Hans, invalid UA) mislabeled as proxy error: %q", gotUA)
	}
	if !strings.Contains(gotUA, "User-Agent") || !strings.Contains(gotUA, "表达式错误：") {
		t.Fatalf("formatScanRunError(zh-Hans, invalid UA) = %q, want User-Agent expression error", gotUA)
	}
	gotOther := formatScanRunError("简体中文", &scan.ConfigurationError{
		Reason: scan.ConfigurationReasonInvalidConcurrency,
		Detail: "scan concurrency must be between 1 and 99 (got 0)",
	})
	if strings.Contains(gotOther, "代理配置错误") {
		t.Fatalf("formatScanRunError(zh-Hans, invalid concurrency) mislabeled as proxy error: %q", gotOther)
	}
}

func TestScanInvalidUserAgentErrorNotMislabeledAsProxy(t *testing.T) {
	a := newApp()
	a.settings.language = "简体中文"
	a.setScanProxyChoice(proxyChoiceDirect)
	a.scanCustomUA = "RANDOM(0)"
	a.scanTemplate = "http://127.0.0.1:1/ch(1-2).m3u8"

	a.startScanTool()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		scanStateMu.Lock()
		running := a.scanRunning
		errMsg := a.scanErr
		scanStateMu.Unlock()
		if !running {
			if errMsg == "" {
				t.Fatal("expected invalid User-Agent error for RANDOM(0), got empty scanErr")
			}
			if strings.Contains(errMsg, "代理配置错误") || strings.Contains(errMsg, "代理配置无效") {
				t.Fatalf("invalid User-Agent scan error mislabeled as proxy error: %q", errMsg)
			}
			if !strings.Contains(errMsg, "User-Agent") || !strings.Contains(errMsg, "表达式错误：") {
				t.Fatalf("scanErr = %q, want User-Agent expression error", errMsg)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("timed out waiting for scan with RANDOM(0) User-Agent to fail")
}
