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
	"unicode"

	"github.com/MoeForge/moego/regexp"
	"golang.org/x/net/idna"

	"binggantv/internal/winproc"
)

// ExternalPlayerKind identifies supported external desktop players (APTV Ch. 7.9).
type ExternalPlayerKind string

const (
	ExternalIINA      ExternalPlayerKind = "IINA"
	ExternalVLC       ExternalPlayerKind = "VLC"
	ExternalInfuse    ExternalPlayerKind = "Infuse"
	ExternalPotPlayer ExternalPlayerKind = "PotPlayer"
	ExternalMPV       ExternalPlayerKind = "mpv"
)

// ExternalPlayerSupportsCustomHeaders reports whether LaunchExternalPlayer can
// forward custom HTTP headers (such as an explicit User-Agent override) to kind.
// All current launchers invoke URL schemes or bare target arguments without
// header forwarding.
func ExternalPlayerSupportsCustomHeaders(kind ExternalPlayerKind) bool {
	switch kind {
	case ExternalIINA, ExternalVLC, ExternalInfuse, ExternalPotPlayer, ExternalMPV:
		return false
	default:
		return false
	}
}

var (
	externalGOOS                 = runtime.GOOS
	externalStat                 = os.Stat
	externalUserHomeDir          = os.UserHomeDir
	externalGetenv               = os.Getenv
	externalWindowsRegistryPaths = readWindowsExternalRegistryPaths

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
		configureExternalCommand(cmd)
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
	for _, prefix := range remoteStreamPrefixes {
		if hasURLPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func isDeepLinkURL(s string) bool {
	for _, prefix := range externalDeepLinkPrefixes {
		if hasURLPrefix(s, prefix) {
			return true
		}
	}
	return false
}

func hasURLPrefix(s, prefix string) bool {
	if len(s) < len(prefix) {
		return false
	}
	for i := range len(prefix) {
		b := s[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		} else if b > unicode.MaxASCII {
			// Preserve Unicode lowercasing for legacy targets.
			return strings.HasPrefix(strings.ToLower(s[i:]), prefix[i:])
		}
		if b != prefix[i] {
			return false
		}
	}
	return true
}

func isRemoteTarget(s string) bool {
	return isRemoteStreamURL(s) || isDeepLinkURL(s)
}

func isLocalTarget(s string) bool {
	return !isRemoteTarget(s)
}

// uncHostOfLocalPath returns the server from a UNC path, including shareless
// paths, extended paths (\\?\UNC), and device namespace paths (\\.\UNC).
// Namespace paths that do not name UNC report no host; uncShareHost tells them
// apart from paths that reach the NT object-manager root.
func uncHostOfLocalPath(localPath string) string {
	host, _ := uncShareHost(localPath)
	return host
}

// isWindowsUNCPath reports whether raw starts with a Windows UNC or device
// namespace prefix: two separators, each either '\' or '/'. Windows unifies
// '/' and '\' before opening a path, so a mixed spelling such as `\/host\share`
// addresses the same server as `\\host\share`.
func isWindowsUNCPath(raw string) bool {
	return len(raw) >= 2 &&
		(raw[0] == '\\' || raw[0] == '/') &&
		(raw[1] == '\\' || raw[1] == '/')
}

// windowsPathComponents splits a Windows path into raw components. Repeated
// separators collapse, but every non-empty component is kept verbatim so the
// caller can tell the `\\?\` device prefix apart before normalizing the rest.
func windowsPathComponents(localPath string) []string {
	norm := strings.ReplaceAll(localPath, `\`, "/")
	parts := strings.Split(strings.TrimLeft(norm, "/"), "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// windowsCanonicalComponents applies the normalization Win32 performs on a
// path: "." vanishes, ".." removes the previous component (and vanishes at
// the root), and trailing spaces and dots are stripped from every component
// because Windows ignores them when resolving a name. rootDepth components at
// the front are rooted and never removed, so ".." cannot erase a drive letter
// or a UNC server/share root. The literal `\\?\` prefix skips the trimming,
// so its components are matched literally, but relative components are still
// resolved by the kernel after the prefix.
func windowsCanonicalComponents(parts []string, trimNames bool, rootDepth int) []string {
	pop := func(out []string) []string {
		if n := len(out); n > rootDepth {
			return out[:n-1]
		}
		return out
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimNames {
			if strings.Trim(part, " .") == "" {
				// A component made only of dots and spaces is relative: one
				// dot is ".", two or more resolve toward the parent (Windows
				// strips trailing dots, so `.. ` must not become a literal
				// component), and space-only runs normalize to nothing.
				if strings.Count(part, ".") >= 2 {
					out = pop(out)
				}
				continue
			}
			part = strings.TrimRight(part, " .")
		} else {
			switch part {
			case ".":
				continue
			case "..":
				out = pop(out)
				continue
			}
		}
		out = append(out, part)
	}
	return out
}

// windowsDriveComponent reports whether segment is a local drive root such as
// "C:" that the NT object manager resolves to a volume instead of a symbolic
// link into another namespace.
func windowsDriveComponent(segment string) bool {
	if len(segment) != 2 || segment[1] != ':' {
		return false
	}
	return segment[0] >= 'A' && segment[0] <= 'Z' || segment[0] >= 'a' && segment[0] <= 'z'
}

// windowsVolumeComponent reports whether segment names a volume GUID root,
// such as Volume{12345678-1234-1234-1234-1234567890ab}, which is likewise a
// local volume root rather than a namespace link. Only the exact RFC 4122
// 8-4-4-4-12 spelling is a volume GUID root: a shorter or differently shaped
// body such as `Volume{media}` names an arbitrary object-manager symlink or
// volume alias, so it must not be allowlisted as local.
func windowsVolumeComponent(segment string) bool {
	const prefix = "Volume{"
	const guidLen = 36 // 8-4-4-4-12
	if len(segment) != len(prefix)+guidLen+1 ||
		!strings.EqualFold(segment[:len(prefix)], prefix) ||
		segment[len(segment)-1] != '}' {
		return false
	}
	body := segment[len(prefix) : len(segment)-1]
	for i := 0; i < len(body); i++ {
		switch i {
		case 8, 13, 18, 23:
			if body[i] != '-' {
				return false
			}
		default:
			if !isASCIIHexDigit(body[i]) {
				return false
			}
		}
	}
	return true
}

// isASCIIHexDigit reports whether b is an ASCII hexadecimal digit, as required
// inside a volume GUID. Non-ASCII bytes are never valid GUID characters.
func isASCIIHexDigit(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F'
}

// windowsDevicePathComponents normalizes the components after a device
// namespace prefix (`\\.\`, `//?/`, `//./`) the way Win32 normalizes those
// spellings: trailing spaces and dots are trimmed, "." vanishes, and ".." pops
// one component. A UNC root (UNC\server\share) is never popped because Win32
// cannot climb out of the share that way, while a ".." that would climb above
// a local drive or volume root is reported as escaped: the OS may resolve the
// remainder back inside the device namespace, so `\\.\C:\..\UNC\host\s` must
// not be judged as the harmless local path `\\.\C:\UNC\host\s`.
//
// The literal `\\?\` spelling skips this normalization entirely; its
// components are matched verbatim, including "." and "..".
func windowsDevicePathComponents(parts []string) (out []string, escaped bool) {
	lockDepth, lockLocal := 0, false
	for _, part := range parts {
		if strings.Trim(part, " .") == "" {
			// One dot is ".", two or more resolve toward the parent (Windows
			// strips trailing dots, so `.. ` must not become a literal name),
			// and space-only runs normalize to nothing.
			if strings.Count(part, ".") >= 2 {
				switch {
				case len(out) > lockDepth:
					out = out[:len(out)-1]
				case lockLocal && len(out) == lockDepth:
					escaped = true
				}
			}
			continue
		}
		part = strings.TrimRight(part, " .")
		out = append(out, part)
		if lockDepth == 0 {
			i := 0
			for i < len(out) && strings.EqualFold(out[i], "GLOBAL") {
				i++
			}
			if i < len(out) {
				switch {
				case strings.EqualFold(out[i], "UNC") && len(out) >= i+3:
					lockDepth = i + 3
				case windowsDriveComponent(out[i]) || windowsVolumeComponent(out[i]):
					lockDepth, lockLocal = i+1, true
				}
			}
		}
	}
	return out, escaped
}

// uncShareHost resolves the server a local path would reach over SMB and
// reports whether the path instead reaches an NT device namespace that is not
// a plain local volume.
//
// Win32 normalizes a path before opening it unless it starts with the literal
// extended prefix `\\?\`. Normalization unifies separators ('/' resolves like
// '\'), collapses repeated separators, resolves "." and ".." components, and
// drops trailing spaces and dots from every component. A dot-device spelling
// such as `\\.\foo\..\UNC\host\share` therefore opens the same share as
// `\\host\share`, while `\\.\GLOBALROOT.` reaches the object-manager root;
// the check must run on the path Windows actually opens, not on the spelling.
//
// The device namespace is classified on an allowlist basis. After the `?` or
// `.` marker and any leading GLOBAL aliases, only three shapes are safe:
// UNC\server\share (judged by its server), a local drive root (`C:`), and a
// volume GUID (`Volume{...}`). Everything else — GLOBALROOT, GLOBAL??,
// Device, Pipe, Mailslot and any other object-manager symlink — can reach the
// SMB/WebDAV redirectors without a UNC component and is rejected. Literal
// `\\?\` paths never resolve "." or "..", and a normalized path never pops a
// locked root, so `..` cannot rename the server a path will contact.
func uncShareHost(localPath string) (host string, deviceNamespace bool) {
	if !isWindowsUNCPath(localPath) {
		return "", false
	}
	// Only the literal `\\?\` prefix opts out of Win32 normalization. Every
	// other spelling (including `//?/`, `\\.\` and mixed separators) is
	// normalized first, so canonicalize components before matching.
	verbatim := strings.HasPrefix(localPath, `\\?\`)
	parts := windowsPathComponents(localPath)
	if len(parts) == 0 {
		return "", false
	}
	prefix := parts[0]
	isPrefix := prefix == "?" || prefix == "."
	if !isPrefix && !verbatim {
		// A dot-device marker spelled with trailing spaces or dots still
		// reaches the device namespace after normalization. Only the marker
		// spellings count: trimming plain "." would erase the marker.
		if trimmed := strings.TrimRight(prefix, " ."); trimmed == "?" || trimmed == "." {
			isPrefix = true
		}
	}
	if !isPrefix {
		// A plain UNC path: the first component is the server name. Win32
		// normalizes the components but ".." can never erase the rooted
		// server/share pair, so the server that is judged is the one opened.
		canonical := windowsCanonicalComponents(parts, true, 2)
		if len(canonical) == 0 {
			return "", false
		}
		return canonical[0], false
	}
	rest := parts[1:]
	if !verbatim {
		var escaped bool
		rest, escaped = windowsDevicePathComponents(rest)
		if escaped {
			return "", true
		}
	}
	i := 0
	for i < len(rest) && strings.EqualFold(rest[i], "GLOBAL") {
		// \GLOBAL?? aliases the namespace root, so the walk continues.
		i++
	}
	if i >= len(rest) {
		// The bare namespace root is not a file and is never a safe target.
		return "", true
	}
	switch {
	case strings.EqualFold(rest[i], "UNC"):
		if i+1 >= len(rest) {
			return "", true
		}
		return rest[i+1], false
	case windowsDriveComponent(rest[i]), windowsVolumeComponent(rest[i]):
		return "", false
	default:
		return "", true
	}
}

// fileURLRemoteShareHostRejected reports whether a file:// URL names a share
// host a player would have to reach over the network. Handing such an address
// to VLC, mpv, IINA or the built-in FFmpeg relay makes the player open an SMB
// connection, and on Windows that connection offers the logged-in user's NTLM
// hash to whoever answers the name.
//
// Local machine names and single-label LAN names stay allowed: this app has
// always supported `file://nas/share/x.mp4`, and its own file-URL round trips
// depend on it. Dotted names and IP literals can point to arbitrary hosts.
func fileURLRemoteShareHostRejected(host string) bool {
	host = strings.TrimSpace(host)
	if strings.ContainsFunc(host, func(r rune) bool { return r > unicode.MaxASCII }) {
		ascii, err := idna.Lookup.ToASCII(host)
		if err != nil || ascii == "" {
			return true
		}
		host = ascii
	}
	// Single-component legacy IPv4 literals can resemble LAN host names.
	return strings.ContainsAny(host, `.:\`) ||
		strings.ContainsFunc(host, func(r rune) bool { return r < 0x20 || r == 0x7f }) ||
		relayParseHostIP(strings.ToLower(host)).IsValid()
}

// RemoteShareLocalPath reports whether a Windows filesystem path names a share
// host blocked by the external launcher and the app's stream classifier, or
// reaches an unsafe NT device namespace (GLOBALROOT, Device, Pipe, ...), whose
// network device paths reach the same SMB/WebDAV redirectors without naming
// UNC. The Windows rules only make sense for Windows path syntax; POSIX
// callers must use LocalPlaybackTargetAllowed, which applies them only when
// goos is "windows".
func RemoteShareLocalPath(localPath string) bool {
	host, deviceNamespace := uncShareHost(localPath)
	return deviceNamespace || fileURLRemoteShareHostRejected(host)
}

// LocalPlaybackTargetAllowed reports whether the built-in player may open
// target as a local file on goos. target is a filesystem path or a file://
// URL; file URLs are decoded with the target OS's rules, and every spelling
// Windows would resolve to an SMB share or the NT object-manager namespace is
// rejected. goos is explicit so the Windows rules can be exercised on any
// host, which keeps the guard's regression test deterministic on macOS.
//
// The decision is exactly the one resolveMediaInput makes, so the external
// launcher, the relay and the built-in player can never disagree about the
// same target.
func LocalPlaybackTargetAllowed(target, goos string) bool {
	candidate := strings.TrimLeftFunc(target, unicode.IsSpace)
	if isFileURI(candidate) {
		target = candidate
	}
	_, err := resolveMediaInput(target, goos == "windows")
	return err == nil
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
	if hasURLPrefix(raw, "vlc://") {
		inner := raw[len("vlc://"):]
		if isRemoteStreamURL(inner) {
			return inner
		}
		decoded, _ := url.QueryUnescape(inner)
		return decoded
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || strings.Contains(raw, "#") {
		return ""
	}
	switch {
	case u.Scheme == "iina" && strings.EqualFold(u.Host, "weblink") && u.EscapedPath() == "":
	case u.Scheme == "infuse" && strings.EqualFold(u.Host, "x-callback-url") && u.EscapedPath() == "/play":
	default:
		return ""
	}
	// Restrict playback wrappers to one URL so the player sees the same target
	// we validate and cannot act on extra player options or callback URLs.
	q, err := url.ParseQuery(u.RawQuery)
	urls := q["url"]
	if err != nil || len(q) != 1 || len(urls) != 1 {
		return ""
	}
	return urls[0]
}

func isAllowedExternalDeepLink(raw string) bool {
	inner := extractDeepLinkInnerURL(raw)
	if !isRemoteStreamURL(inner) {
		return false
	}
	u, err := url.Parse(inner)
	if err != nil || u.Hostname() == "" {
		return false
	}
	decoded, err := url.PathUnescape(inner)
	return err == nil && !strings.ContainsFunc(decoded, unicode.IsControl)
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

// defuseLeadingOption stops a local target from reaching the player as a
// command-line option. A relative path such as "-v" or "--extraintf=rc" is
// parsed as a switch by `open` or by the player, and on Windows a leading "/"
// is one too: PotPlayer reads "/clipboard" or "/config=..." as its own
// command switch. VLC interprets a leading ":" as a per-item option.
// It prefixes dash- or colon-led relative paths with "./" (or ".\" on Windows) so
// their interpretation stays relative and any ".." components survive.
func defuseLeadingOption(target, goos string) string {
	if goos == "windows" && strings.HasPrefix(target, "/") {
		// Backslashes preserve both drive-rooted paths and checked UNC paths.
		return strings.ReplaceAll(target, "/", `\`)
	}
	if !strings.HasPrefix(target, "-") && !strings.HasPrefix(target, ":") {
		return target
	}
	if goos == "windows" {
		return `.\` + target
	}
	return "./" + target
}

// Older external-player links sometimes contain a literal percent sign in a
// filename. Repair only malformed escapes and leave valid URL octets intact.
func escapeLiteralFilePercents(raw string) string {
	var out strings.Builder
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' {
			if _, err := url.PathUnescape(raw[i:min(i+3, len(raw))]); err != nil {
				out.WriteString("%25")
				continue
			}
		}
		out.WriteByte(raw[i])
	}
	return out.String()
}

func prepareExternalTarget(streamURL, goos string) (target string, isLocal bool, err error) {
	trimmed := strings.TrimSpace(streamURL)
	if trimmed == "" {
		return "", false, errors.New("当前没有可播放的流地址")
	}
	isDeepLink := isDeepLinkURL(trimmed)
	if isDeepLink || isRemoteStreamURL(trimmed) {
		// Reject control bytes on the raw input BEFORE trimming so leading or
		// trailing \r/\n/\t/\x00 cannot bypass control-byte rejection.
		if hasControlByte(streamURL) {
			return "", false, errors.New("流地址包含非法控制字符")
		}
		if isDeepLink && !isAllowedExternalDeepLink(trimmed) {
			return "", false, errors.New("外部播放器深链包含无效的流地址")
		}
		return trimmed, false, nil
	}
	if hasControlByte(streamURL) {
		return "", false, errors.New("本地文件路径包含非法控制字符")
	}
	// Classify against the same spelling as before, so a local path keeps any
	// leading or trailing spaces verbatim, but read the file:// scheme off a
	// form that drops leading whitespace: `" file://attacker.example/share/x"`
	// must resolve to the same share as the unprefixed spelling, while a
	// trailing space stays part of the file name it belongs to.
	localPath := streamURL
	candidate := strings.TrimLeftFunc(streamURL, unicode.IsSpace)
	if isFileURI(candidate) {
		localPath = candidate
	}
	// resolveMediaInput owns file-URL decoding (including literal-percent
	// repair) and both Windows share/namespace spellings: the spelling the
	// caller supplied and the canonical one defuseLeadingOption hands off.
	// Every local path goes through it, not only the ones a file:// URL
	// produced: a raw UNC path (`\\attacker.example\share\x.mp4`,
	// `//attacker.example/share/x.mp4`, `\\?\UNC\attacker.example\share\x.mp4`)
	// opens the same SMB connection, and on Windows that hands the signed-in
	// user's NTLM hash to whoever answers for the name. The reason must not
	// echo the address, which can carry credentials.
	localPath, err = resolveMediaInput(localPath, goos == "windows")
	if err != nil {
		return "", false, err
	}
	if hasControlByte(localPath) {
		return "", false, errors.New("本地文件路径包含非法控制字符")
	}
	// Validate the final spelling as well, but only when defuseLeadingOption
	// actually changed the string: a target that starts with a dash or colon
	// gains a relative prefix, and that spelling must clear the same guard the
	// input did.
	finalTarget := defuseLeadingOption(localPath, goos)
	if finalTarget != localPath {
		if _, err := resolveMediaInput(finalTarget, goos == "windows"); err != nil {
			return "", false, err
		}
	}
	return finalTarget, true, nil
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

func windowsExternalNames(kind ExternalPlayerKind) []string {
	switch kind {
	case ExternalPotPlayer:
		return []string{"PotPlayerMini64.exe", "PotPlayerMini.exe", "PotPlayer64.exe", "PotPlayer.exe"}
	case ExternalMPV:
		return []string{"mpv.exe", "mpvnet.exe"}
	case ExternalVLC:
		return []string{"vlc.exe"}
	case ExternalIINA:
		return []string{"iina.exe"}
	case ExternalInfuse:
		return []string{"infuse.exe"}
	default:
		return nil
	}
}

func windowsExternalInstallPaths(kind ExternalPlayerKind) []string {
	var paths []string
	add := func(root string, parts ...string) {
		root = strings.TrimSpace(root)
		if !winproc.IsAbsoluteWindowsDrivePath(root) {
			return
		}
		for _, part := range parts {
			if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `:\`) {
				return
			}
		}
		paths = append(paths, joinWindowsPath(append([]string{root}, parts...)...))
	}
	pf := externalGetenv("ProgramFiles")
	pf86 := externalGetenv("ProgramFiles(x86)")
	local := externalGetenv("LOCALAPPDATA")
	addScoop := func(app, name string) {
		add(externalGetenv("SCOOP"), "apps", app, "current", name)
		add(externalGetenv("USERPROFILE"), "scoop", "apps", app, "current", name)
	}
	switch kind {
	case ExternalVLC:
		add(pf, "VideoLAN", "VLC", "vlc.exe")
		add(pf86, "VideoLAN", "VLC", "vlc.exe")
		add(local, "Programs", "VideoLAN", "VLC", "vlc.exe")
		add(local, "Microsoft", "WinGet", "Links", "vlc.exe")
		addScoop("vlc", "vlc.exe")
		add(externalGetenv("ChocolateyInstall"), "bin", "vlc.exe")
		add(externalGetenv("ProgramData"), "chocolatey", "bin", "vlc.exe")
		paths = append(paths, `C:\Program Files\VideoLAN\VLC\vlc.exe`, `C:\Program Files (x86)\VideoLAN\VLC\vlc.exe`, `C:\ProgramData\chocolatey\bin\vlc.exe`)
	case ExternalPotPlayer:
		for _, name := range windowsExternalNames(kind) {
			add(pf, "DAUM", "PotPlayer", name)
			add(pf86, "DAUM", "PotPlayer", name)
			add(local, "Programs", "DAUM", "PotPlayer", name)
			addScoop("potplayer", name)
		}
	case ExternalMPV:
		add(pf, "mpv", "mpv.exe")
		add(pf, "mpv.net", "mpvnet.exe")
		add(pf86, "mpv", "mpv.exe")
		add(pf86, "mpv.net", "mpvnet.exe")
		add(local, "Programs", "mpv", "mpv.exe")
		add(local, "Programs", "mpv.net", "mpvnet.exe")
		addScoop("mpv", "mpv.exe")
		addScoop("mpv-git", "mpv.exe")
		addScoop("mpvnet", "mpvnet.exe")
		add(local, "Microsoft", "WinGet", "Links", "mpv.exe")
		add(local, "Microsoft", "WinGet", "Links", "mpvnet.exe")
	}
	return paths
}

// Check Windows path syntax even when running discovery tests on Unix.
func isAbsoluteWindowsEXE(path string) bool {
	if !winproc.IsAbsoluteWindowsDrivePath(path) || !strings.HasSuffix(strings.ToLower(path), ".exe") {
		return false
	}
	for part := range strings.SplitSeq(strings.ReplaceAll(path[3:], "/", `\`), `\`) {
		if part == ".." {
			return false
		}
	}
	return true
}

func launchDarwinApp(appName, bundleName, target string, isLocal bool, deepLink func(string) string) error {
	isDeepLink := isDeepLinkURL(target)
	if isDeepLink && !hasURLPrefix(target, strings.ToLower(appName)+"://") {
		return errors.New("深链协议与所选外部播放器不匹配")
	}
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
	if !isDeepLink {
		dl = deepLink(target)
	}
	return externalCommandRunner("open", dl)
}

func findWindowsExternalPlayer(kind ExternalPlayerKind, names []string) string {
	var fallback string
	preferred := func(path string) bool {
		// Prefer the 64-bit mini launcher across sources when both are installed.
		base := path[strings.LastIndexAny(path, `/\`)+1:]
		if kind != ExternalPotPlayer || strings.EqualFold(base, names[0]) {
			return true
		}
		if fallback == "" {
			fallback = path
		}
		return false
	}
	for _, name := range names {
		if path, err := externalLookPath(name); err == nil && isAbsoluteWindowsEXE(path) && preferred(path) {
			return path
		}
	}
	for _, path := range append(externalWindowsRegistryPaths(kind), windowsExternalInstallPaths(kind)...) {
		if isAbsoluteWindowsEXE(path) && externalFileExists(path) && preferred(path) {
			return path
		}
	}
	return fallback
}

func launchUnixVLC(target string) error {
	if p, err := externalLookPath("vlc"); err == nil && p != "" {
		return externalCommandRunner(p, "--", target)
	}
	if externalGOOS == "linux" {
		if fp, err := externalLookPath("flatpak"); err == nil && fp != "" {
			if err := externalCommandProbe(fp, "info", "org.videolan.VLC"); err == nil {
				return externalCommandRunner(fp, "run", "org.videolan.VLC", "--", target)
			}
		}
	}
	return errors.New("当前系统未安装 VLC")
}

// externalDeepLinkKind returns the player kind that owns a deep-link scheme.
func externalDeepLinkKind(raw string) (ExternalPlayerKind, bool) {
	switch {
	case hasURLPrefix(raw, "iina://"):
		return ExternalIINA, true
	case hasURLPrefix(raw, "vlc://"):
		return ExternalVLC, true
	case hasURLPrefix(raw, "infuse://"):
		return ExternalInfuse, true
	default:
		return "", false
	}
}

// validateExternalDeepLinkKind rejects a deep link addressed to a different
// player before any platform dispatch. Only macOS used to compare the scheme,
// so Windows and Linux (and mpv everywhere) handed foreign iina://, vlc:// or
// infuse:// links to a binary that cannot open them.
func validateExternalDeepLinkKind(kind ExternalPlayerKind, target string) error {
	if !isDeepLinkURL(target) {
		return nil
	}
	owner, ok := externalDeepLinkKind(target)
	if !ok || owner != kind {
		return errors.New("深链协议与所选外部播放器不匹配")
	}
	return nil
}

// LaunchExternalPlayer opens streamURL in a supported external desktop player.
func LaunchExternalPlayer(kind ExternalPlayerKind, streamURL string) error {
	target, isLocal, err := prepareExternalTarget(streamURL, externalGOOS)
	if err != nil {
		return err
	}
	if err := validateExternalDeepLinkKind(kind, target); err != nil {
		return err
	}
	if externalGOOS == "windows" {
		if names := windowsExternalNames(kind); len(names) > 0 {
			if path := findWindowsExternalPlayer(kind, names); path != "" {
				if kind == ExternalMPV && strings.EqualFold(path[strings.LastIndexAny(path, `/\`)+1:], "mpv.exe") {
					return externalCommandRunner(path, "--", target)
				}
				return externalCommandRunner(path, target)
			}
			return fmt.Errorf("当前系统未安装 %s", kind)
		}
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
				return "vlc://" + url.QueryEscape(u)
			})
		default:
			return launchUnixVLC(target)
		}
	case ExternalMPV:
		if path, err := externalLookPath("mpv"); err == nil && path != "" {
			return externalCommandRunner(path, "--", target)
		}
		return errors.New("当前系统未安装 mpv")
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
	cmd        *exec.Cmd
	exited     chan struct{}
	release    func()        // optional; runs before grace wait / kill, e.g. to close our pipe end
	cleanup    func()        // optional; runs after Wait returns so FDs close on unexpected exit too
	grace      time.Duration // optional; wait for clean exit after release before sending SIGKILL
	kill       func()        // optional; custom kill hook on timeout (defaults to cmd.Process.Kill)
	beforeReap func()        // optional; runs after the helper is known to have exited, before cmd.Wait reaps it
	stopOnce   sync.Once
}

// waitSleepHolderProcess waits for the helper and invokes beforeReap at the
// point where the platform owns the process group teardown. Linux does not use
// this default: its holder is started in an owned process group and passes that
// group's wait function to newGracefulProcessSleepHolderWithWait, so the reap
// barrier fires only after the helper was reaped and the group torn down.
// Platforms without a grouped kill never call beforeReap: their process handles
// stay valid after the direct child is reaped.
var waitSleepHolderProcess = func(cmd *exec.Cmd, beforeReap func()) error {
	return cmd.Wait()
}

// sleepGroupGuard owns a helper's process-group ID and serializes a timeout
// SIGKILL against the reaper. beforeReap is published only once the helper has
// been reaped and its owned process group torn down; from then on the PGID may
// be recycled and must never be signaled.
type sleepGroupGuard struct {
	mu      sync.Mutex
	pgid    int
	reaping bool
}

// markReaping publishes the reap barrier. It must run after cmd.Wait returned
// (or the owned group was torn down) and never while the helper is still alive,
// so a failed exit observation can never suppress the timeout kill.
func (g *sleepGroupGuard) markReaping() {
	g.mu.Lock()
	g.reaping = true
	g.mu.Unlock()
}

// beginKill runs signal while holding the guard and reports whether it was
// allowed to: false means the reap barrier was already crossed or no group ID
// was recorded, so the caller must not signal anything.
func (g *sleepGroupGuard) beginKill(signal func(pgid int) error) (err error, armed bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.reaping || g.pgid <= 0 {
		return nil, false
	}
	return signal(g.pgid), true
}

func newProcessSleepHolder(cmd *exec.Cmd, release func()) *processSleepHolder {
	return newGracefulProcessSleepHolder(cmd, release, nil, 0, nil, nil)
}

func newGracefulProcessSleepHolder(cmd *exec.Cmd, release, cleanup func(), grace time.Duration, kill, beforeReap func()) *processSleepHolder {
	return newGracefulProcessSleepHolderWithWait(cmd, nil, release, cleanup, grace, kill, beforeReap)
}

// newGracefulProcessSleepHolderWithWait is newGracefulProcessSleepHolder with a
// platform wait function that owns the reap barrier. A platform that starts the
// helper in an owned process group needs a wait bound to that group (so the
// barrier can never be published while the helper is still alive); passing the
// wait here keeps the holder from reaching for the default, ungrouped wait.
// A nil wait keeps waitSleepHolderProcess.
func newGracefulProcessSleepHolderWithWait(cmd *exec.Cmd, wait func(beforeReap func()) error, release, cleanup func(), grace time.Duration, kill, beforeReap func()) *processSleepHolder {
	h := &processSleepHolder{
		cmd:        cmd,
		exited:     make(chan struct{}),
		release:    release,
		cleanup:    cleanup,
		grace:      grace,
		kill:       kill,
		beforeReap: beforeReap,
	}
	go func() {
		if wait != nil {
			_ = wait(h.beforeReap)
		} else {
			_ = waitSleepHolderProcess(cmd, h.beforeReap)
		}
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
