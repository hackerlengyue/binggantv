package preview

import (
	"context"
	"image/color"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Round 58 Codex sign-off fixes: a cancelled queued preview job must not block
// an immediate retry for the same channel key, and custom-logo filenames for
// names containing path/special characters must be written and looked up
// through one collision-resistant mapping.

// TestRound58CodexCanceledPendingJobDoesNotBlockRetry reproduces the defect:
// the only capture slot is busy, a queued job for key "retry" is cancelled by
// its requester context, and an immediate fresh request for the same key used
// to be dropped because the dead queued job still held the in-flight marker.
func TestRound58CodexCanceledPendingJobDoesNotBlockRetry(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixtures")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	startedRun := filepath.Join(dir, "started-run")
	release := filepath.Join(dir, "release")
	retryCount := filepath.Join(dir, "retry-count")
	sample := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 320, 180, color.RGBA{R: 30, G: 120, B: 210, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *urlrun*)\n" +
		"    printf x > " + posixShellQuote(startedRun) + "\n" +
		"    while [ ! -f " + posixShellQuote(release) + " ]; do sleep 0.02; done\n" +
		"    ;;\n" +
		"  *urlretry*) printf x >> " + posixShellQuote(retryCount) + " ;;\n" +
		"esac\n" +
		"for last; do :; done\n" +
		"cp " + posixShellQuote(sample) + " \"$last\"\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, fakeFF, 1, 30*time.Second)
	defer mgr.CancelAll()

	// The single concurrency slot is held by a blocker capture.
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "runner", StreamURL: "http://example.test/urlrun.ts", Force: true,
	}, nil)
	af58WaitForFile(t, startedRun)

	// The retry key is queued behind the blocker with a cancelable requester
	// context (the view that asked for it goes away).
	queuedCtx, cancelQueued := context.WithCancel(context.Background())
	defer cancelQueued()
	var cancelledCallbacks atomic.Int32
	mgr.RequestThumbnail(queuedCtx, ThumbnailRequest{
		Key: "retry", StreamURL: "http://example.test/urlretry-old.ts", Force: true,
	}, func(ThumbnailResult) { cancelledCallbacks.Add(1) })

	mgr.mu.Lock()
	queuedLen := len(mgr.pending)
	_, queuedInFlight := mgr.inFlight["retry"]
	mgr.mu.Unlock()
	if queuedLen != 1 || !queuedInFlight {
		t.Fatalf("setup: pending=%d inFlight[retry]=%v, want 1 queued job holding the key", queuedLen, queuedInFlight)
	}

	cancelQueued()

	// Immediate retry for the same key while the dead job is still queued.
	retryDone := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "retry", StreamURL: "http://example.test/urlretry.ts", Force: true,
	}, func(res ThumbnailResult) { retryDone <- res })

	mgr.mu.Lock()
	queuedLen = len(mgr.pending)
	var replaced *thumbJob
	if queuedLen > 0 {
		replaced = mgr.pending[0]
	}
	mgr.mu.Unlock()
	if queuedLen != 1 || replaced == nil {
		t.Fatalf("retry was dropped: pending=%d, want exactly the replacement job", queuedLen)
	}
	if replaced.key != "retry" || replaced.req.StreamURL != "http://example.test/urlretry.ts" {
		t.Fatalf("queued job not replaced in place: key=%q url=%q", replaced.key, replaced.req.StreamURL)
	}
	if replaced.parentCtx.Err() != nil {
		t.Fatal("replacement job kept the cancelled requester context")
	}

	// Free the slot: the replacement job must run and the dead one must not.
	if err := os.WriteFile(release, []byte("go"), 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-retryDone:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("retry capture failed: %+v", res)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("retry capture never ran after a slot freed")
	}
	af58WaitUntil(t, 5*time.Second, "the manager to drain", func() bool {
		keys, active := af58InFlight(mgr)
		return keys == 0 && active == 0
	})
	if got := cancelledCallbacks.Load(); got != 0 {
		t.Fatalf("cancelled queued job fired %d callbacks, want 0", got)
	}
	raw, err := os.ReadFile(retryCount)
	if err != nil {
		t.Fatalf("retry FFmpeg never ran: %v", err)
	}
	if got := len(raw); got != 1 {
		t.Fatalf("retry FFmpeg ran %d times, want exactly 1", got)
	}
	assertRound56NoTempFiles(t, cacheDir)
}

