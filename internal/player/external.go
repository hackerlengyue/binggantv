package player

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/regexp"
)

// ExternalPlayerKind identifies supported external desktop players (APTV Ch. 7.9).
type ExternalPlayerKind string

const (
	ExternalIINA   ExternalPlayerKind = "IINA"
	ExternalVLC    ExternalPlayerKind = "VLC"
	ExternalInfuse ExternalPlayerKind = "Infuse"
)

var (
	externalGOOS        = runtime.GOOS
	externalStat        = os.Stat
	externalLookPath    = exec.LookPath
	externalUserHomeDir = os.UserHomeDir
	externalGetenv      = os.Getenv

	// externalExecOutput runs a short-lived helper and captures what it printed.
	externalExecOutput = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}

	externalCommandProbe = func(name string, args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, name, args...).Run()
	}

	externalCommandRunner = func(name string, args ...string) error {
		if name == "open" {
			// macOS `open` exits immediately with status 0 on handoff or non-zero on failure.
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			out, err := externalExecOutput(ctx, name, args...)
			if err != nil {
				target := ""
				if len(args) > 0 {
					target = args[len(args)-1]
				}
				isRemote := isRemoteTarget(target)
				if !isRemote {
					for _, a := range args {
						if isRemoteTarget(a) {
							isRemote = true
							break
						}
					}
				}
				if isRemote {
					// Never echo raw stdout/stderr for remote or deep-link launches:
					// `open` can repeat raw, normalized, or query-encoded stream URLs
					// carrying passwords, tokens, or signed path segments.
					return fmt.Errorf("无法使用外部播放器打开 <流地址> (%w)", err)
				}
				// Local file failures stay readable, with any accidental credentials masked.
				msg := strings.TrimSpace(string(out))
				msg = scrubStreamSecrets(msg, target)
				if msg != "" {
					return fmt.Errorf("%s (%w)", msg, err)
				}
				return err
			}
			return nil
		}
		cmd := exec.Command(name, args...)
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() {
			_ = cmd.Wait()
		}()
		return nil
	}
)

var remoteStreamPrefixes = []string{
	"http://",
	"https://",
	"rtsp://",
	"rtsps://",
	"rtmp://",
	"rtmps://",
	"rtp://",
	"udp://",
	"mms://",
	"mmsh://",
	"mmst://",
	"srt://",
}

var externalDeepLinkPrefixes = []string{
	"iina://",
	"vlc://",
	"infuse://",
}

