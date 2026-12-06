package player

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	ffmpegHLSTempDirPrefix   = "kankan-hls-"
	ffmpegHLSStagePrefix     = ".stage-"
	ffmpegHLSMarkerPrefix    = ".marker-"
	ffmpegHLSCleanupPrefix   = ".cleanup-"
	ffmpegHLSLockFileSuffix  = ".lock"
	ffmpegHLSLockFileName    = ".kankan-hls.lock"
	ffmpegHLSLockTempName    = ".kankan-hls.lock.tmp"
	ffmpegHLSIDFileName      = ".kankan-hls.id"
	ffmpegHLSNoncePrefix     = "kankan-hls-nonce-v1:"
	ffmpegHLSLockV2Header    = "kankan-hls-lock-v2"
	ffmpegHLSLockV3Prefix    = "v3 "
	maxFFmpegHLSNonceFileLen = 256
	maxFFmpegHLSLockFileLen  = 8 * 1024

	// Bounds on a single reclamation slice so an oversized namespace never
	// causes unbounded synchronous work. When caps are hit, the startup loop
	// yields cancellably on ctx.Done() and keeps advancing the SAME open cursor
	// (never discarding unvisited entries) until true io.EOF.
	defaultHLSReclaimMaxScanEntries   = 65536
	defaultHLSReclaimMaxCandidates    = 512
	defaultHLSReclaimFollowUpDelay    = 50 * time.Millisecond
	defaultHLSReclaimIOErrorRetry     = 200 * time.Millisecond
	defaultHLSReclaimMaxIOErrorRetry  = 3
	defaultHLSReclaimMaxRecheckPasses = 8
	hlsReclaimReadDirBatchSize        = 1024
	hlsReclaimDrainBatchSize          = 256
)

var (
	errUntrustedTempBase          = errors.New("HLS temp base directory failed ownership/permission verification")
	errUntrustedNamespace         = errors.New("HLS namespace directory failed ownership/permission verification")
	errInvalidSessionDirType      = errors.New("HLS session path is not a regular non-symlink directory")
	errInvalidSessionDirOwner     = errors.New("HLS session entry is not owned by current user")
	errNamespaceLockBusy          = errors.New("HLS namespace mutation lock timed out")
	errSessionDirBusy             = errors.New("HLS session directory is currently locked by another worker")
	errUnsupportedReclaimPlatform = errors.New("HLS reclamation requires OS file locking and mutation exclusion")
)

// activeFFmpegHLSDirs tracks kankan-hls-* directories owned by live sessions in
// this process (from creation until Stop finishes removing the directory). It
// provides an in-process protection layer alongside the cross-process OS lock.
var activeFFmpegHLSDirs = struct {
	mu   sync.Mutex
	refs map[string]int
}{
	refs: make(map[string]int),
}

func normalizeActiveHLSDirKey(dir string) string {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return ""
	}
	if !filepath.IsAbs(trimmed) {
		if abs, err := filepath.Abs(trimmed); err == nil {
			trimmed = abs
		}
	}
	if resolved, err := filepath.EvalSymlinks(trimmed); err == nil {
		trimmed = resolved
	}
	cleaned := filepath.Clean(trimmed)
	if runtime.GOOS == "windows" {
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func registerActiveFFmpegHLSDir(dir string) func() {
	key := normalizeActiveHLSDirKey(dir)
	if key == "" {
		return func() {}
	}
	activeFFmpegHLSDirs.mu.Lock()
	activeFFmpegHLSDirs.refs[key]++
	activeFFmpegHLSDirs.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			activeFFmpegHLSDirs.mu.Lock()
			if n := activeFFmpegHLSDirs.refs[key]; n <= 1 {
				delete(activeFFmpegHLSDirs.refs, key)
			} else {
				activeFFmpegHLSDirs.refs[key] = n - 1
			}
			activeFFmpegHLSDirs.mu.Unlock()
		})
	}
}

func isActiveFFmpegHLSDir(dir string) bool {
	key := normalizeActiveHLSDirKey(dir)
	if key == "" {
		return false
	}
	activeFFmpegHLSDirs.mu.Lock()
	_, ok := activeFFmpegHLSDirs.refs[key]
	activeFFmpegHLSDirs.mu.Unlock()
	return ok
}

func isSafeSinglePathComponent(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, `/\:`+"\x00")
}

func isValidationRejectionErr(err error) bool {
	return errors.Is(err, errInvalidSessionDirType) ||
		errors.Is(err, errInvalidSessionDirOwner) ||
		errors.Is(err, errUnsupportedReclaimPlatform) ||
		isSymlinkOpenErr(err)
}

func isCancellationErr(ctx context.Context, err error) bool {
	return (ctx != nil && ctx.Err() != nil) ||
		errors.Is(err, context.Canceled) ||
		errors.Is(err, context.DeadlineExceeded)
}

func canonicalizeTempBase(tempBase string) (string, error) {
	if strings.TrimSpace(tempBase) == "" {
		tempBase = os.TempDir()
	}
	if strings.TrimSpace(tempBase) == "" {
		return "", errors.New("system temp directory unavailable")
	}
	if !filepath.IsAbs(tempBase) {
		abs, err := filepath.Abs(tempBase)
		if err != nil {
			return "", err
		}
		tempBase = abs
	}
	realTmp, err := filepath.EvalSymlinks(tempBase)
	if err != nil {
		return "", err
	}
	return filepath.Clean(realTmp), nil
}