// TestRound58CodexCancelAllReleasesQueuedKeys verifies CancelAll drops queued
// jobs together with their in-flight markers so an immediate retry schedules
// right away instead of being treated as a duplicate.
func TestRound58CodexCancelAllReleasesQueuedKeys(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX shell fixtures")
	}
	dir := t.TempDir()
	cacheDir := filepath.Join(dir, "thumbs")
	startedBlock := filepath.Join(dir, "started-block")
	release := filepath.Join(dir, "release")
	ranRetry := filepath.Join(dir, "ran-retry")
	sample := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(sample, makeRound54JPEGBytes(t, 64, 36, color.RGBA{R: 200, G: 60, B: 40, A: 255}), 0o644); err != nil {
		t.Fatal(err)
	}

	fakeFF := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\n" +
		"case \"$*\" in\n" +
		"  *urlblock*)\n" +
		"    printf x > " + posixShellQuote(startedBlock) + "\n" +
		"    while [ ! -f " + posixShellQuote(release) + " ]; do sleep 0.02; done\n" +
		"    ;;\n" +
		"  *urlretry2*) printf x > " + posixShellQuote(ranRetry) + " ;;\n" +
		"esac\n" +
		"for last; do :; done\n" +
		"cp " + posixShellQuote(sample) + " \"$last\"\n"
	if err := os.WriteFile(fakeFF, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(cacheDir, fakeFF, 1, 30*time.Second)
	defer mgr.CancelAll()

	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "blocker", StreamURL: "http://example.test/urlblock.ts", Force: true,
	}, nil)
	af58WaitForFile(t, startedBlock)

	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "retry2", StreamURL: "http://example.test/urlretry2.ts", Force: true,
	}, nil)
	mgr.mu.Lock()
	queuedLen := len(mgr.pending)
	_, queuedInFlight := mgr.inFlight["retry2"]
	mgr.mu.Unlock()
	if queuedLen != 1 || !queuedInFlight {
		t.Fatalf("setup: pending=%d inFlight[retry2]=%v, want 1 queued job", queuedLen, queuedInFlight)
	}

	mgr.CancelAll()
	mgr.mu.Lock()
	queuedLen = len(mgr.pending)
	_, retryStillMarked := mgr.inFlight["retry2"]
	mgr.mu.Unlock()
	// The running blocker keeps its marker until its goroutine observes the
	// cancellation, but the queued key must be released synchronously.
	if queuedLen != 0 || retryStillMarked {
		t.Fatalf("CancelAll left the queued key behind: pending=%d inFlight[retry2]=%v", queuedLen, retryStillMarked)
	}

	// The queued key must be immediately schedulable again.
	retryDone := make(chan ThumbnailResult, 1)
	mgr.RequestThumbnail(context.Background(), ThumbnailRequest{
		Key: "retry2", StreamURL: "http://example.test/urlretry2.ts", Force: true,
	}, func(res ThumbnailResult) { retryDone <- res })
	select {
	case res := <-retryDone:
		if res.Err != nil || res.Image == nil {
			t.Fatalf("retry after CancelAll failed: %+v", res)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("retry after CancelAll never ran")
	}
	af58WaitForFile(t, ranRetry)
	assertRound56NoTempFiles(t, cacheDir)
}