func isRemoteStreamURL(s string) bool {
	lower := strings.ToLower(s)
	for _, prefix := range remoteStreamPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isDeepLinkURL(s string) bool {
	lower := strings.ToLower(s)
	for _, prefix := range externalDeepLinkPrefixes {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func isRemoteTarget(s string) bool {
	return isRemoteStreamURL(s) || isDeepLinkURL(s)
}

func isLocalTarget(s string) bool {
	return !isRemoteTarget(s)
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func finalizeLocalPathFromFileURL(host, p, goos string) string {
	if strings.EqualFold(host, "localhost") {
		host = ""
	}
	if goos == "windows" {
		if host != "" {
			if len(host) == 2 && isASCIIAlpha(host[0]) && host[1] == ':' {
				p = host + p
			} else {
				return `\\` + host + strings.ReplaceAll(p, "/", `\`)
			}
		} else if len(p) >= 3 && p[0] == '/' && isASCIIAlpha(p[1]) && p[2] == ':' {
			p = p[1:]
		}
		return strings.ReplaceAll(p, "/", `\`)
	}
	if host != "" {
		return "//" + host + p
	}
	return p
}

func fileURLToLocalPath(raw, goos string) string {
	u, err := url.Parse(raw)
	if err != nil {
		rest := raw[len("file://"):]
		if len(rest) >= len("localhost/") && strings.EqualFold(rest[:len("localhost/")], "localhost/") {
			rest = rest[len("localhost"):]
		}
		return finalizeLocalPathFromFileURL("", rest, goos)
	}
	return finalizeLocalPathFromFileURL(u.Host, u.Path, goos)
}

var (
	// externalURLUserinfoRe matches "scheme://user:password@" in echoed text.
	externalURLUserinfoRe = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s@"']*@`)
	// externalBareUserinfoRe matches "user:pass@host" without a scheme in front
	// of it, as printed by helpers that echo only the authority part.
	externalBareUserinfoRe = regexp.MustCompile(`(^|[\s"'(=:,])[^/\s@"':]+:[^/\s@"']+@`)
	// externalQuerySecretRe matches query parameters that carry credentials.
	externalQuerySecretRe = regexp.MustCompile(`(?i)([?&][^&=\s]*(?:token|key|pass|pwd|secret|sig|auth|session|login|cred|hash)[^&=\s]*=)[^&\s]*`)
	// externalDeepLinkRe matches player deep-link URLs whose query/body can embed encoded credentials.
	externalDeepLinkRe = regexp.MustCompile(`(?i)\b(?:iina|vlc|infuse)://[^\s"']+`)
)

func extractDeepLinkInnerURL(raw string) string {
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "vlc://") {
		return raw[len("vlc://"):]
	}
	if u, err := url.Parse(raw); err == nil {
		if inner := u.Query().Get("url"); inner != "" {
			return inner
		}
	}
	return ""
}

// infusePlayURL builds Infuse's x-callback-url playback deep link (APTV Ch. 7.9).
// The stream URL is query-escaped so credentials or signed path segments cannot
// break out of the `url` parameter.
func infusePlayURL(target string) string {
	return "infuse://x-callback-url/play?url=" + url.QueryEscape(target)
}

// scrubStreamSecrets removes stream credentials from a helper's diagnostic text.
// A remote or deep-link target is redacted wholesale (including query-escaped
// forms); local paths stay readable, with any embedded "user:pass@" or
// credential-like query value still masked.
func scrubStreamSecrets(msg, target string) string {
	if target != "" && isRemoteTarget(target) {
		msg = strings.ReplaceAll(msg, target, "<流地址>")
		if escaped := url.QueryEscape(target); escaped != "" && escaped != target {
			msg = strings.ReplaceAll(msg, escaped, "<流地址>")
		}
		if isDeepLinkURL(target) {
			if inner := extractDeepLinkInnerURL(target); inner != "" {
				msg = strings.ReplaceAll(msg, inner, "<流地址>")
				if escInner := url.QueryEscape(inner); escInner != "" && escInner != inner {
					msg = strings.ReplaceAll(msg, escInner, "<流地址>")
				}
			}
		}
	}
	msg = externalDeepLinkRe.ReplaceAllString(msg, "<流地址>")
	msg = externalURLUserinfoRe.ReplaceAllString(msg, "$1***@")
	msg = externalBareUserinfoRe.ReplaceAllString(msg, "$1***@")
	return externalQuerySecretRe.ReplaceAllString(msg, "$1***")
}

// hasControlByte reports whether s carries CR, LF, NUL, TAB or any other C0/DEL
// byte. None belongs in a stream URL, and none is needed in a file name this
// app hands to a player.
func hasControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

// defuseLeadingDash stops a relative local path such as "-v" or
// "--extraintf=rc" from being parsed as an option by `open` or by the player.
// It prefixes the original relative spelling with "./" (or ".\" on Windows)
// instead of calling filepath.Abs, which lexically collapses ".." across symlinks.
func defuseLeadingDash(target, goos string) string {
	if !strings.HasPrefix(target, "-") {
		return target
	}
	if goos == "windows" {
		return `.\` + target
	}
	return "./" + target
}

func prepareExternalTarget(streamURL, goos string) (target string, isLocal bool, err error) {
	trimmed := strings.TrimSpace(streamURL)
	if trimmed == "" {
		return "", false, errors.New("当前没有可播放的流地址")
	}
	if isRemoteTarget(trimmed) {
		// Reject control bytes on the raw input BEFORE trimming so leading or
		// trailing \r/\n/\t/\x00 cannot bypass control-byte rejection.
		if hasControlByte(streamURL) {
			return "", false, errors.New("流地址包含非法控制字符")
		}
		return trimmed, false, nil
	}
	if hasControlByte(streamURL) {
		return "", false, errors.New("本地文件路径包含非法控制字符")
	}
	localPath := streamURL
	if len(streamURL) >= len("file://") && strings.EqualFold(streamURL[:len("file://")], "file://") {
		if localPath = fileURLToLocalPath(streamURL, goos); localPath == "" {
			localPath = streamURL
		}
	}
	if hasControlByte(localPath) {
		return "", false, errors.New("本地文件路径包含非法控制字符")
	}
	return defuseLeadingDash(localPath, goos), true, nil
}

func externalAppExists(path string) bool {
	info, err := externalStat(path)
	if err != nil {
		return false
	}
	return info == nil || info.IsDir()
}

func externalFileExists(path string) bool {
	info, err := externalStat(path)
	if err != nil {
		return false
	}
	return info == nil || !info.IsDir()
}

func joinWindowsPath(parts ...string) string {
	cleaned := make([]string, 0, len(parts))
	for i, part := range parts {
		p := strings.ReplaceAll(part, "/", `\`)
		if i == 0 {
			p = strings.TrimRight(p, `\`)
		} else {
			p = strings.Trim(p, `\`)
		}
		if p != "" {
			cleaned = append(cleaned, p)
		}
	}
	return strings.Join(cleaned, `\`)
}

func windowsVLCCandidates() []string {
	var raw []string
	if pf := strings.TrimSpace(externalGetenv("ProgramFiles")); pf != "" {
		raw = append(raw, joinWindowsPath(pf, "VideoLAN", "VLC", "vlc.exe"))
	}
	if pf86 := strings.TrimSpace(externalGetenv("ProgramFiles(x86)")); pf86 != "" {
		raw = append(raw, joinWindowsPath(pf86, "VideoLAN", "VLC", "vlc.exe"))
	}
	if localAppData := strings.TrimSpace(externalGetenv("LOCALAPPDATA")); localAppData != "" {
		raw = append(raw, joinWindowsPath(localAppData, "Programs", "VideoLAN", "VLC", "vlc.exe"))
	}
	raw = append(raw,
		`C:\Program Files\VideoLAN\VLC\vlc.exe`,
		`C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`,
	)

	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, candidate := range raw {
		key := strings.ToLower(candidate)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, candidate)
	}
	return out
}

func launchDarwinApp(appName, bundleName, target string, isLocal bool, deepLink func(string) string) error {
	systemApp := "/Applications/" + bundleName
	if externalAppExists(systemApp) {
		return externalCommandRunner("open", "-a", systemApp, target)
	}
	if home, err := externalUserHomeDir(); err == nil && home != "" {
		userApp := strings.TrimRight(home, "/") + "/Applications/" + bundleName
		if externalAppExists(userApp) {
			return externalCommandRunner("open", "-a", userApp, target)
		}
	}
	if err := externalCommandRunner("open", "-a", appName, target); err == nil {
		return nil
	} else if isLocal {
		return fmt.Errorf("当前系统未安装 %s，无法打开本地文件：%w", appName, err)
	}
	dl := target
	if !isDeepLinkURL(target) {
		dl = deepLink(target)
	}
	return externalCommandRunner("open", dl)
}

func launchWindowsVLC(target string) error {
	for _, bin := range []string{"vlc", "vlc.exe"} {
		if p, err := externalLookPath(bin); err == nil && p != "" {
			return externalCommandRunner(p, target)
		}
	}
	for _, candidate := range windowsVLCCandidates() {
		if externalFileExists(candidate) {
			return externalCommandRunner(candidate, target)
		}
	}
	return errors.New("当前系统未安装 VLC")
}

func launchUnixVLC(target string) error {
	if p, err := externalLookPath("vlc"); err == nil && p != "" {
		return externalCommandRunner(p, target)
	}
	if externalGOOS == "linux" {
		if fp, err := externalLookPath("flatpak"); err == nil && fp != "" {
			if err := externalCommandProbe(fp, "info", "org.videolan.VLC"); err == nil {
				return externalCommandRunner(fp, "run", "org.videolan.VLC", target)
			}
		}
	}
	return errors.New("当前系统未安装 VLC")
}

// LaunchExternalPlayer opens streamURL in IINA, VLC or Infuse on desktop platforms.
func LaunchExternalPlayer(kind ExternalPlayerKind, streamURL string) error {
	target, isLocal, err := prepareExternalTarget(streamURL, externalGOOS)
	if err != nil {
		return err
	}
	switch kind {
	case ExternalIINA:
		if externalGOOS == "darwin" {
			return launchDarwinApp("IINA", "IINA.app", target, isLocal, func(u string) string {
				return "iina://weblink?url=" + url.QueryEscape(u)
			})
		}
		if p, err := externalLookPath("iina"); err == nil && p != "" {
			return externalCommandRunner(p, target)
		}
		return errors.New("当前系统未安装 IINA")
	case ExternalInfuse:
		if externalGOOS == "darwin" {
			return launchDarwinApp("Infuse", "Infuse.app", target, isLocal, infusePlayURL)
		}
		if p, err := externalLookPath("infuse"); err == nil && p != "" {
			return externalCommandRunner(p, target)
		}
		return errors.New("当前系统未安装 Infuse")
	case ExternalVLC:
		switch externalGOOS {
		case "darwin":
			return launchDarwinApp("VLC", "VLC.app", target, isLocal, func(u string) string {
				return "vlc://" + u
			})
		case "windows":
			return launchWindowsVLC(target)
		default:
			return launchUnixVLC(target)
		}
	default:
		return fmt.Errorf("不支持的外部播放器：%s", kind)
	}
}

// ---------------------------------------------------------------------------
// Sleep prevention: the shared lifecycle. The platform holders live in
// sleep_darwin.go, sleep_linux.go and sleep_windows.go, whose file names pin
// them to one GOOS each, so this core sits in the one untagged file of the set.
// ---------------------------------------------------------------------------

// sleepHolder is one active platform assertion that keeps the display and the
// system awake. done is closed exactly once, when the assertion has ended on
// its own. stop is idempotent and returns only after the assertion has ended
// and every helper process this holder started has been reaped.
type sleepHolder interface {
	done() <-chan struct{}
	stop()
}

// sleepHolderStarter starts a platform assertion. Each sleep_<os>.go file
// installs its own; with none installed the platform has no support and
// acquiring is a no-op.
var sleepHolderStarter func() (sleepHolder, error)

// sleepSpawn starts a helper process. Kept in a variable so tests can inspect
// the command line of each platform holder without launching anything.
var sleepSpawn = func(cmd *exec.Cmd) error { return cmd.Start() }

// sleepMaxRestarts bounds how often a helper that dies on its own is respawned
// during one hold, so a helper that cannot work on this machine cannot spin.
const sleepMaxRestarts = 3

// SleepPreventer keeps the machine awake while media plays. The first Acquire
// starts the platform assertion and the last Release stops it, so overlapping
// sessions share one assertion instead of fighting over it.
type SleepPreventer struct {
	mu         sync.Mutex
	refs       int
	holder     sleepHolder
	holderLost bool
	start      func() (sleepHolder, error)
}

func newSleepPreventer() *SleepPreventer {
	// Resolve sleepHolderStarter lazily on Acquire instead of capturing it at
	// package var initialization time, which runs before platform init() hooks.
	return &SleepPreventer{
		start: func() (sleepHolder, error) {
			if sleepHolderStarter == nil {
				return nil, nil
			}
			return sleepHolderStarter()
		},
	}
}

func sleepHolderExited(h sleepHolder) bool {
	if h == nil {
		return false
	}
	select {
	case <-h.done():
		return true
	default:
		return false
	}
}

// Acquire keeps the display and system awake until a matching Release. Calls
// are counted, so N acquires need N releases. A failed Acquire holds nothing.
// If an earlier holder died and could not be auto-revived, a subsequent
// Acquire attempts to re-establish the assertion rather than sharing a dead one.
func (p *SleepPreventer) Acquire() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	dead := sleepHolderExited(p.holder)
	if p.refs == 0 || p.holderLost || dead {
		if dead {
			p.holder = nil
		}
		if err := p.startLocked(sleepMaxRestarts); err != nil {
			if p.refs > 0 {
				p.holderLost = true
			}
			return err
		}
		p.holderLost = false
	}
	p.refs++
	return nil
}

// Release gives back one earlier Acquire. With nothing held it is a no-op.
// Each Acquire needs exactly one Release: a second Release while another
// caller still holds one gives back that caller's reference instead, which is
// why callers use acquireLock rather than pairing these by hand.
func (p *SleepPreventer) Release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.refs == 0 {
		return
	}
	p.refs--
	if p.refs == 0 {
		p.stopLocked()
	}
}

// Held reports whether at least one Acquire is outstanding.
func (p *SleepPreventer) Held() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.refs > 0
}

func (p *SleepPreventer) startLocked(restartsLeft int) error {
	if p.start == nil {
		return nil
	}
	h, err := p.start()
	if err != nil || h == nil {
		// A nil holder with a nil error means the platform has nothing to
		// hold (no logind toolchain): the count still rises, nothing is held.
		return err
	}
	p.holder = h
	p.holderLost = false
	go p.watch(h, restartsLeft)
	return nil
}

// watch replaces a holder that ended on its own while it is still needed.
func (p *SleepPreventer) watch(h sleepHolder, restartsLeft int) {
	<-h.done()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.holder != h {
		return // already stopped or replaced: nothing to revive
	}
	p.holder = nil
	if p.refs > 0 {
		if restartsLeft > 0 {
			if err := p.startLocked(restartsLeft - 1); err != nil {
				p.holderLost = true
			}
		} else {
			p.holderLost = true
		}
	}
}

func (p *SleepPreventer) stopLocked() {
	h := p.holder
	p.holder = nil
	p.holderLost = false
	if h != nil {
		h.stop()
	}
}

type sleepLockState struct {
	p        *SleepPreventer
	released atomic.Bool
}

// SleepLock is one counted hold on a SleepPreventer. Release is idempotent, so
// a lock is given back exactly once however often it is called — even across
// copies of the SleepLock value — and a nil or zero-value SleepLock is a no-op.
type SleepLock struct {
	state *sleepLockState
}

// Release gives the lock back. Calling it again, on a value copy, on a zero
// value, or on a nil lock does nothing.
func (l *SleepLock) Release() {
	if l == nil || l.state == nil || l.state.p == nil {
		return
	}
	if l.state.released.CompareAndSwap(false, true) {
		l.state.p.Release()
	}
}

// acquireLock takes one counted reference and hands it back as a lock.
func (p *SleepPreventer) acquireLock() (*SleepLock, error) {
	if err := p.Acquire(); err != nil {
		return nil, err
	}
	return &SleepLock{state: &sleepLockState{p: p}}, nil
}

var defaultSleepPreventer = newSleepPreventer()

// AcquireSleepLock keeps the display and the system awake until Release is
// called on the returned lock. Overlapping locks share one platform assertion.
func AcquireSleepLock() (*SleepLock, error) { return defaultSleepPreventer.acquireLock() }

// processSleepHolder is a sleepHolder backed by a helper process. A waiter
// goroutine reaps the process and then closes done, so stop() returns with no
// zombie left behind.
type processSleepHolder struct {
	cmd      *exec.Cmd
	exited   chan struct{}
	release  func()        // optional; runs before grace wait / kill, e.g. to close our pipe end
	cleanup  func()        // optional; runs after Wait returns so FDs close on unexpected exit too
	grace    time.Duration // optional; wait for clean exit after release before sending SIGKILL
	kill     func()        // optional; custom kill hook on timeout (defaults to cmd.Process.Kill)
	stopOnce sync.Once
}

func newProcessSleepHolder(cmd *exec.Cmd, release func()) *processSleepHolder {
	return newGracefulProcessSleepHolder(cmd, release, nil, 0, nil)
}

func newGracefulProcessSleepHolder(cmd *exec.Cmd, release, cleanup func(), grace time.Duration, kill func()) *processSleepHolder {
	h := &processSleepHolder{
		cmd:     cmd,
		exited:  make(chan struct{}),
		release: release,
		cleanup: cleanup,
		grace:   grace,
		kill:    kill,
	}
	go func() {
		_ = cmd.Wait()
		if h.cleanup != nil {
			h.cleanup()
		}
		close(h.exited)
	}()
	return h
}

func (h *processSleepHolder) done() <-chan struct{} { return h.exited }

func (h *processSleepHolder) stop() {
	h.stopOnce.Do(func() {
		if h.release != nil {
			h.release()
		}
		if h.grace > 0 {
			select {
			case <-h.exited:
				return
			case <-time.After(h.grace):
			}
		}
		// A holder is only built after a successful start, so Process is set;
		// the check keeps stop total for a command that never ran.
		if h.kill != nil {
			h.kill()
		} else if h.cmd.Process != nil {
			_ = h.cmd.Process.Kill()
		}
		<-h.exited
	})
}

// compositeSleepHolder pairs a primary sleepHolder with best-effort companion
// holders (e.g. desktop display-blanking inhibitors on Linux). Stopping the
// composite — or losing the primary unexpectedly — tears down every companion.
type compositeSleepHolder struct {
	primary            sleepHolder
	companions         []sleepHolder
	exited             chan struct{}
	stopOnce           sync.Once
	stopCompanionsOnce sync.Once
}

func newCompositeSleepHolder(primary sleepHolder, companions ...sleepHolder) sleepHolder {
	filtered := make([]sleepHolder, 0, len(companions))
	for _, c := range companions {
		if c != nil {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return primary
	}
	h := &compositeSleepHolder{
		primary:    primary,
		companions: filtered,
		exited:     make(chan struct{}),
	}
	go func() {
		<-primary.done()
		h.stopCompanions()
		close(h.exited)
	}()
	return h
}

func (h *compositeSleepHolder) stopCompanions() {
	h.stopCompanionsOnce.Do(func() {
		for _, c := range h.companions {
			c.stop()
		}
	})
}

func (h *compositeSleepHolder) done() <-chan struct{} { return h.exited }

func (h *compositeSleepHolder) stop() {
	h.stopOnce.Do(func() {
		h.primary.stop()
		h.stopCompanions()
		<-h.exited
	})
}

// periodicSleepHolder runs a best-effort non-blocking tick (such as
// `xdg-screensaver reset`) until stopped.
type periodicSleepHolder struct {
	cancel   context.CancelFunc
	exited   chan struct{}
	stopOnce sync.Once
}

func newPeriodicSleepHolder(interval time.Duration, tick func(ctx context.Context)) *periodicSleepHolder {
	if interval <= 0 {
		interval = 45 * time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &periodicSleepHolder{
		cancel: cancel,
		exited: make(chan struct{}),
	}
	go func() {
		defer close(h.exited)
		runOnce := func() {
			callCtx, callCancel := context.WithTimeout(ctx, 3*time.Second)
			defer callCancel()
			tick(callCtx)
		}
		runOnce()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runOnce()
			}
		}
	}()
	return h
}

func (h *periodicSleepHolder) done() <-chan struct{} { return h.exited }

func (h *periodicSleepHolder) stop() {
	h.stopOnce.Do(func() {
		h.cancel()
		<-h.exited
	})
}