// openTrustedTempBaseRoot walks every ancestor directory from the filesystem
// root down to realTmp step-by-step using os.OpenRoot, verifying at every hop
// that no component is a symlink/reparse point and that every ancestor AND
// realTmp itself prevents non-owner/non-admin users from renaming or
// redirecting the pathname passed to FFmpeg.
func openTrustedTempBaseRoot(realTmp string) (*os.Root, error) {
	clean := filepath.Clean(realTmp)
	var rootPath string
	var rest string
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(clean)
		if vol == "" {
			return nil, errors.Join(errUntrustedTempBase, errors.New("temp base lacks volume name"))
		}
		rootPath = vol + `\`
		rest = strings.TrimPrefix(clean[len(vol):], `\`)
	} else {
		if !strings.HasPrefix(clean, "/") {
			return nil, errors.Join(errUntrustedTempBase, errors.New("temp base is not absolute"))
		}
		rootPath = "/"
		rest = strings.TrimPrefix(clean, "/")
	}

	var parts []string
	if rest != "" {
		for _, p := range strings.Split(rest, string(filepath.Separator)) {
			if p != "" {
				parts = append(parts, p)
			}
		}
	}

	curRoot, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	if err := verifyTrustedTempBaseDir(curRoot, len(parts) > 0); err != nil {
		_ = curRoot.Close()
		return nil, errors.Join(errUntrustedTempBase, err)
	}

	for i, part := range parts {
		if !isSafeSinglePathComponent(part) {
			_ = curRoot.Close()
			return nil, errors.Join(errUntrustedTempBase, errors.New("invalid ancestor path component"))
		}
		lstatInfo, err := curRoot.Lstat(part)
		if err != nil {
			_ = curRoot.Close()
			return nil, err
		}
		if lstatInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !lstatInfo.IsDir() {
			_ = curRoot.Close()
			return nil, errors.Join(errUntrustedTempBase, errors.New("ancestor component is not a real directory"))
		}
		nextRoot, err := curRoot.OpenRoot(part)
		_ = curRoot.Close()
		if err != nil {
			return nil, err
		}
		curRoot = nextRoot

		f, err := curRoot.Open(".")
		if err != nil {
			_ = curRoot.Close()
			return nil, err
		}
		openInfo, statErr := f.Stat()
		_ = f.Close()
		if statErr != nil || !openInfo.IsDir() || !os.SameFile(lstatInfo, openInfo) {
			_ = curRoot.Close()
			return nil, errors.Join(errUntrustedTempBase, errors.New("ancestor directory changed during walk"))
		}

		isAncestor := i < len(parts)-1
		if err := verifyTrustedTempBaseDir(curRoot, isAncestor); err != nil {
			_ = curRoot.Close()
			return nil, errors.Join(errUntrustedTempBase, err)
		}
	}
	return curRoot, nil
}

// openOrCreateHLSNamespace opens (and optionally creates) the private per-user
// namespace directory inside tempBase, first verifying the entire ancestor
// chain down to tempBase and then verifying on the opened namespace directory
// handle that it is a real directory owned strictly by the current user with
// private permissions/protected DACL and no unexpected ACLs.
func openOrCreateHLSNamespace(tempBase string, create bool) (*os.Root, string, error) {
	realTmp, err := canonicalizeTempBase(tempBase)
	if err != nil {
		return nil, "", err
	}
	nsName, err := ffmpegHLSNamespaceName()
	if err != nil {
		return nil, "", err
	}
	if !isSafeSinglePathComponent(nsName) {
		return nil, "", errUntrustedNamespace
	}
	baseRoot, err := openTrustedTempBaseRoot(realTmp)
	if err != nil {
		return nil, "", err
	}
	defer baseRoot.Close()

	if create {
		if err := createPrivateDirAt(baseRoot, nsName); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, "", err
		}
	}

	lstatInfo, err := baseRoot.Lstat(nsName)
	if err != nil {
		return nil, "", err
	}
	if lstatInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !lstatInfo.IsDir() {
		return nil, "", errUntrustedNamespace
	}
	if !isFileInfoOwnedByCurrentUser(lstatInfo) {
		return nil, "", errUntrustedNamespace
	}

	nsRoot, err := baseRoot.OpenRoot(nsName)
	if err != nil {
		return nil, "", err
	}
	nsDirFile, err := nsRoot.Open(".")
	if err != nil {
		_ = nsRoot.Close()
		return nil, "", err
	}
	openInfo, statErr := nsDirFile.Stat()
	if statErr != nil || !openInfo.IsDir() || !os.SameFile(lstatInfo, openInfo) {
		_ = nsDirFile.Close()
		_ = nsRoot.Close()
		return nil, "", errUntrustedNamespace
	}
	if err := verifyPrivateNamespaceDir(nsDirFile, openInfo); err != nil {
		_ = nsDirFile.Close()
		_ = nsRoot.Close()
		return nil, "", errors.Join(errUntrustedNamespace, err)
	}
	_ = nsDirFile.Close()
	return nsRoot, filepath.Join(realTmp, nsName), nil
}

func randomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func newSessionNonce() (string, error) {
	tok, err := randomHexToken(16)
	if err != nil {
		return "", err
	}
	return ffmpegHLSNoncePrefix + tok, nil
}

func isValidHexToken32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func isValidSessionNonce(nonce string) bool {
	if !strings.HasPrefix(nonce, ffmpegHLSNoncePrefix) {
		return false
	}
	return isValidHexToken32(strings.TrimPrefix(nonce, ffmpegHLSNoncePrefix))
}

func isValidDirIDField(val string) bool {
	if val == "" || len(val) > 160 {
		return false
	}
	return !strings.ContainsAny(val, "\r\n\x00 \t")
}

// hlsLockState holds the structured session binding persisted inside
// kankan-hls-<rand>.lock via an append-only CRC32-checksummed v3 journal:
//   - nonce: 128-bit random session token matching .kankan-hls.id
//   - stageTok: separate 128-bit secret token naming .marker-<stageTok> and
//     .stage-<stageTok> (persisted & synced BEFORE creating marker or stage dir)
//   - dirID: persistent generation-distinguishing directory ID captured from
//     the created .stage-<stageTok> handle (empty if filesystem lacks persistent
//     generation/birth-time identity)
//   - finalizing: persistent generation-distinguishing directory ID appended &
//     synced right AFTER all non-marker HLS files are drained and BEFORE
//     .kankan-hls.id is unlinked
type hlsLockState struct {
	valid       bool
	empty       bool
	legacyDirID bool
	nonce       string
	stageTok    string
	dirID       string
	finalizing  string
}

func formatLockStateV3Payload(st hlsLockState) string {
	var b strings.Builder
	b.WriteString("nonce=")
	b.WriteString(st.nonce)
	if st.stageTok != "" {
		b.WriteString(" stage=")
		b.WriteString(st.stageTok)
	}
	if st.dirID != "" {
		b.WriteString(" dir_id=")
		b.WriteString(st.dirID)
	}
	if st.finalizing != "" {
		b.WriteString(" finalizing=")
		b.WriteString(st.finalizing)
	}
	return b.String()
}

func formatLockStateV3Record(st hlsLockState) string {
	payload := formatLockStateV3Payload(st)
	sum := crc32.ChecksumIEEE([]byte(payload))
	return fmt.Sprintf("%s%08x %s\n", ffmpegHLSLockV3Prefix, sum, payload)
}

// appendLockState appends a single CRC32-checksummed v3 journal record to
// lockFile and syncs it to disk without ever truncating previous valid records.
// When appending to a non-empty file, it prefixes a leading '\n' so a prior
// torn line lacking a trailing newline can never fuse with and corrupt the
// newly appended record.
func appendLockState(lockFile *os.File, st hlsLockState) error {
	if lockFile == nil || !isValidSessionNonce(st.nonce) {
		return errors.New("invalid lock state")
	}
	if st.stageTok != "" && !isValidHexToken32(st.stageTok) {
		return errors.New("invalid lock state stage token")
	}
	if st.dirID != "" && !isValidDirIDField(st.dirID) {
		return errors.New("invalid lock state dir_id")
	}
	if st.finalizing != "" && !isValidDirIDField(st.finalizing) {
		return errors.New("invalid lock state finalizing")
	}
	off, err := lockFile.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	rec := formatLockStateV3Record(st)
	if off > 0 {
		rec = "\n" + rec
	}
	if _, err := io.WriteString(lockFile, rec); err != nil {
		return err
	}
	return lockFile.Sync()
}

func parseLockStateV3Line(line string) (hlsLockState, bool) {
	line = strings.TrimSuffix(line, "\r")
	if !strings.HasPrefix(line, ffmpegHLSLockV3Prefix) {
		return hlsLockState{}, false
	}
	rest := strings.TrimPrefix(line, ffmpegHLSLockV3Prefix)
	crcHex, payload, ok := strings.Cut(rest, " ")
	if !ok || len(crcHex) != 8 || payload == "" {
		return hlsLockState{}, false
	}
	parsedCRC, err := strconv.ParseUint(crcHex, 16, 32)
	if err != nil {
		return hlsLockState{}, false
	}
	if uint32(parsedCRC) != crc32.ChecksumIEEE([]byte(payload)) {
		return hlsLockState{}, false
	}
	var st hlsLockState
	for _, field := range strings.Split(payload, " ") {
		if field == "" {
			return hlsLockState{}, false
		}
		k, v, hasEq := strings.Cut(field, "=")
		if !hasEq {
			return hlsLockState{}, false
		}
		switch k {
		case "nonce":
			if !isValidSessionNonce(v) || st.nonce != "" {
				return hlsLockState{}, false
			}
			st.nonce = v
		case "stage":
			if !isValidHexToken32(v) || st.stageTok != "" {
				return hlsLockState{}, false
			}
			st.stageTok = v
		case "dir_id":
			if !isValidDirIDField(v) || st.dirID != "" {
				return hlsLockState{}, false
			}
			st.dirID = v
		case "finalizing":
			if !isValidDirIDField(v) || st.finalizing != "" {
				return hlsLockState{}, false
			}
			st.finalizing = v
		default:
			return hlsLockState{}, false
		}
	}
	if !isValidSessionNonce(st.nonce) {
		return hlsLockState{}, false
	}
	st.valid = true
	return st, true
}

func readLockState(lockFile *os.File) (hlsLockState, error) {
	if lockFile == nil {
		return hlsLockState{}, nil
	}
	if _, err := lockFile.Seek(0, io.SeekStart); err != nil {
		return hlsLockState{}, err
	}
	data, readErr := io.ReadAll(io.LimitReader(lockFile, maxFFmpegHLSLockFileLen+1))
	if readErr != nil {
		return hlsLockState{}, readErr
	}
	if len(data) == 0 {
		return hlsLockState{empty: true}, nil
	}
	if len(data) > maxFFmpegHLSLockFileLen {
		return hlsLockState{}, nil
	}
	content := string(data)
	// Parse v3 append-only CRC32 journal: consider ONLY complete
	// newline-terminated lines (ignoring any trailing unterminated segment left
	// behind by a mid-append crash) and return the LAST valid CRC32-verified
	// v3 record.
	var lastV3 hlsLockState
	if lastNL := strings.LastIndexByte(content, '\n'); lastNL >= 0 {
		for _, line := range strings.Split(content[:lastNL], "\n") {
			if st, ok := parseLockStateV3Line(line); ok {
				lastV3 = st
			}
		}
	}
	if lastV3.valid {
		return lastV3, nil
	}

	raw := strings.TrimSpace(content)
	if raw == "" {
		return hlsLockState{}, nil
	}
	// Backwards-compatible v1 single-line nonce format (tolerates a torn
	// trailing v3 journal append after the first newline so an interrupted
	// v1->v3 upgrade never strands the marked session directory).
	firstLine, restAfterFirst, hasMoreLines := strings.Cut(content, "\n")
	trimmedFirst := strings.TrimSpace(firstLine)
	if isValidSessionNonce(trimmedFirst) {
		if !hasMoreLines || isEmptyOrTornV3Suffix(restAfterFirst) {
			return hlsLockState{valid: true, nonce: trimmedFirst}, nil
		}
		return hlsLockState{}, nil
	}
	// Backwards-compatible v2 multi-line format (uses legacy non-generation
	// dir_id such as unix:<dev>:<ino>; never authorizes markerless deletion).
	// Tolerates a torn trailing v3 journal append after the v2 key=value block.
	if trimmedFirst != ffmpegHLSLockV2Header {
		return hlsLockState{}, nil
	}
	var st hlsLockState
	v2Lines := strings.Split(restAfterFirst, "\n")
	for i, line := range v2Lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if isTornV3Line(trimmed) && isEmptyOrTornV3Suffix(strings.Join(v2Lines[i+1:], "\n")) {
			break
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			return hlsLockState{}, nil
		}
		switch k {
		case "nonce":
			if !isValidSessionNonce(v) || st.nonce != "" {
				return hlsLockState{}, nil
			}
			st.nonce = v
		case "dir_id":
			if !isValidDirIDField(v) || st.dirID != "" {
				return hlsLockState{}, nil
			}
			st.dirID = v
		case "finalizing":
			if !isValidDirIDField(v) || st.finalizing != "" {
				return hlsLockState{}, nil
			}
			st.finalizing = v
		default:
			return hlsLockState{}, nil
		}
	}
	if !isValidSessionNonce(st.nonce) {
		return hlsLockState{}, nil
	}
	st.valid = true
	st.legacyDirID = true
	return st, nil
}

func isTornV3Line(trimmed string) bool {
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, ffmpegHLSLockV3Prefix) {
		return true
	}
	// Partial prefix of "v3 " (e.g. "v" or "v3") left by a short write.
	return strings.HasPrefix(ffmpegHLSLockV3Prefix, trimmed)
}

func isEmptyOrTornV3Suffix(suffix string) bool {
	trimmed := strings.TrimSpace(suffix)
	if trimmed == "" {
		return true
	}
	for _, line := range strings.Split(trimmed, "\n") {
		l := strings.TrimSpace(line)
		if l == "" {
			continue
		}
		if !isTornV3Line(l) {
			return false
		}
	}
	return true
}

// ffmpegHLSSessionDir represents an active FFmpeg HLS working directory inside
// the verified private per-user namespace directory, guarded by an exclusively
// locked sibling lock file (kankan-hls-<rand>.lock) carrying a 128-bit random
// session nonce and verified kernel dir_id matching .kankan-hls.id.
type ffmpegHLSSessionDir struct {
	mu            sync.Mutex
	nsRoot        *os.Root
	nsPath        string
	dirName       string
	lockName      string
	state         hlsLockState
	fullDir       string
	lockFile      *os.File
	releaseActive func()
	closed        bool
}

func (h *ffmpegHLSSessionDir) Dir() string {
	if h == nil {
		return ""
	}
	return h.fullDir
}

func (h *ffmpegHLSSessionDir) LockPath() string {
	if h == nil || h.nsPath == "" || h.lockName == "" {
		return ""
	}
	return filepath.Join(h.nsPath, h.lockName)
}

// createLockedFFmpegHLSSessionDir creates and locks a new kankan-hls-* session
// directory inside the verified private per-user namespace under tempBase:
//  1. Acquires bounded, cancellable namespace mutation lock (Unix) and creates
//     & locks kankan-hls-<rand>.lock, verifying its inode via SameFile.
//  2. Appends & syncs a CRC32-checksummed v3 record carrying both the 128-bit
//     session nonce AND a separate 128-bit secret stageTok BEFORE creating any
//     marker or stage directory.
//  3. Creates & populates sibling .marker-<stageTok> (with nonce + Sync),
//     atomically creates & pins .stage-<stageTok> via createPinnedStageDir
//     (single FILE_CREATE handle on Windows; namespace-locked mkdir+O_NOFOLLOW
//     +mode/owner/empty check on Unix), appends & syncs persistent dir_id (when
//     supported by the filesystem), atomically moves .marker-<stageTok> into
//     .stage-<stageTok>/.kankan-hls.id via renameNoReplaceIntoDir, and
//     atomically publishes the verified stage handle to dirName via
//     stageDir.RenameSelfNoReplaceLocked.
//  4. Verifies .kankan-hls.id on the published handle, closes stageDir (freeing
//     its Unix directory flock for crash-supervisor use), and releases the
//     namespace mutation lock.
//  5. On any failure, closes stageDir, cleans up all created artifacts via
//     verified helpers, and retains lockName if any artifact survives.
func createLockedFFmpegHLSSessionDir(tempBase string) (*ffmpegHLSSessionDir, error) {
	return createLockedFFmpegHLSSessionDirContext(context.Background(), tempBase)
}

func createLockedFFmpegHLSSessionDirContext(ctx context.Context, tempBase string) (*ffmpegHLSSessionDir, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	nsRoot, nsPath, err := openOrCreateHLSNamespace(tempBase, true)
	if err != nil {
		return nil, err
	}
	const maxAttempts = 16
	for range maxAttempts {
		if err := ctx.Err(); err != nil {
			_ = nsRoot.Close()
			return nil, err
		}
		tok, err := randomHexToken(16)
		if err != nil {
			_ = nsRoot.Close()
			return nil, err
		}
		nonce, err := newSessionNonce()
		if err != nil {
			_ = nsRoot.Close()
			return nil, err
		}
		stageTok, err := randomHexToken(16)
		if err != nil {
			_ = nsRoot.Close()
			return nil, err
		}
		dirName := ffmpegHLSTempDirPrefix + tok
		stageName := ffmpegHLSStagePrefix + stageTok
		markerName := ffmpegHLSMarkerPrefix + stageTok
		lockName := dirName + ffmpegHLSLockFileSuffix
		fullDir := filepath.Join(nsPath, dirName)

		releaseActive := registerActiveFFmpegHLSDir(fullDir)

		unlockNS, nsLockErr := lockNamespaceMutation(ctx, nsRoot)
		if nsLockErr != nil {
			releaseActive()
			_ = nsRoot.Close()
			return nil, nsLockErr
		}
		nsLocked := true
		releaseNSLock := func() {
			if nsLocked {
				nsLocked = false
				unlockNS()
			}
		}

		lockFile, err := openNewFFmpegHLSLockFile(nsRoot, lockName)
		if err != nil {
			releaseNSLock()
			releaseActive()
			if errors.Is(err, os.ErrExist) {
				continue
			}
			_ = nsRoot.Close()
			return nil, err
		}
		openedInfo, statErr := lockFile.Stat()
		if statErr != nil || !openedInfo.Mode().IsRegular() {
			releaseNSLock()
			_ = lockFile.Close()
			releaseActive()
			_ = nsRoot.Close()
			if statErr != nil {
				return nil, statErr
			}
			return nil, errors.New("created lock file is not regular")
		}
		if testAfterLockOpenBeforeLockFn != nil {
			releaseNSLock()
			testAfterLockOpenBeforeLockFn(nsRoot, lockName)
			unlockNS, nsLockErr = lockNamespaceMutation(ctx, nsRoot)
			if nsLockErr != nil {
				_ = lockFile.Close()
				releaseActive()
				_ = nsRoot.Close()
				return nil, nsLockErr
			}
			nsLocked = true
		}
		if err := tryLockFFmpegHLSFile(lockFile); err != nil {
			releaseNSLock()
			_ = lockFile.Close()
			releaseActive()
			continue
		}
		curInfo, lstatErr := nsRoot.Lstat(lockName)
		if lstatErr != nil || !curInfo.Mode().IsRegular() || !os.SameFile(openedInfo, curInfo) {
			releaseNSLock()
			_ = unlockFFmpegHLSFile(lockFile)
			_ = lockFile.Close()
			releaseActive()
			continue
		}

		st := hlsLockState{valid: true, nonce: nonce, stageTok: stageTok}

		// Helper to abort creation cleanly: releases nsMutationLock first (no
		// recursive locking), cleans any created artifacts via verified helpers,
		// and ONLY removes lockName if ALL artifacts are confirmed gone!
		abortAttempt := func() {
			releaseNSLock()
			if ctx.Err() != nil {
				_ = unlockFFmpegHLSFile(lockFile)
				_ = lockFile.Close()
				releaseActive()
				return
			}
			allGone, _, _, _ := removeLockedNamespaceSessionDir(ctx, nsRoot, dirName, lockFile, st)
			_ = releaseAndRemoveLockFile(ctx, nsRoot, lockName, lockFile, allGone)
			releaseActive()
		}

		// 1. Append & sync nonce + secret stageTok into lockFile BEFORE
		// creating any sibling marker or stage directory.
		if err := appendLockState(lockFile, st); err != nil {
			abortAttempt()
			_ = nsRoot.Close()
			return nil, err
		}

		// 2. Create & populate sibling .marker-<stageTok> (written & synced
		// BEFORE it is ever moved into .stage-<stageTok>).
		if err := createPrivateMarkerFile(nsRoot, markerName, nonce+"\n"); err != nil {
			abortAttempt()
			if errors.Is(err, os.ErrExist) {
				continue
			}
			_ = nsRoot.Close()
			return nil, err
		}

		// 3. Atomically create & pin .stage-<stageTok> WITHOUT closing and
		// reopening (single FILE_CREATE handle on Windows; namespace-locked
		// mkdir + O_NOFOLLOW + mode/owner/empty verification on Unix).
		stageDir, createStageErr := createPinnedStageDir(ctx, nsRoot, stageName)
		if createStageErr != nil {
			abortAttempt()
			if errors.Is(createStageErr, os.ErrExist) {
				continue
			}
			_ = nsRoot.Close()
			return nil, createStageErr
		}

		// 4. Append & sync persistent generation-distinguishing dir_id (when
		// supported by the filesystem) BEFORE moving .marker-<stageTok> in.
		if stageDir.HasPersistentGen() && stageDir.DirID() != "" {
			st.dirID = stageDir.DirID()
			if err := appendLockState(lockFile, st); err != nil {
				_ = stageDir.Close()
				abortAttempt()
				_ = nsRoot.Close()
				return nil, err
			}
		}

		// 5. Atomically move populated .marker-<stageTok> into stageDir as
		// .kankan-hls.id (never overwriting).
		if err := renameNoReplaceIntoDir(nsRoot, markerName, stageDir, ffmpegHLSIDFileName); err != nil {
			_ = stageDir.Close()
			abortAttempt()
			_ = nsRoot.Close()
			return nil, err
		}

		// 6. Atomically publish the verified open stageDir handle directly to
		// dirName (never closing/reopening on Windows; re-verifying SameFile
		// under the still-held namespace mutation lock on Unix).
		if testBeforePublishStageFn != nil {
			testBeforePublishStageFn(nsRoot, stageName, dirName)
		}
		if err := stageDir.RenameSelfNoReplaceLocked(nsRoot, stageName, dirName); err != nil {
			_ = stageDir.Close()
			abortAttempt()
			if errors.Is(err, os.ErrExist) {
				continue
			}
			_ = nsRoot.Close()
			return nil, err
		}

		// 7. Verify marker nonce directly on the published pinned handle, then
		// close stageDir (releasing its Unix directory flock for winproc).
		nonceOK, _ := stageDir.VerifyMarkerNonce(nonce)
		_ = stageDir.Close()
		if !nonceOK {
			abortAttempt()
			_ = nsRoot.Close()
			return nil, errors.New("published HLS session directory failed marker verification")
		}

		releaseNSLock()
		return &ffmpegHLSSessionDir{
			nsRoot:        nsRoot,
			nsPath:        nsPath,
			dirName:       dirName,
			lockName:      lockName,
			state:         st,
			fullDir:       fullDir,
			lockFile:      lockFile,
			releaseActive: releaseActive,
		}, nil
	}
	_ = nsRoot.Close()
	return nil, errors.New("failed to allocate unique HLS session directory")
}

// CleanupAndClose atomically renames the session directory to its cleanup name
// without overwriting any existing entry, verifies moved inode identity AND
// nonce marker, drains only verified flat regular HLS artifacts (appending
// finalizing=<dirID> before unlinking .kankan-hls.id when persistent generation
// identity is available), removes the empty directory via
// pinnedSessionDir.DeleteSelf, and then removes and closes the sibling lock
// file—all while holding the exclusive OS lock.
func (h *ffmpegHLSSessionDir) CleanupAndClose() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	nsRoot := h.nsRoot
	dirName := h.dirName
	lockName := h.lockName
	state := h.state
	lockFile := h.lockFile
	releaseActive := h.releaseActive
	h.nsRoot = nil
	h.lockFile = nil
	h.releaseActive = nil
	h.mu.Unlock()

	defer func() {
		if nsRoot != nil {
			_ = nsRoot.Close()
		}
		if releaseActive != nil {
			releaseActive()
		}
	}()

	dirRemoved := false
	if nsRoot != nil && dirName != "" {
		for attempt := 1; attempt <= relayTempDirRemovalAttempts; attempt++ {
			gone, _, _, _ := removeLockedNamespaceSessionDir(context.Background(), nsRoot, dirName, lockFile, state)
			if gone {
				dirRemoved = true
				break
			}
			if attempt < relayTempDirRemovalAttempts {
				time.Sleep(relayTempDirRemovalDelay)
			}
		}
	}

	_ = releaseAndRemoveLockFile(context.Background(), nsRoot, lockName, lockFile, dirRemoved)
}

// CloseLockOnly releases the OS lock and closes open handles without removing
// the directory. Used in tests to simulate a sudden process crash where the
// kernel releases the lock while the session directory and lock file remain.
func (h *ffmpegHLSSessionDir) CloseLockOnly() {
	if h == nil {
		return
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	nsRoot := h.nsRoot
	lockFile := h.lockFile
	releaseActive := h.releaseActive
	h.nsRoot = nil
	h.lockFile = nil
	h.releaseActive = nil
	h.mu.Unlock()

	if lockFile != nil {
		_ = unlockFFmpegHLSFile(lockFile)
		_ = lockFile.Close()
	}
	if nsRoot != nil {
		_ = nsRoot.Close()
	}
	if releaseActive != nil {
		releaseActive()
	}
}

// releaseAndRemoveLockFile removes lockName STRICTLY WHILE holding the
// exclusive lock on lockFile (never after unlocking/closing)—using handle-bound
// delete disposition on Windows and bounded namespace-mutation-locked
// SameFile-verified unlinkat on Unix—and then unlocks and closes lockFile.
func releaseAndRemoveLockFile(ctx context.Context, nsRoot *os.Root, lockName string, lockFile *os.File, removeFile bool) error {
	var unlinkErr error
	if removeFile && nsRoot != nil && lockName != "" && lockFile != nil {
		if ctx != nil && ctx.Err() != nil {
			unlinkErr = ctx.Err()
		}
		if unlinkErr == nil && testBeforeLockUnlinkFn != nil {
			if injErr := testBeforeLockUnlinkFn(lockName); injErr != nil {
				unlinkErr = injErr
			}
		}
		if unlinkErr == nil {
			if err := deleteLockedFileByHandle(ctx, nsRoot, lockName, lockFile); err != nil && !errors.Is(err, os.ErrNotExist) {
				unlinkErr = err
			}
		}
	}
	if lockFile != nil {
		_ = unlockFFmpegHLSFile(lockFile)
		_ = lockFile.Close()
	}
	return unlinkErr
}

// Process-wide startup reclamation coordinator shared across all live
// RelayServer instances. The background scan runs under a coordinator context
// cancelled ONLY when activeRelays drops to 0. If a new RelayServer attaches
// while a previous run is stopping/cancelling, it receives nextRunDone and the
// exiting goroutine seamlessly hands off to a fresh replacement run. If the
// last relay detaches while nextRunDone is queued, detach immediately closes
// and clears nextRunDone and waits ONLY for the dying runDone.
var startupHLSReclaim = struct {
	mu           sync.Mutex
	activeRelays int
	done         bool
	inFlight     bool
	stopping     bool
	cancel       context.CancelFunc
	runDone      chan struct{}
	nextRunDone  chan struct{}
	nextTempBase string
	nextOpts     ffmpegHLSReclaimOptions
}{}

// Test seams (nil in production).
var (
	testBeforeDrainEntryFn           func(child string)
	testBeforeRenameFn               func(nsRoot *os.Root, dirName, cleanupName string)
	testAfterLockOpenBeforeLockFn    func(nsRoot *os.Root, lockName string)
	testBeforePublishStageFn         func(nsRoot *os.Root, stageName, dirName string)
	testAfterUnlinkMarkerBeforeDelFn func(name string) error
	testBeforeNamespaceReaddirFn     func() error
	testBeforeLockUnlinkFn           func(lockName string) error
	testStartupReclaimOpts           func() ffmpegHLSReclaimOptions
)

func launchStartupReclaimRunLocked(myDone chan struct{}, tempBase string, opts ffmpegHLSReclaimOptions) {
	ctx, cancel := context.WithCancel(context.Background())
	startupHLSReclaim.inFlight = true
	startupHLSReclaim.stopping = false
	startupHLSReclaim.cancel = cancel
	startupHLSReclaim.runDone = myDone

	go func() {
		defer cancel()
		completed := runStartupReclaimLoop(ctx, tempBase, opts)

		startupHLSReclaim.mu.Lock()
		finishedCleanly := completed && ctx.Err() == nil && !startupHLSReclaim.stopping
		if finishedCleanly {
			startupHLSReclaim.done = true
		}
		close(myDone)

		if startupHLSReclaim.nextRunDone != nil {
			nextDone := startupHLSReclaim.nextRunDone
			nextBase := startupHLSReclaim.nextTempBase
			nextOpts := startupHLSReclaim.nextOpts
			startupHLSReclaim.nextRunDone = nil
			startupHLSReclaim.nextTempBase = ""
			startupHLSReclaim.nextOpts = ffmpegHLSReclaimOptions{}
			if !startupHLSReclaim.done && startupHLSReclaim.activeRelays > 0 {
				launchStartupReclaimRunLocked(nextDone, nextBase, nextOpts)
				startupHLSReclaim.mu.Unlock()
				return
			}
			close(nextDone)
		}

		startupHLSReclaim.inFlight = false
		startupHLSReclaim.stopping = false
		startupHLSReclaim.cancel = nil
		startupHLSReclaim.runDone = nil
		startupHLSReclaim.mu.Unlock()
	}()
}

// attachStartupReclaimFFmpegHLSDirs registers a live RelayServer with the
// process-wide startup reclamation coordinator, starting the asynchronous
// bounded reclamation loop if it has not yet completed cleanly and is not
// currently running (or chaining a successor run if the current run is
// stopping).
func attachStartupReclaimFFmpegHLSDirs() (<-chan struct{}, func()) {
	startupHLSReclaim.mu.Lock()
	startupHLSReclaim.activeRelays++
	var attachedDone chan struct{}
	if !startupHLSReclaim.done {
		var opts ffmpegHLSReclaimOptions
		if testStartupReclaimOpts != nil {
			opts = testStartupReclaimOpts()
		}
		switch {
		case !startupHLSReclaim.inFlight:
			attachedDone = make(chan struct{})
			launchStartupReclaimRunLocked(attachedDone, os.TempDir(), opts)
		case startupHLSReclaim.stopping:
			if startupHLSReclaim.nextRunDone == nil {
				startupHLSReclaim.nextRunDone = make(chan struct{})
				startupHLSReclaim.nextTempBase = os.TempDir()
				startupHLSReclaim.nextOpts = opts
			}
			attachedDone = startupHLSReclaim.nextRunDone
		default:
			attachedDone = startupHLSReclaim.runDone
		}
	}
	startupHLSReclaim.mu.Unlock()

	var detachOnce sync.Once
	detach := func() {
		detachOnce.Do(func() {
			startupHLSReclaim.mu.Lock()
			if startupHLSReclaim.activeRelays > 0 {
				startupHLSReclaim.activeRelays--
			}
			if startupHLSReclaim.activeRelays > 0 {
				startupHLSReclaim.mu.Unlock()
				return
			}
			if startupHLSReclaim.nextRunDone != nil {
				close(startupHLSReclaim.nextRunDone)
				startupHLSReclaim.nextRunDone = nil
				startupHLSReclaim.nextTempBase = ""
				startupHLSReclaim.nextOpts = ffmpegHLSReclaimOptions{}
			}
			var waitCh chan struct{}
			if startupHLSReclaim.inFlight {
				startupHLSReclaim.stopping = true
				if startupHLSReclaim.cancel != nil {
					startupHLSReclaim.cancel()
				}
				waitCh = startupHLSReclaim.runDone
			}
			startupHLSReclaim.mu.Unlock()
			if waitCh != nil {
				<-waitCh
			}
		})
	}
	return attachedDone, detach
}

type ffmpegHLSReclaimOptions struct {
	maxScanEntries    int
	maxCandidates     int
	followUpDelay     time.Duration
	ioErrorRetryDelay time.Duration
	maxIOErrorRetries int
	maxRecheckPasses  int
}

func (o ffmpegHLSReclaimOptions) normalized() ffmpegHLSReclaimOptions {
	if o.maxScanEntries <= 0 {
		o.maxScanEntries = defaultHLSReclaimMaxScanEntries
	}
	if o.maxCandidates <= 0 {
		o.maxCandidates = defaultHLSReclaimMaxCandidates
	}
	if o.followUpDelay <= 0 {
		o.followUpDelay = defaultHLSReclaimFollowUpDelay
	}
	if o.ioErrorRetryDelay <= 0 {
		o.ioErrorRetryDelay = defaultHLSReclaimIOErrorRetry
	}
	if o.maxIOErrorRetries <= 0 {
		o.maxIOErrorRetries = defaultHLSReclaimMaxIOErrorRetry
	}
	if o.maxRecheckPasses <= 0 {
		o.maxRecheckPasses = defaultHLSReclaimMaxRecheckPasses
	}
	return o
}

// ReclaimStaleFFmpegHLSDirs scans the verified private per-user namespace under
// tempBase (defaulting to os.TempDir() when empty) for orphaned lock-backed
// FFmpeg HLS session directories left behind by interrupted sessions and safely
// removes them, returning the number of reclaimed directories.
//
// Legacy lockless directories and unverified empty directories are NEVER
// deleted. Every reclaimed directory must carry a verified matching 128-bit
// session nonce (.kankan-hls.id) or a matching recorded dir_id/finalizing
// binding inside its sibling lock file.
func ReclaimStaleFFmpegHLSDirs(tempBase string) int {
	res := reclaimStaleFFmpegHLSDirsOnce(context.Background(), tempBase, ffmpegHLSReclaimOptions{})
	return res.reclaimed
}

var lastReclaimDiag atomic.Pointer[string]

func noteReclaimDiag(step string, err error) {
	msg := step
	if err != nil {
		msg = fmt.Sprintf("%s: %v", step, err)
	}
	lastReclaimDiag.Store(&msg)
}

func readReclaimDiag() string {
	if p := lastReclaimDiag.Load(); p != nil {
		return *p
	}
	return ""
}

type reclaimSliceResult struct {
	reclaimed  int
	incomplete bool
	hadIOErr   bool
	cancelled  bool
	lastErr    string
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type namespaceCursorStatus int

const (
	cursorReady namespaceCursorStatus = iota + 1
	cursorNotExist
	cursorUntrusted
	cursorIOError
)

type dirScanCursor struct {
	root      *os.Root
	dir       *os.File
	path      string
	pending   []string
	eof       bool
	reclaimed int
}

func (c *dirScanCursor) done() bool {
	return c == nil || (c.eof && len(c.pending) == 0)
}

func (c *dirScanCursor) close() {
	if c == nil {
		return
	}
	c.pending = nil
	if c.dir != nil {
		_ = c.dir.Close()
		c.dir = nil
	}
	if c.root != nil {
		_ = c.root.Close()
		c.root = nil
	}
}

func openNamespaceReclaimCursor(tempBase string) (*dirScanCursor, namespaceCursorStatus) {
	realTmp, err := canonicalizeTempBase(tempBase)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, cursorNotExist
		}
		return nil, cursorIOError
	}
	nsRoot, nsPath, err := openOrCreateHLSNamespace(realTmp, false)
	if err != nil {
		switch {
		case errors.Is(err, os.ErrNotExist):
			return nil, cursorNotExist
		case errors.Is(err, errUntrustedTempBase), errors.Is(err, errUntrustedNamespace):
			return nil, cursorUntrusted
		default:
			return nil, cursorIOError
		}
	}
	nsDir, err := nsRoot.Open(".")
	if err != nil {
		_ = nsRoot.Close()
		return nil, cursorIOError
	}
	return &dirScanCursor{
		root: nsRoot,
		dir:  nsDir,
		path: nsPath,
	}, cursorReady
}

func reopenNamespaceCursor(cur *dirScanCursor) bool {
	if cur == nil || cur.root == nil {
		return false
	}
	if cur.dir != nil {
		_ = cur.dir.Close()
		cur.dir = nil
	}
	d, err := cur.root.Open(".")
	if err != nil {
		return false
	}
	cur.dir = d
	cur.pending = nil
	cur.eof = false
	cur.reclaimed = 0
	return true
}

func reclaimStaleFFmpegHLSDirsOnce(ctx context.Context, tempBase string, opts ffmpegHLSReclaimOptions) reclaimSliceResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return reclaimSliceResult{cancelled: true, incomplete: true}
	}
	opts = opts.normalized()
	cur, status := openNamespaceReclaimCursor(tempBase)
	switch status {
	case cursorReady:
		defer cur.close()
		return runReclaimSlice(ctx, cur, opts)
	case cursorIOError:
		return reclaimSliceResult{hadIOErr: true, incomplete: true}
	default:
		return reclaimSliceResult{}
	}
}

func runStartupReclaimLoop(ctx context.Context, tempBase string, opts ffmpegHLSReclaimOptions) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return false
	}
	opts = opts.normalized()

	for attempt := 0; attempt <= opts.maxIOErrorRetries; attempt++ {
		if ctx.Err() != nil {
			return false
		}
		cur, status := openNamespaceReclaimCursor(tempBase)
		switch status {
		case cursorNotExist:
			return ctx.Err() == nil
		case cursorUntrusted:
			return false
		case cursorIOError:
			if attempt >= opts.maxIOErrorRetries || !sleepWithContext(ctx, opts.ioErrorRetryDelay) {
				return false
			}
		case cursorReady:
			completed, retryable := drainNamespaceCursorToCompletion(ctx, cur, opts)
			cur.close()
			if completed {
				return ctx.Err() == nil
			}
			if !retryable || ctx.Err() != nil || attempt >= opts.maxIOErrorRetries {
				return false
			}
			if !sleepWithContext(ctx, opts.ioErrorRetryDelay) {
				return false
			}
		}
	}
	return false
}

func drainNamespaceCursorToCompletion(ctx context.Context, cur *dirScanCursor, opts ffmpegHLSReclaimOptions) (completed bool, retryableIOErr bool) {
	rechecks := 0
	for {
		if ctx.Err() != nil {
			return false, false
		}
		res := runReclaimSlice(ctx, cur, opts)
		if res.cancelled || ctx.Err() != nil {
			return false, false
		}
		if res.hadIOErr {
			return false, true
		}
		if !cur.done() {
			if !sleepWithContext(ctx, opts.followUpDelay) {
				return false, false
			}
			continue
		}
		if cur.reclaimed > 0 {
			rechecks++
			if rechecks > opts.maxRecheckPasses {
				return false, false
			}
			if !reopenNamespaceCursor(cur) {
				return false, true
			}
			if !sleepWithContext(ctx, opts.followUpDelay) {
				return false, false
			}
			continue
		}
		return true, false
	}
}

func runReclaimSlice(ctx context.Context, cur *dirScanCursor, opts ffmpegHLSReclaimOptions) reclaimSliceResult {
	var res reclaimSliceResult
	scanned := 0
	candidates := 0

	for !cur.done() {
		if ctx.Err() != nil {
			res.cancelled = true
			res.incomplete = true
			return res
		}
		var names []string
		if len(cur.pending) > 0 {
			names = cur.pending
			cur.pending = nil
		} else {
			if scanned >= opts.maxScanEntries || candidates >= opts.maxCandidates {
				res.incomplete = true
				return res
			}
			if testBeforeNamespaceReaddirFn != nil {
				if injErr := testBeforeNamespaceReaddirFn(); injErr != nil {
					res.hadIOErr = true
					res.incomplete = true
					return res
				}
			}
			batch := min(hlsReclaimReadDirBatchSize, opts.maxScanEntries-scanned)
			var readErr error
			names, readErr = cur.dir.Readdirnames(batch)
			scanned += len(names)
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					cur.eof = true
				} else {
					res.hadIOErr = true
					res.incomplete = true
					return res
				}
			} else if len(names) == 0 {
				cur.eof = true
			}
		}
		for i, name := range names {
			if ctx.Err() != nil {
				cur.pending = names[i:]
				res.cancelled = true
				res.incomplete = true
				return res
			}
			if !isNamespaceLockFileName(name) {
				continue
			}
			if candidates >= opts.maxCandidates {
				cur.pending = names[i:]
				res.incomplete = true
				return res
			}
			candidates++

			reclaimed, hadTransientErr, cancelled := reclaimLockedNamespaceEntry(ctx, cur.root, cur.path, name)
			if cancelled || ctx.Err() != nil {
				cur.pending = names[i:]
				res.cancelled = true
				res.incomplete = true
				return res
			}
			if hadTransientErr {
				res.hadIOErr = true
				res.lastErr = readReclaimDiag()
			}
			if reclaimed {
				res.reclaimed++
				cur.reclaimed++
			}
		}
	}

	if !cur.done() {
		res.incomplete = true
	}
	return res
}

func isCandidateFFmpegHLSDirName(name string) bool {
	if !isSafeSinglePathComponent(name) {
		return false
	}
	if len(name) <= len(ffmpegHLSTempDirPrefix) {
		return false
	}
	if !strings.HasPrefix(name, ffmpegHLSTempDirPrefix) {
		return false
	}
	if strings.HasSuffix(name, ffmpegHLSLockFileSuffix) {
		return false
	}
	return true
}

func isNamespaceLockFileName(name string) bool {
	if !isSafeSinglePathComponent(name) {
		return false
	}
	if !strings.HasSuffix(name, ffmpegHLSLockFileSuffix) {
		return false
	}
	base := strings.TrimSuffix(name, ffmpegHLSLockFileSuffix)
	return isCandidateFFmpegHLSDirName(base)
}

func reclaimLockedNamespaceEntry(ctx context.Context, nsRoot *os.Root, nsPath, lockName string) (reclaimed bool, hadTransientErr bool, cancelled bool) {
	if ctx.Err() != nil {
		return false, false, true
	}
	if !ffmpegHLSLocksSupported {
		return false, false, false
	}
	dirName := strings.TrimSuffix(lockName, ffmpegHLSLockFileSuffix)
	fullDir := filepath.Join(nsPath, dirName)
	if isActiveFFmpegHLSDir(fullDir) {
		return false, false, false
	}

	lockInfo, err := nsRoot.Lstat(lockName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false, false
		}
		return false, true, false
	}
	if !lockInfo.Mode().IsRegular() || !isFileInfoOwnedByCurrentUser(lockInfo) {
		return false, false, false
	}

	f, err := openExistingFFmpegHLSLockFile(nsRoot, lockName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isSymlinkOpenErr(err) {
			return false, false, false
		}
		noteReclaimDiag("openExistingLock", err)
		return false, true, false
	}
	openedInfo, statErr := f.Stat()
	if statErr != nil {
		_ = f.Close()
		noteReclaimDiag("lockStat", statErr)
		return false, true, false
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(lockInfo, openedInfo) || !verifyRegularFileHandleOwnedByCurrentUser(f) {
		_ = f.Close()
		return false, false, false
	}
	if testAfterLockOpenBeforeLockFn != nil {
		testAfterLockOpenBeforeLockFn(nsRoot, lockName)
	}
	if lockErr := tryLockFFmpegHLSFile(f); lockErr != nil {
		_ = f.Close()
		if isLockContentionErr(lockErr) {
			return false, false, false
		}
		noteReclaimDiag("tryLock", lockErr)
		return false, true, false
	}
	curInfo, curErr := nsRoot.Lstat(lockName)
	if curErr != nil {
		_ = unlockFFmpegHLSFile(f)
		_ = f.Close()
		if errors.Is(curErr, os.ErrNotExist) {
			return false, false, false
		}
		noteReclaimDiag("lstatAfterLock", curErr)
		return false, true, false
	}
	if !curInfo.Mode().IsRegular() || !os.SameFile(openedInfo, curInfo) {
		_ = unlockFFmpegHLSFile(f)
		_ = f.Close()
		return false, false, false
	}
	if isActiveFFmpegHLSDir(fullDir) {
		_ = unlockFFmpegHLSFile(f)
		_ = f.Close()
		return false, false, false
	}

	gone, removedDir, dirTransientErr, wasCancelled := removeLockedNamespaceSessionDir(ctx, nsRoot, dirName, f, hlsLockState{})
	if wasCancelled || ctx.Err() != nil {
		_ = unlockFFmpegHLSFile(f)
		_ = f.Close()
		return false, false, true
	}
	unlinkErr := releaseAndRemoveLockFile(ctx, nsRoot, lockName, f, gone)
	if isCancellationErr(ctx, unlinkErr) {
		return false, false, true
	}
	if dirTransientErr || unlinkErr != nil {
		return gone && removedDir && unlinkErr == nil, true, false
	}
	return gone && removedDir, false, false
}

// removeLockedNamespaceSessionDir removes dirName (plus any crash-interrupted
// .stage-<stageTok>, .marker-<stageTok>, or .cleanup-<dirName>) inside the
// verified private namespace nsRoot while the caller holds the exclusive lock
// on lockFile (dirName+".lock").
//
// Strictly requires independent session binding for EVERY directory deletion
// (zero unverified empty-directory deletion exceptions), and always recovers
// .stage-<stageTok> BEFORE removing .marker-<stageTok>:
//   - .stage-<stageTok>: (a) .kankan-hls.id == nonce (and persistent dirID match
//     if set), OR (b) persistent dir_id match + empty, OR (c) persistent
//     finalizing match + empty, OR (d) dir_id == "" && verified .marker-<stageTok>
//     carrying nonce && empty.
//   - .marker-<stageTok>: removed ONLY AFTER .stage-<stageTok> is gone, and only
//     if regular, non-symlink, owner-owned, content == nonce.
//   - .cleanup-<dirName>: .kankan-hls.id == nonce (and persistent dirID match if
//     set) OR (persistent finalizing match + empty).
//   - dirName: MUST have verified .kankan-hls.id == nonce (and persistent dirID
//     match if set) -> direct RenameSelfNoReplace(dirName -> cleanupName) ->
//     drain flat HLS files on that SAME pinned handle -> append finalizing=<dirID>
//     (when HasPersistentGen) -> unlink .kankan-hls.id -> DeleteSelf.
//   - Pre-upgrade 0-byte or corrupt lock files: NEVER delete any directory;
//     only remove the lock if NO associated entry exists.
func removeLockedNamespaceSessionDir(ctx context.Context, nsRoot *os.Root, dirName string, lockFile *os.File, knownState hlsLockState) (gone bool, removedDir bool, transientErr bool, cancelled bool) {
	if ctx.Err() != nil {
		return false, false, false, true
	}
	if !isSafeSinglePathComponent(dirName) {
		return false, false, false, false
	}
	cleanupName := ffmpegHLSCleanupPrefix + dirName

	st := knownState
	if !st.valid {
		var readErr error
		st, readErr = readLockState(lockFile)
		if readErr != nil {
			noteReclaimDiag("readLockState", readErr)
			return false, false, true, false
		}
	}

	var stageName, markerName string
	if st.valid && st.stageTok != "" {
		stageName = ffmpegHLSStagePrefix + st.stageTok
		markerName = ffmpegHLSMarkerPrefix + st.stageTok
	} else {
		// Backwards-compatible pre-v3 stage/marker names derived from dirName.
		stageName = ffmpegHLSStagePrefix + dirName
		markerName = ffmpegHLSMarkerPrefix + dirName
	}

	stageExists, stageErr := entryExistsInRoot(nsRoot, stageName)
	if stageErr != nil {
		return false, false, true, false
	}
	markerExists, markerErr := entryExistsInRoot(nsRoot, markerName)
	if markerErr != nil {
		return false, false, true, false
	}
	cleanupExists, cleanupErr := entryExistsInRoot(nsRoot, cleanupName)
	if cleanupErr != nil {
		return false, false, true, false
	}
	srcExists, srcStatErr := entryExistsInRoot(nsRoot, dirName)
	if srcStatErr != nil {
		return false, false, true, false
	}
	if !stageExists && !markerExists && !cleanupExists && !srcExists {
		return true, false, false, false
	}
	if !st.valid {
		// Pre-upgrade 0-byte or corrupt lock file: refuse to delete any
		// unbound directory or marker.
		return false, false, false, false
	}

	// 1. Recover any crash-interrupted .stage-<stageTok> FIRST (preserving
	// sibling .marker-<stageTok> until stage recovery finishes).
	if stageExists {
		markerVerified := false
		if st.dirID == "" && st.stageTok != "" && markerExists {
			var mvTransient bool
			markerVerified, mvTransient = verifySiblingMarkerFile(nsRoot, markerName, st.nonce)
			if mvTransient {
				return false, false, true, false
			}
		}
		ok, hadTransient, wasCancelled := drainAndRemovePinnedDir(ctx, nsRoot, stageName, lockFile, &st, pinnedDirRecoveryOpts{
			isStage:                true,
			markerVerifiedForStage: markerVerified,
		})
		if wasCancelled || ctx.Err() != nil {
			return false, false, false, true
		}
		if !ok {
			return false, false, hadTransient, false
		}
		removedDir = true
	}

	// 2. ONLY AFTER .stage-<stageTok> is confirmed gone, clean any leftover
	// sibling .marker-<stageTok> (regular, non-symlink, owner-owned, == nonce).
	if markerExists {
		ok, hadTransient, wasCancelled := removeVerifiedSiblingMarkerFile(ctx, nsRoot, markerName, st.nonce)
		if wasCancelled || ctx.Err() != nil {
			return false, removedDir, false, true
		}
		if !ok {
			return false, removedDir, hadTransient, false
		}
	}

	// 3. Clean any crash-interrupted .cleanup-<dirName>.
	if cleanupExists {
		ok, hadTransient, wasCancelled := drainAndRemovePinnedDir(ctx, nsRoot, cleanupName, lockFile, &st, pinnedDirRecoveryOpts{})
		if wasCancelled || ctx.Err() != nil {
			return false, removedDir, false, true
		}
		if !ok {
			return false, removedDir, hadTransient, false
		}
		if _, err := nsRoot.Lstat(cleanupName); !errors.Is(err, os.ErrNotExist) {
			return false, removedDir, err != nil, false
		}
		removedDir = true
	}

	if !srcExists {
		return true, removedDir, false, false
	}

	// 4. Open dirName via single pinnedSessionDir and strictly verify
	// .kankan-hls.id == st.nonce (and dir_id match if recorded).
	srcDir, err := openPinnedSessionDir(nsRoot, dirName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, removedDir, false, false
		}
		if isValidationRejectionErr(err) {
			return false, removedDir, false, false
		}
		noteReclaimDiag("openPinnedSessionDir", err)
		return false, removedDir, true, false
	}
	srcOwned := true
	defer func() {
		if srcOwned {
			_ = srcDir.Close()
		}
	}()

	nonceMatch, nonceTransient := srcDir.VerifyMarkerNonce(st.nonce)
	if nonceTransient {
		noteReclaimDiag("verifyMarkerNonce", nil)
		return false, removedDir, true, false
	}
	if !nonceMatch {
		// Strictly refuse any dirName without matching .kankan-hls.id!
		return false, removedDir, false, false
	}
	if !dirMatchesRecordedID(srcDir, st, true) {
		return false, removedDir, false, false
	}

	// 5. Rename the verified open handle directly (Windows: NtSetInformationFile
	// on srcDir.file; Unix: SameFile-verified rename under bounded nsMutationLock
	// keeping srcDir open and flocked).
	if testBeforeRenameFn != nil {
		testBeforeRenameFn(nsRoot, dirName, cleanupName)
	}
	renameErr := srcDir.RenameSelfNoReplace(ctx, nsRoot, dirName, cleanupName)
	if renameErr != nil {
		if isCancellationErr(ctx, renameErr) {
			return false, removedDir, false, true
		}
		if errors.Is(renameErr, os.ErrNotExist) {
			_, sErr := nsRoot.Lstat(dirName)
			_, cErr := nsRoot.Lstat(cleanupName)
			if errors.Is(sErr, os.ErrNotExist) && errors.Is(cErr, os.ErrNotExist) {
				return true, removedDir, false, false
			}
			noteReclaimDiag("renameSelfNotExist", renameErr)
			return false, removedDir, true, false
		}
		if errors.Is(renameErr, os.ErrExist) || isValidationRejectionErr(renameErr) {
			return false, removedDir, false, false
		}
		noteReclaimDiag("renameSelf", renameErr)
		return false, removedDir, true, false
	}

	// 6. Drain and delete directly on that SAME already-verified pinned handle
	// without closing and reopening cleanupName!
	srcOwned = false
	ok, hadTransient, wasCancelled := drainAndDeleteOpenPinnedDir(ctx, nsRoot, cleanupName, srcDir, lockFile, &st, false)
	if wasCancelled || ctx.Err() != nil {
		return false, removedDir, false, true
	}
	if !ok {
		return false, removedDir, hadTransient, false
	}
	return true, true, false, false
}

func entryExistsInRoot(root *os.Root, name string) (bool, error) {
	_, err := root.Lstat(name)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// dirMatchesRecordedID reports whether dir matches st.dirID (when set):
//   - Always accepts an exact match against a persistent generation identity.
//   - When markerVerified is true (.kankan-hls.id == st.nonce has ALREADY been
//     verified inside dir), also accepts legacy v2 IDs (unix:<dev>:<ino>) and
//     prior birth-time-only v3 IDs (e.g. linux:<dev>:<ino>:0:<bSec>:<bNsec>) so
//     marked pre-upgrade sessions are reclaimed cleanly rather than stranded.
//   - Markerless deletion (markerVerified == false) strictly requires a v3
//     persistent generation identity.
func dirMatchesRecordedID(dir *pinnedSessionDir, st hlsLockState, markerVerified bool) bool {
	if st.dirID == "" {
		return true
	}
	if dir == nil {
		return false
	}
	if !st.legacyDirID && dir.HasPersistentGen() && dir.DirID() != "" && dir.DirID() == st.dirID {
		return true
	}
	if markerVerified {
		if dir.DirID() != "" && dir.DirID() == st.dirID {
			return true
		}
		if dir.MatchesLegacyDirID(st.dirID) {
			return true
		}
	}
	return false
}

func verifySiblingMarkerFile(nsRoot *os.Root, markerName, expectedNonce string) (valid bool, transientErr bool) {
	info, err := nsRoot.Lstat(markerName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, false
		}
		return false, true
	}
	if !info.Mode().IsRegular() || !isFileInfoOwnedByCurrentUser(info) {
		return false, false
	}
	f, err := openExistingFFmpegHLSLockFile(nsRoot, markerName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || isSymlinkOpenErr(err) {
			return false, false
		}
		return false, true
	}
	defer f.Close()

	openedInfo, statErr := f.Stat()
	if statErr != nil {
		return false, true
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) || !verifyRegularFileHandleOwnedByCurrentUser(f) {
		return false, false
	}
	buf := make([]byte, maxFFmpegHLSNonceFileLen+2)
	n, readErr := f.Read(buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, true
	}
	return strings.TrimSpace(string(buf[:n])) == expectedNonce, false
}

func removeVerifiedSiblingMarkerFile(ctx context.Context, nsRoot *os.Root, markerName, expectedNonce string) (removed bool, transientErr bool, cancelled bool) {
	if ctx.Err() != nil {
		return false, false, true
	}
	info, err := nsRoot.Lstat(markerName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, false, false
		}
		return false, true, false
	}
	if !info.Mode().IsRegular() || !isFileInfoOwnedByCurrentUser(info) {
		return false, false, false
	}
	f, err := openExistingFFmpegHLSLockFile(nsRoot, markerName)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, false, false
		}
		if isSymlinkOpenErr(err) {
			return false, false, false
		}
		return false, true, false
	}
	defer f.Close()

	openedInfo, statErr := f.Stat()
	if statErr != nil {
		return false, true, false
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) || !verifyRegularFileHandleOwnedByCurrentUser(f) {
		return false, false, false
	}
	buf := make([]byte, maxFFmpegHLSNonceFileLen+2)
	n, readErr := f.Read(buf)
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return false, true, false
	}
	if strings.TrimSpace(string(buf[:n])) != expectedNonce {
		return false, false, false
	}
	if err := deleteLockedFileByHandle(ctx, nsRoot, markerName, f); err != nil && !errors.Is(err, os.ErrNotExist) {
		if isCancellationErr(ctx, err) {
			return false, false, true
		}
		return false, true, false
	}
	return true, false, false
}

type pinnedDirRecoveryOpts struct {
	isStage                bool
	markerVerifiedForStage bool
}

// drainAndRemovePinnedDir opens name via ONE single pinnedSessionDir handle,
// verifies strict session binding, drains flat regular HLS files, appends
// finalizing=<dirID> into lockFile before unlinking .kankan-hls.id (when
// persistent generation identity is available), and deletes the directory via
// dir.DeleteSelf.
func drainAndRemovePinnedDir(
	ctx context.Context,
	nsRoot *os.Root,
	name string,
	lockFile *os.File,
	st *hlsLockState,
	opts pinnedDirRecoveryOpts,
) (removed bool, transientErr bool, cancelled bool) {
	if ctx.Err() != nil {
		return false, false, true
	}
	if st == nil || !st.valid {
		return false, false, false
	}

	dir, err := openPinnedSessionDir(nsRoot, name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, false, false
		}
		if isValidationRejectionErr(err) {
			return false, false, false
		}
		return false, true, false
	}
	dirOwned := true
	defer func() {
		if dirOwned {
			_ = dir.Close()
		}
	}()

	nonceMatch, nonceTransient := dir.VerifyMarkerNonce(st.nonce)
	if nonceTransient {
		return false, true, false
	}

	alreadyFinalizedEmpty := false
	if nonceMatch {
		if !dirMatchesRecordedID(dir, *st, true) {
			return false, false, false
		}
	} else {
		// Without a matching .kankan-hls.id, deletion is ONLY allowed when:
		//  - persistent v3 finalizing=<dirID> matches this EXACT dir (and empty), OR
		//  - this is .stage-* whose persistent v3 dir_id matches (and empty), OR
		//  - this is .stage-<stageTok> crashed before recording dir_id, proven
		//    jointly by secret stageTok + verified .marker-<stageTok> carrying
		//    st.nonce (and empty).
		actualDirID := dir.DirID()
		hasGen := !st.legacyDirID && dir.HasPersistentGen() && actualDirID != ""
		idAuthorized := (hasGen && st.finalizing != "" && actualDirID == st.finalizing) ||
			(opts.isStage && hasGen && st.dirID != "" && actualDirID == st.dirID) ||
			(opts.isStage && st.dirID == "" && opts.markerVerifiedForStage)
		if !idAuthorized {
			return false, false, false
		}
		isEmpty, emptyTransient := dir.IsStrictlyEmpty()
		if emptyTransient {
			return false, true, false
		}
		if !isEmpty {
			return false, false, false
		}
		alreadyFinalizedEmpty = true
	}

	dirOwned = false
	return drainAndDeleteOpenPinnedDir(ctx, nsRoot, name, dir, lockFile, st, alreadyFinalizedEmpty)
}

func drainAndDeleteOpenPinnedDir(
	ctx context.Context,
	nsRoot *os.Root,
	name string,
	dir *pinnedSessionDir,
	lockFile *os.File,
	st *hlsLockState,
	alreadyFinalizedEmpty bool,
) (removed bool, transientErr bool, cancelled bool) {
	dirClosed := false
	closeDir := func() {
		if !dirClosed {
			dirClosed = true
			_ = dir.Close()
		}
	}
	defer closeDir()

	if !alreadyFinalizedEmpty {
		drained, drainTransient, wasCancelled := drainPinnedDirFlatHLSFiles(ctx, nsRoot, dir, lockFile, st, name)
		if wasCancelled || ctx.Err() != nil {
			return false, false, true
		}
		if !drained {
			return false, drainTransient, false
		}
	}

	dirClosed = true
	err := dir.DeleteSelf(ctx, nsRoot, name)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		return true, false, false
	}
	if isCancellationErr(ctx, err) {
		return false, false, true
	}
	if isValidationRejectionErr(err) {
		return false, false, false
	}
	return false, true, false
}

// drainPinnedDirFlatHLSFiles removes all children of dir ONLY if every entry is
// verified to be a flat regular file owned by the current user matching
// expected HLS artifact names. Never calls RemoveAll, checks ctx.Err() on every
// batch and entry, appends & syncs finalizing=<dirID> into lockFile AFTER
// draining all non-marker files and BEFORE unlinking .kankan-hls.id (only when
// dir.HasPersistentGen() is true).
func drainPinnedDirFlatHLSFiles(ctx context.Context, nsRoot *os.Root, dir *pinnedSessionDir, lockFile *os.File, st *hlsLockState, dirName string) (drained bool, transientErr bool, cancelled bool) {
	// Pass 1: bounded read-only verification of every entry.
	ok, hadTransient, wasCancelled := verifyAllPinnedFlatHLSFiles(ctx, dir)
	if wasCancelled {
		return false, false, true
	}
	if !ok {
		return false, hadTransient, false
	}

	// Pass 2: bounded batch deletion of all non-marker HLS files first.
	sawMarker := false
	for {
		if ctx.Err() != nil {
			return false, false, true
		}
		names, eof, listErr := dir.ListNames(hlsReclaimDrainBatchSize, true)
		if listErr != nil {
			return false, true, false
		}
		if len(names) == 0 && eof {
			break
		}
		removedInBatch := 0
		onlyMarkerLeft := true
		for _, child := range names {
			if ctx.Err() != nil {
				return false, false, true
			}
			if child == "." || child == ".." {
				continue
			}
			if child == ffmpegHLSIDFileName {
				sawMarker = true
				continue
			}
			onlyMarkerLeft = false
			if testBeforeDrainEntryFn != nil {
				testBeforeDrainEntryFn(child)
				if ctx.Err() != nil {
					return false, false, true
				}
			}
			valid, statTransient := dir.VerifyChildRegularOwned(child)
			if !valid {
				return false, statTransient, false
			}
			err := dir.RemoveChildFile(ctx, nsRoot, child)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				if isCancellationErr(ctx, err) {
					return false, false, true
				}
				if isValidationRejectionErr(err) {
					return false, false, false
				}
				return false, true, false
			}
			removedInBatch++
		}
		if onlyMarkerLeft {
			if eof {
				break
			}
			// If more entries exist beyond this batch of just the marker,
			// continue reading without restart so we see them.
			moreFound := false
			for !eof {
				if ctx.Err() != nil {
					return false, false, true
				}
				moreNames, nextEOF, nextErr := dir.ListNames(hlsReclaimDrainBatchSize, false)
				if nextErr != nil {
					return false, true, false
				}
				eof = nextEOF
				for _, child := range moreNames {
					if ctx.Err() != nil {
						return false, false, true
					}
					if child == "." || child == ".." {
						continue
					}
					if child == ffmpegHLSIDFileName {
						sawMarker = true
						continue
					}
					moreFound = true
					if testBeforeDrainEntryFn != nil {
						testBeforeDrainEntryFn(child)
						if ctx.Err() != nil {
							return false, false, true
						}
					}
					valid, statTransient := dir.VerifyChildRegularOwned(child)
					if !valid {
						return false, statTransient, false
					}
					err := dir.RemoveChildFile(ctx, nsRoot, child)
					if err != nil && !errors.Is(err, os.ErrNotExist) {
						if isCancellationErr(ctx, err) {
							return false, false, true
						}
						if isValidationRejectionErr(err) {
							return false, false, false
						}
						return false, true, false
					}
				}
			}
			if !moreFound {
				break
			}
			continue
		}
		if removedInBatch == 0 {
			return false, true, false
		}
	}

	// Pass 3: append & sync finalizing=<dirID> into lockFile BEFORE unlinking
	// .kankan-hls.id (ONLY when the filesystem provides persistent generation /
	// birth-time identity so a reused inode can never match finalizing).
	if sawMarker {
		if ctx.Err() != nil {
			return false, false, true
		}
		dirID := dir.DirID()
		if lockFile != nil && st != nil && dir.HasPersistentGen() && dirID != "" && (st.legacyDirID || st.finalizing != dirID) {
			updated := *st
			updated.legacyDirID = false
			updated.dirID = dirID
			updated.finalizing = dirID
			if err := appendLockState(lockFile, updated); err != nil {
				return false, true, false
			}
			*st = updated
		}
		valid, statTransient := dir.VerifyChildRegularOwned(ffmpegHLSIDFileName)
		if !valid {
			return false, statTransient, false
		}
		if err := dir.RemoveChildFile(ctx, nsRoot, ffmpegHLSIDFileName); err != nil && !errors.Is(err, os.ErrNotExist) {
			if isCancellationErr(ctx, err) {
				return false, false, true
			}
			if isValidationRejectionErr(err) {
				return false, false, false
			}
			return false, true, false
		}
		if testAfterUnlinkMarkerBeforeDelFn != nil {
			if injErr := testAfterUnlinkMarkerBeforeDelFn(dirName); injErr != nil {
				return false, true, false
			}
		}
	}
	return true, false, false
}

func verifyAllPinnedFlatHLSFiles(ctx context.Context, dir *pinnedSessionDir) (ok bool, transientErr bool, cancelled bool) {
	restart := true
	for {
		if ctx.Err() != nil {
			return false, false, true
		}
		names, eof, listErr := dir.ListNames(hlsReclaimDrainBatchSize, restart)
		restart = false
		if listErr != nil {
			noteReclaimDiag("verifyListNames", listErr)
			return false, true, false
		}
		for _, child := range names {
			if ctx.Err() != nil {
				return false, false, true
			}
			if child == "." || child == ".." {
				continue
			}
			if testBeforeDrainEntryFn != nil {
				testBeforeDrainEntryFn(child)
				if ctx.Err() != nil {
					return false, false, true
				}
			}
			valid, statTransient := dir.VerifyChildRegularOwned(child)
			if !valid {
				return false, statTransient, false
			}
		}
		if eof {
			return true, false, false
		}
	}
}

func isExpectedFlatHLSArtifact(name string) bool {
	if !isSafeSinglePathComponent(name) {
		return false
	}
	if name == ffmpegHLSIDFileName || name == ffmpegHLSLockFileName || name == ffmpegHLSLockTempName {
		return true
	}
	lower := strings.ToLower(name)
	lower = strings.TrimSuffix(lower, ".tmp")
	ext := filepath.Ext(lower)
	switch ext {
	case ".m3u8", ".ts", ".m4s", ".mp4":
		return len(lower) > len(ext)
	default:
		return false
	}
}