// TestRound58CodexCustomLogoSpecialNamesResolveIndependently covers imported
// logos for names containing "/" (which previously wrote a sanitized filename
// that the resolver could never look up) and proves that distinct names no
// longer collapse onto the same file.
func TestRound58CodexCustomLogoSpecialNamesResolveIndependently(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")
	slashSrc := writeLogoPNG(t, dir, "slash-src.png", 12, 12)
	underscoreSrc := writeLogoPNG(t, dir, "underscore-src.png", 20, 20)

	savedSlash, err := ImportChannelLogo("News/Local", slashSrc, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(News/Local): %v", err)
	}
	savedUnderscore, err := ImportChannelLogo("News_Local", underscoreSrc, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(News_Local): %v", err)
	}
	if savedSlash == savedUnderscore {
		t.Fatalf("News/Local and News_Local collided on the same file %q", savedSlash)
	}
	if filepath.Dir(savedSlash) != destDir || filepath.Dir(savedUnderscore) != destDir {
		t.Fatalf("imports escaped destDir: %q, %q", savedSlash, savedUnderscore)
	}
	if base := filepath.Base(savedSlash); strings.ContainsAny(base, `/\`) {
		t.Fatalf("imported basename still contains a path separator: %q", base)
	}

	res := NewLogoResolver(destDir)
	if got := res.ResolvePath("News/Local", false); got != savedSlash {
		t.Fatalf("ResolvePath(News/Local) = %q, want %q", got, savedSlash)
	}
	if got := res.ResolvePath("News_Local", false); got != savedUnderscore {
		t.Fatalf("ResolvePath(News_Local) = %q, want %q", got, savedUnderscore)
	}
	imgSlash, ok := res.ResolveImage("News/Local", false)
	if !ok || imgSlash.Bounds().Dx() != 12 {
		t.Fatalf("ResolveImage(News/Local) = (%v, %v), want the 12px logo", imgSlash, ok)
	}
	imgUnderscore, ok := res.ResolveImage("News_Local", false)
	if !ok || imgUnderscore.Bounds().Dx() != 20 {
		t.Fatalf("ResolveImage(News_Local) = (%v, %v), want the 20px logo", imgUnderscore, ok)
	}

	// "A/B" vs "A_B" is the second collision pair named in the audit.
	aSlash, err := ImportChannelLogo("A/B", slashSrc, destDir)
	if err != nil {
		t.Fatal(err)
	}
	aUnderscore, err := ImportChannelLogo("A_B", underscoreSrc, destDir)
	if err != nil {
		t.Fatal(err)
	}
	if aSlash == aUnderscore {
		t.Fatalf("A/B and A_B collided on %q", aSlash)
	}
	res.Reload()
	if got := res.ResolvePath("A/B", false); got != aSlash {
		t.Fatalf("ResolvePath(A/B) = %q, want %q", got, aSlash)
	}
	if got := res.ResolvePath("A_B", false); got != aUnderscore {
		t.Fatalf("ResolvePath(A_B) = %q, want %q", got, aUnderscore)
	}

	// Deleting one logo must not remove the other.
	if err := DeleteCustomChannelLogo("News/Local", destDir); err != nil {
		t.Fatalf("DeleteCustomChannelLogo(News/Local): %v", err)
	}
	res.Reload()
	if _, statErr := os.Stat(savedSlash); !os.IsNotExist(statErr) {
		t.Fatalf("deleted logo still on disk: %v", statErr)
	}
	if _, ok := res.ResolveImage("News/Local", false); ok {
		t.Fatal("deleted logo still resolves")
	}
	if img, ok := res.ResolveImage("News_Local", false); !ok || img.Bounds().Dx() != 20 {
		t.Fatal("deleting News/Local also removed the unrelated News_Local logo")
	}

	// Re-import overwrites the same deterministic filename.
	savedSlash2, err := ImportChannelLogo("News/Local", underscoreSrc, destDir)
	if err != nil {
		t.Fatal(err)
	}
	if savedSlash2 != savedSlash {
		t.Fatalf("re-import moved the logo: %q, want %q", savedSlash2, savedSlash)
	}
	res.Reload()
	img, ok := res.ResolveImage("News/Local", false)
	if !ok || img.Bounds().Dx() != 20 {
		t.Fatalf("re-imported logo not visible after Reload: ok=%v", ok)
	}
	assertRound56NoTempFiles(t, destDir)
}

// TestRound58CodexCustomLogoStemStability pins the shared mapping: simple names
// keep their legacy filename, unsafe names hash deterministically, and dot-only
// names never collapse onto the legacy "channel" placeholder.
func TestRound58CodexCustomLogoStemStability(t *testing.T) {
	if got := customLogoStem(NormalizeLogoKey("CCTV-1 HD")); got != "cctv1" {
		t.Fatalf("customLogoStem(CCTV-1 HD) = %q, want legacy %q", got, "cctv1")
	}
	slash := customLogoStem(NormalizeLogoKey("News/Local"))
	underscore := customLogoStem(NormalizeLogoKey("News_Local"))
	if slash == underscore {
		t.Fatalf("customLogoStem collapsed distinct names onto %q", slash)
	}
	if !isCustomLogoHashStem(slash) {
		t.Fatalf("customLogoStem(News/Local) = %q, want a hash stem", slash)
	}
	if got := customLogoStem(NormalizeLogoKey("News/Local")); got != slash {
		t.Fatalf("customLogoStem is not deterministic: %q vs %q", got, slash)
	}
	if got := customLogoStem(".."); !isCustomLogoHashStem(got) {
		t.Fatalf("customLogoStem(..) = %q, want a hash stem", got)
	}
	if got := customLogoStem("."); !isCustomLogoHashStem(got) {
		t.Fatalf("customLogoStem(.) = %q, want a hash stem", got)
	}
	if got := customLogoStem(".."); got == customLogoStem("...") {
		t.Fatalf("dot-only keys collapsed onto %q", got)
	}
	if got := customLogoStem("channel"); got != "channel" {
		t.Fatalf("customLogoStem(channel) = %q, want the plain legacy stem %q", got, "channel")
	}
	if got := customLogoStem("CCTV"); !isCustomLogoHashStem(got) {
		t.Fatalf("customLogoStem(CCTV) = %q, want a hash stem (uppercase must not fold onto cctv)", got)
	}
	if got := customLogoStem(NormalizeLogoKey("Café")); !isCustomLogoHashStem(got) {
		t.Fatalf("customLogoStem(non-ASCII) = %q, want a hash stem", got)
	}
	if got := customLogoStem(NormalizeLogoKey("../../evil")); got == "channel" || !isCustomLogoHashStem(got) {
		t.Fatalf("customLogoStem(../../evil) = %q, want a hash stem", got)
	}
	long := strings.Repeat("频道", maxLegacyLogoStemRunes)
	if got := customLogoStem(long); !isCustomLogoHashStem(got) {
		t.Fatalf("customLogoStem(over-long) = %q, want a hash stem", got)
	}
}

// TestRound58CodexDotOnlyLogoDoesNotOverwriteChannelName reproduces the P2:
// ".." used to sanitize to the same "channel.png" stem as a channel literally
// named "channel", so importing or deleting one destroyed the other. Dot-only
// keys now hash while "channel" keeps its plain legacy filename.
func TestRound58CodexDotOnlyLogoDoesNotOverwriteChannelName(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")
	dotSrc := writeLogoPNG(t, dir, "dot-src.png", 12, 16)
	channelSrc := writeLogoPNG(t, dir, "channel-src.png", 20, 24)

	dotSaved, err := ImportChannelLogo("..", dotSrc, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(..): %v", err)
	}
	channelSaved, err := ImportChannelLogo("channel", channelSrc, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(channel): %v", err)
	}
	if dotSaved == channelSaved {
		t.Fatalf(".. and channel collided on the same file %q", dotSaved)
	}
	if want := filepath.Join(destDir, "channel.png"); channelSaved != want {
		t.Fatalf("channel saved as %q, want the plain legacy %q", channelSaved, want)
	}
	if stem := strings.TrimSuffix(filepath.Base(dotSaved), ".png"); !isCustomLogoHashStem(stem) {
		t.Fatalf(".. saved as %q, want a hash stem", stem)
	}

	res := NewLogoResolver(destDir)
	if img, ok := res.ResolveImage("..", false); !ok || img.Bounds().Dx() != 12 {
		t.Fatalf("ResolveImage(..) = (%v, %v), want the 12px dot-only logo", img, ok)
	}
	if img, ok := res.ResolveImage("channel", false); !ok || img.Bounds().Dx() != 20 {
		t.Fatalf("ResolveImage(channel) = (%v, %v), want the 20px channel logo", img, ok)
	}

	// Deleting ".." must leave the real "channel" logo alone.
	if err := DeleteCustomChannelLogo("..", destDir); err != nil {
		t.Fatalf("DeleteCustomChannelLogo(..): %v", err)
	}
	res.Reload()
	if _, statErr := os.Stat(dotSaved); !os.IsNotExist(statErr) {
		t.Fatalf("dot-only logo still on disk after delete: %v", statErr)
	}
	if _, ok := res.ResolveImage("..", false); ok {
		t.Fatal("deleted dot-only logo still resolves")
	}
	if img, ok := res.ResolveImage("channel", false); !ok || img.Bounds().Dx() != 20 {
		t.Fatal("deleting .. also removed the channel logo")
	}

	// Re-import ".." and delete "channel": the dot-only logo must survive.
	if _, err := ImportChannelLogo("..", dotSrc, destDir); err != nil {
		t.Fatalf("re-import(..): %v", err)
	}
	res.Reload()
	if err := DeleteCustomChannelLogo("channel", destDir); err != nil {
		t.Fatalf("DeleteCustomChannelLogo(channel): %v", err)
	}
	res.Reload()
	if _, statErr := os.Stat(channelSaved); !os.IsNotExist(statErr) {
		t.Fatalf("channel logo still on disk after delete: %v", statErr)
	}
	if img, ok := res.ResolveImage("..", false); !ok || img.Bounds().Dx() != 12 {
		t.Fatal("deleting channel also removed the dot-only logo")
	}
	if _, ok := res.ResolveImage("channel", false); ok {
		t.Fatal("deleted channel logo still resolves")
	}
	assertRound56NoTempFiles(t, destDir)
}

// TestRound58CodexUnicodeLogoKeysStayDistinct reproduces the macOS alias bug:
// composed "Café" (U+00E9) and decomposed "Cafe" + U+0301 render identically,
// and HFS+/APFS compare filenames normalization-insensitively, so the second
// import used to silently overwrite the first. Non-ASCII keys now hash their
// exact bytes, keeping both logos separate and independently resolvable.
func TestRound58CodexUnicodeLogoKeysStayDistinct(t *testing.T) {
	composed := "Café"
	decomposed := "Café"
	if composed == decomposed {
		t.Fatal("fixtures are identical; the test would prove nothing")
	}
	composedKey := NormalizeLogoKey(composed)
	decomposedKey := NormalizeLogoKey(decomposed)
	if composedKey == decomposedKey {
		t.Fatalf("normalization collapsed NFC and NFD keys to %q", composedKey)
	}
	composedStem := customLogoStem(composedKey)
	decomposedStem := customLogoStem(decomposedKey)
	if composedStem == decomposedStem {
		t.Fatalf("NFC and NFD keys collapsed onto stem %q", composedStem)
	}
	if !isCustomLogoHashStem(composedStem) || !isCustomLogoHashStem(decomposedStem) {
		t.Fatalf("stems = %q, %q, want hash stems", composedStem, decomposedStem)
	}

	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")
	composedSrc := writeLogoPNG(t, dir, "composed-src.png", 14, 14)
	decomposedSrc := writeLogoPNG(t, dir, "decomposed-src.png", 22, 22)

	composedSaved, err := ImportChannelLogo(composed, composedSrc, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(composed): %v", err)
	}
	decomposedSaved, err := ImportChannelLogo(decomposed, decomposedSrc, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(decomposed): %v", err)
	}
	if composedSaved == decomposedSaved {
		t.Fatalf("NFC and NFD names collided on the same file %q", composedSaved)
	}
	for _, p := range []string{composedSaved, decomposedSaved} {
		if _, statErr := os.Stat(p); statErr != nil {
			t.Fatalf("imported logo missing at %q: %v", p, statErr)
		}
	}

	res := NewLogoResolver(destDir)
	if img, ok := res.ResolveImage(composed, false); !ok || img.Bounds().Dx() != 14 {
		t.Fatalf("ResolveImage(composed) = (%v, %v), want the 14px logo (decomposed import overwrote it?)", img, ok)
	}
	if img, ok := res.ResolveImage(decomposed, false); !ok || img.Bounds().Dx() != 22 {
		t.Fatalf("ResolveImage(decomposed) = (%v, %v), want the 22px logo", img, ok)
	}

	// Deleting one form must not be able to delete the other.
	if err := DeleteCustomChannelLogo(composed, destDir); err != nil {
		t.Fatalf("DeleteCustomChannelLogo(composed): %v", err)
	}
	res.Reload()
	if _, statErr := os.Stat(composedSaved); !os.IsNotExist(statErr) {
		t.Fatalf("composed logo still on disk after delete: %v", statErr)
	}
	if _, ok := res.ResolveImage(composed, false); ok {
		t.Fatal("deleted composed logo still resolves")
	}
	if img, ok := res.ResolveImage(decomposed, false); !ok || img.Bounds().Dx() != 22 {
		t.Fatal("deleting the composed logo also removed the decomposed one")
	}
	assertRound56NoTempFiles(t, destDir)
}

// TestRound58CodexWindowsReservedDeviceNamesHash reproduces the P2: Windows
// resolves CON, PRN, AUX, NUL, COM1-COM9 and LPT1-LPT9 to devices in every
// directory, even with an extension appended, so a legacy "con.png" stem
// cannot be created there. Those keys (including a dotted suffix such as
// "con.hd", where Windows checks the part before the first '.') must map to
// the hashed filename form instead.
func TestRound58CodexWindowsReservedDeviceNamesHash(t *testing.T) {
	reserved := []string{
		"con", "prn", "aux", "nul",
		"com1", "com5", "com9", "lpt1", "lpt5", "lpt9",
		"con.hd", "nul.txt", "aux.", "prn.foo.bar", "com1.png",
	}
	for _, key := range reserved {
		if legacyLogoStemOK(key) {
			t.Errorf("legacyLogoStemOK(%q) = true, want false (Windows reserved device)", key)
		}
		stem := customLogoStem(key)
		if !isCustomLogoHashStem(stem) {
			t.Errorf("customLogoStem(%q) = %q, want a hash stem", key, stem)
		}
		if again := customLogoStem(key); again != stem {
			t.Errorf("customLogoStem(%q) is not deterministic: %q vs %q", key, again, stem)
		}
	}

	// Normalization strips spaces/hyphens/underscores and lowercases, so a
	// channel name spelled "C O N" still lands on the reserved "con" key.
	for _, name := range []string{"CON", "C O N", "c-o-n", "c_o_n", "Com1"} {
		if got := customLogoStem(NormalizeLogoKey(name)); !isCustomLogoHashStem(got) {
			t.Errorf("customLogoStem(NormalizeLogoKey(%q)) = %q, want a hash stem", name, got)
		}
	}

	// Near misses are not Windows device names and keep their legacy stem.
	for _, key := range []string{"console", "conin", "com0", "com10", "lpt0", "lpt10", "nic"} {
		if !legacyLogoStemOK(key) {
			t.Errorf("legacyLogoStemOK(%q) = false, want the legacy stem to survive", key)
		}
		if got := customLogoStem(key); got != key {
			t.Errorf("customLogoStem(%q) = %q, want the plain legacy stem", key, got)
		}
	}

	// Reserved names must be importable, resolvable and deletable independently.
	dir := t.TempDir()
	destDir := filepath.Join(dir, "logos")
	src := writeLogoPNG(t, dir, "reserved-src.png", 16, 18)
	conSaved, err := ImportChannelLogo("CON", src, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(CON): %v", err)
	}
	if base := filepath.Base(conSaved); base == "con.png" {
		t.Fatal("CON was stored as the Windows-unwritable con.png")
	}
	if stem := strings.TrimSuffix(filepath.Base(conSaved), ".png"); !isCustomLogoHashStem(stem) {
		t.Fatalf("CON saved as %q, want a hash stem", stem)
	}
	dotSaved, err := ImportChannelLogo("con.hd", src, destDir)
	if err != nil {
		t.Fatalf("ImportChannelLogo(con.hd): %v", err)
	}
	if conSaved == dotSaved {
		t.Fatalf("CON and con.hd collided on the same file %q", conSaved)
	}
	if stem := strings.TrimSuffix(filepath.Base(dotSaved), ".png"); !isCustomLogoHashStem(stem) {
		t.Fatalf("con.hd saved as %q, want a hash stem", stem)
	}

	res := NewLogoResolver(destDir)
	if got := res.ResolvePath("CON", false); got != conSaved {
		t.Fatalf("ResolvePath(CON) = %q, want %q", got, conSaved)
	}
	if got := res.ResolvePath("con.hd", false); got != dotSaved {
		t.Fatalf("ResolvePath(con.hd) = %q, want %q", got, dotSaved)
	}
	if img, ok := res.ResolveImage("CON", false); !ok || img.Bounds().Dx() != 16 {
		t.Fatalf("ResolveImage(CON) = (%v, %v), want the 16px logo", img, ok)
	}

	if err := DeleteCustomChannelLogo("con.hd", destDir); err != nil {
		t.Fatalf("DeleteCustomChannelLogo(con.hd): %v", err)
	}
	res.Reload()
	if _, statErr := os.Stat(dotSaved); !os.IsNotExist(statErr) {
		t.Fatalf("con.hd logo still on disk after delete: %v", statErr)
	}
	if img, ok := res.ResolveImage("CON", false); !ok || img.Bounds().Dx() != 16 {
		t.Fatal("deleting con.hd also removed the CON logo")
	}
	assertRound56NoTempFiles(t, destDir)
}
