package subtitle

import (
	"archive/tar"
	"compress/bzip2"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"

	"binggantv/internal/source"
	"binggantv/internal/store/fileops"
	"binggantv/internal/winproc"
)

// ASRModelStatus mirrors APTV's ASRModelState.ModelStatus five states so the
// settings UI can show 未安装 / 下载中 / 解压中 / 已安装 / 错误 instead of
// collapsing every install into a single "installed" flag.
type ASRModelStatus string

const (
	ASRStatusNotInstalled ASRModelStatus = "notInstalled"
	ASRStatusDownloading  ASRModelStatus = "downloading"
	ASRStatusExtracting   ASRModelStatus = "extracting"
	ASRStatusInstalled    ASRModelStatus = "installed"
	ASRStatusError        ASRModelStatus = "error"
)

// ASRDownloadFile describes one file of a multi-file built-in ASR model.
// RelativePath is joined to the ASR model root (a missing model-directory
// prefix is added automatically); an empty SHA256 skips checksum verification.
type ASRDownloadFile struct {
	URL          string
	RelativePath string
	Size         int64
	SHA256       string
}

// ASRDownloadProgress is reported by DownloadASRModelWithProgress. Fraction is
// in [0, 1]. When manifest sizes are incomplete, it weights each file equally
// and BytesTotal is zero.
type ASRDownloadProgress struct {
	Status     ASRModelStatus
	Fraction   float64
	BytesDone  int64
	BytesTotal int64
	FileName   string
}

type ASRModelSpec struct {
	ID          string
	Name        string
	Language    string
	Runtime     string // "online" or "offline"
	DownloadURL string // archive URL or base URL for a multi-file model
	Installed   bool
	LocalPath   string
	// Files lists the individual downloads of a multi-file model (Cantonese,
	// Japanese, Korean). When non-empty, DownloadASRModel installs each file in
	// sequence instead of expecting a .tar.bz2 archive. RelativePath is relative
	// to the ASR model root; the model directory is added when absent.
	Files []ASRDownloadFile
}

type asrModel struct {
	id, name, language, runtime, directory string
	archive                                bool
	ctcFlag                                string
	// files lists the relative paths of a multi-file model served from
	// asrModelCDN under directory/. Empty for .tar.bz2 archives.
	files []ASRDownloadFile
}

const asrModelCDN = "https://download.aptv.app/asr-models/"

// builtinASRModels follows APTV's ASRModelType declaration order: english
// first, then mandarin, cantonese, japanese, korean, spanish, german, french.
var builtinASRModels = [...]asrModel{
	{id: "english", name: "English", language: "en", runtime: "online", directory: "sherpa-onnx-streaming-zipformer-en-kroko-2025-08-06", archive: true},
	{id: "mandarin", name: "Mandarin", language: "zh", runtime: "online", directory: "sherpa-onnx-streaming-zipformer-ctc-zh-int8-2025-06-30", archive: true, ctcFlag: "zipformer2-ctc-model"},
	{id: "cantonese", name: "Cantonese", language: "yue", runtime: "offline", directory: "sherpa-onnx-wenetspeech-yue-u2pp-conformer-ctc-zh-en-cantonese-int8-2025-09-10", ctcFlag: "wenet-ctc-model", files: []ASRDownloadFile{
		{RelativePath: "model.int8.onnx"},
		{RelativePath: "tokens.txt"},
	}},
	{id: "japanese", name: "Japanese", language: "ja", runtime: "offline", directory: "reazonspeech-k2-v2", files: []ASRDownloadFile{
		{RelativePath: "encoder-epoch-99-avg-1.int8.onnx"},
		{RelativePath: "decoder-epoch-99-avg-1.onnx"},
		{RelativePath: "joiner-epoch-99-avg-1.int8.onnx"},
		{RelativePath: "tokens.txt"},
	}},
	{id: "korean", name: "Korean", language: "ko", runtime: "offline", directory: "sherpa-onnx-zipformer-korean-2024-06-24", files: []ASRDownloadFile{
		{RelativePath: "encoder-epoch-99-avg-1.onnx"},
		{RelativePath: "decoder-epoch-99-avg-1.onnx"},
		{RelativePath: "joiner-epoch-99-avg-1.onnx"},
		{RelativePath: "tokens.txt"},
	}},
	{id: "spanish", name: "Spanish", language: "es", runtime: "online", directory: "sherpa-onnx-streaming-zipformer-es-kroko-2025-08-06", archive: true},
	{id: "german", name: "German", language: "de", runtime: "online", directory: "sherpa-onnx-streaming-zipformer-de-kroko-2025-08-06", archive: true},
	{id: "french", name: "French", language: "fr", runtime: "online", directory: "sherpa-onnx-streaming-zipformer-fr-kroko-2025-08-06", archive: true},
}

var (
	asrDirMu sync.RWMutex
	// asrPinnedDirs counts live acquisitions per canonical spelling. A spelling
	// can be acquired more than once with different targets: a symlink may be
	// retargeted between two sessions, and each session must keep protecting the
	// object it actually opened.
	asrPinnedDirs = map[string]int{}
	// asrPinRecords holds every acquisition's immutable snapshot, keyed by a
	// monotonic token rather than by path. A retargeted symlink therefore keeps
	// one record per acquisition: the first session keeps its original target
	// protected while the second session protects the new one.
	asrPinRecords = map[uint64]*asrPinRecord{}
	// asrPinSeq issues the acquisition tokens; guarded by asrDirMu.
	asrPinSeq          uint64
	asrDeferredCleanup = map[string]bool{}
	asrActiveTempPaths = map[string]int{}
	// asrDeleteCriticalSectionFn runs at each stage of a model deletion
	// ("pointer-removed", "targets-enumerated", "target-removed") while the
	// model-root OS lock must still be held. Tests use it to prove the lock
	// spans the entire deletion critical section.
	asrDeleteCriticalSectionFn = func(string) {}

	// Package-level hooks for deterministic hygiene/cleanup tests.
	asrStaleStageMaxAge = 30 * time.Minute
	asrNowFn            = time.Now
	asrRemoveFn         = os.Remove
	asrRemoveAllFn      = os.RemoveAll
	asrRenameFn         = os.Rename
	// asrPublishRenameFn moves one staged model entry (or a flat-weight
	// tombstone sidecar) into or out of place during publication. It is a hook
	// so tests can inject the exact rename failure a busy Windows handle
	// produces.
	asrPublishRenameFn = func(oldpath, newpath string) error {
		return winproc.RetrySharingViolation(func() error { return os.Rename(oldpath, newpath) })
	}
)

// asrReapPrefix names the private sibling directories a sweep renames model
// paths into before deleting them outside asrDirMu. Only a directory that was
// verified to carry its own tombstone may enter this namespace.
const asrReapPrefix = ".kankan-asr-reap-"

// asrVerifyPrefix names the private workspace a sweep first renames a candidate
// model path into. Every sweep loop ignores this prefix, so a directory parked
// here is never recursively deleted; only a verified tombstone is promoted from
// this namespace into the reap namespace.
const asrVerifyPrefix = ".kankan-asr-verify-"

// asrFlatLockName serializes flat-weight sidecar publication, deletion and
// publication of a replacement weight across processes. It lives in the model
// root, where every sweep loop ignores it.
const asrFlatLockName = ".kankan-asr-flat.lock"

var (
	// asrFlatLockWait bounds how long a flat-weight operation waits for the
	// cross-process model-root lock. Tests shorten it to model contention.
	asrFlatLockWait = 2 * time.Second
	asrFlatLockPoll = 10 * time.Millisecond
	// asrFlatOpMu serializes flat-weight operations inside this process before
	// the kernel lock is taken. The OS lock alone already conflicts across
	// independently opened descriptors, but the mutex keeps same-process
	// goroutines from burning the bounded polling window against each other.
	//
	// Lock order, in every path: asrDirMu -> asrFlatOpMu -> OS model-root lock.
	// A flat-weight mutation always holds asrDirMu, so process-local pin and
	// deferred-cleanup state cannot change while the OS lock is held. No code
	// may acquire asrDirMu while holding the OS lock.
	asrFlatOpMu sync.Mutex
	// asrFlatSweepReadFn runs after a flat-weight sidecar was read under the
	// cross-process lock and before the target identity is checked. Tests
	// replace it to model a second process publishing a replacement weight in
	// that window.
	asrFlatSweepReadFn = func() {}
	// asrWeightTombstoneWriteFn writes the identity-bearing sidecar a flat
	// weight deletion depends on. Tests replace it to force a failed marking.
	asrWeightTombstoneWriteFn = writeASRWeightTombstone
	// asrFlatSidecarRestoreFn writes exact sidecar bytes during rollback and
	// crash recovery. Tests replace it to force both restore paths to fail.
	asrFlatSidecarRestoreFn = writeASRFlatSidecarBytes
	// asrReadWeightSidecarFn classifies a deletion marker. Tests replace it to
	// model a marker that disappears between the Lstat and the read.
	asrReadWeightSidecarFn = readASRWeightSidecar
	// asrActivePointerPublishedFn runs after a new .active pointer was
	// installed and before superseded generations are pruned. Tests use it to
	// prove the model-root lock is still held at that point.
	asrActivePointerPublishedFn = func(string) {}
)

// asrFlatTxPrefix names the crash-recovery record a flat-weight replacement
// leaves in the model root. Every sweep ignores this namespace and only the
// flat-weight lock holder may reconcile a record.
const asrFlatTxPrefix = ".kankan-asr-flat-tx-"

const (
	asrFlatTxVersion        = 1
	asrFlatTxPhaseParking   = "parking"
	asrFlatTxPhaseCommitted = "committed"
)

// asrReapSeq makes every reap path unique within one process.
var asrReapSeq atomic.Uint64

// standardBinaryDirsFn returns OS-specific fallback executable directories for
// GUI launches (such as macOS Finder/launchd) that inherit a minimal PATH.
// Tests may override it to inject temporary directories.
var standardBinaryDirsFn = defaultStandardBinaryDirs
var executablePathFn = os.Executable

func defaultStandardBinaryDirs() []string {
	return standardBinaryDirsForOS(runtime.GOOS)
}

func bundledBinaryDirs(goos string) []string {
	executable, err := executablePathFn()
	if err != nil || executable == "" {
		return nil
	}
	dir := filepath.Dir(executable)
	dirs := []string{filepath.Join(dir, "bin"), dir}
	if goos == "darwin" {
		resources := filepath.Join(dir, "..", "Resources")
		dirs = append(dirs, filepath.Join(resources, "bin"), resources)
	}
	return dirs
}

func standardBinaryDirsForOS(goos string) []string {
	var dirs []string
	add := func(dir string) {
		dir = strings.TrimSpace(dir)
		if dir != "" && !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	home, _ := os.UserHomeDir()
	switch goos {
	case "darwin":
		add("/opt/homebrew/bin")
		add("/usr/local/bin")
		add("/opt/local/bin")
		add("/opt/homebrew/sbin")
		add("/usr/local/sbin")
		add("/usr/bin")
		add("/bin")
		if home != "" {
			add(filepath.Join(home, ".local", "bin"))
			add(filepath.Join(home, "bin"))
		}
	case "windows":
		if pf := strings.TrimSpace(os.Getenv("ProgramFiles")); isLocalASRBinaryPath(pf, goos) {
			add(filepath.Join(pf, "ffmpeg", "bin"))
			add(filepath.Join(pf, "whisper.cpp"))
			add(filepath.Join(pf, "sherpa-onnx"))
		}
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); isLocalASRBinaryPath(localAppData, goos) {
			add(filepath.Join(localAppData, "Microsoft", "WinGet", "Links"))
		}
		if progData := strings.TrimSpace(os.Getenv("ProgramData")); isLocalASRBinaryPath(progData, goos) {
			add(filepath.Join(progData, "chocolatey", "bin"))
		}
		if isLocalASRBinaryPath(home, goos) {
			add(filepath.Join(home, "scoop", "shims"))
		}
	default:
		add("/usr/local/bin")
		add("/usr/bin")
		add("/bin")
		add("/snap/bin")
		add("/home/linuxbrew/.linuxbrew/bin")
		if home != "" {
			add(filepath.Join(home, ".local", "bin"))
			add(filepath.Join(home, "bin"))
		}
	}
	return dirs
}

func isWhisperBatchFile(name string) bool {
	switch strings.ToLower(strings.TrimRight(filepath.Base(name), ". ")) {
	case "whisper.cmd", "whisper.bat":
		return true
	default:
		return false
	}
}

func isExecutableFile(path, goos string) bool {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	if goos == "windows" {
		return strings.EqualFold(filepath.Ext(path), ".exe")
	}
	return fi.Mode().Perm()&0o111 != 0
}

// findBinaryInStandardPaths locates the first available executable among names,
// checking bundled directories before PATH and then falling back to standard OS binary
// directories (such as /opt/homebrew/bin and /usr/local/bin on macOS).
func findBinaryInStandardPaths(names ...string) string {
	return findBinaryInDirs(standardBinaryDirsFn(), runtime.GOOS, names...)
}

func findBinaryInDirs(dirs []string, goos string, names ...string) string {
	bundled := bundledBinaryDirs(goos)
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" || strings.ContainsAny(name, `/\`) || (goos == "windows" && strings.ContainsRune(name, ':')) {
			continue
		}
		if goos == "windows" && !strings.EqualFold(filepath.Ext(name), ".exe") {
			name += ".exe"
		}
		if p := findBinaryInDirList(bundled, name, goos); p != "" {
			return p
		}
		if goos == runtime.GOOS {
			lookup := exec.LookPath
			if goos == "windows" {
				lookup = winproc.LookPathEXE
			}
			if p, err := lookup(name); err == nil && isExecutableFile(p, goos) {
				return p
			}
		}
		if p := findBinaryInDirList(dirs, name, goos); p != "" {
			return p
		}
	}
	return ""
}

func findBinaryInDirList(dirs []string, name, goos string) string {
	for _, dir := range dirs {
		dir = strings.TrimSpace(dir)
		if !isLocalASRBinaryPath(dir, goos) {
			continue
		}
		if candidate := filepath.Join(dir, name); isExecutableFile(candidate, goos) {
			return candidate
		}
	}
	return ""
}

func lookPathOrStandardPaths(name string) (string, error) {
	return lookPathOrDirs(name, standardBinaryDirsFn(), runtime.GOOS)
}

func lookPathOrDirs(name string, dirs []string, goos string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", exec.ErrNotFound
	}
	if strings.ContainsAny(name, `/\`) || (goos == "windows" && strings.ContainsRune(name, ':')) {
		if isASRBinaryOverridePath(name, goos) && isExecutableFile(name, goos) {
			return name, nil
		}
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	if p := findBinaryInDirs(dirs, goos, name); p != "" {
		return p, nil
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

func isLocalASRBinaryPath(path, goos string) bool {
	if subtitleNetworkFilePath(path) || slices.Contains(strings.FieldsFunc(path, func(r rune) bool {
		return r == '/' || r == '\\'
	}), "..") {
		return false
	}
	if goos == "windows" {
		return winproc.IsAbsoluteWindowsDrivePath(path)
	}
	return filepath.IsAbs(path)
}

func isASRBinaryOverridePath(path, goos string) bool {
	return isLocalASRBinaryPath(path, goos) && (goos != "windows" || strings.EqualFold(filepath.Ext(path), ".exe"))
}

func canonicalPath(p string) string {
	if strings.TrimSpace(p) == "" {
		return ""
	}
	return canonicalFilesystemPath(p)
}

func canonicalFilesystemPath(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		return filepath.Clean(abs)
	}
	return filepath.Clean(p)
}

func pathExistsLstat(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, os.ErrNotExist)
}

func isRegularFileLstat(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

// lstatASRDeletionMarker classifies a deletion marker before any deletion act.
// A missing marker is (false, nil) and a regular marker is (true, nil). Every
// other outcome — a symlink, directory or FIFO at the marker path, or an Lstat
// error such as EACCES or ENOTDIR — is returned as an error so the caller fails
// closed instead of unlinking the weight the marker was meant to guard. Only a
// genuine ENOENT proves that no marker exists.
func lstatASRDeletionMarker(marker string) (bool, error) {
	info, err := os.Lstat(marker)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("refusing non-regular deletion marker %q", marker)
	}
	return true, nil
}

// asrSameFileIdentity reports whether a and b currently name the same OS file.
func asrSameFileIdentity(a, b string) bool {
	infoA, err := os.Lstat(a)
	if err != nil {
		return false
	}
	infoB, err := os.Lstat(b)
	if err != nil {
		return false
	}
	return os.SameFile(infoA, infoB)
}

// asrTargetIsControlAliasLocked reports whether unlinking target would remove
// the live cross-process lock inode or a live .active pointer through a case or
// hardlink alias. Case-insensitive name checks cover the filesystem aliasing
// that name matching alone can see; the OS file identity catches hardlinks and
// any other alias. Callers must hold the model-root OS lock.
func asrTargetIsControlAliasLocked(modelRoot, target string) bool {
	if modelRoot == "" || target == "" {
		return false
	}
	if asrSameFileIdentity(target, filepath.Join(modelRoot, asrFlatLockName)) {
		return true
	}
	entries, err := os.ReadDir(modelRoot)
	if err != nil {
		return false
	}
	targetBase := strings.ToLower(filepath.Base(target))
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(strings.ToLower(name), ".active") {
			continue
		}
		if strings.EqualFold(name, targetBase) {
			// Deleting the pointer itself by its own name is intentional.
			continue
		}
		if asrSameFileIdentity(target, filepath.Join(modelRoot, name)) {
			return true
		}
	}
	return false
}

func removeRegularFileIfPresent(path string) {
	if isRegularFileLstat(path) {
		_ = asrRemoveFn(path)
	}
}

func writeTombstoneFile(markerPath string) error {
	f, err := os.OpenFile(markerPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			info, lErr := os.Lstat(markerPath)
			if lErr != nil {
				return lErr
			}
			if info.Mode().IsRegular() {
				return nil
			}
			return fmt.Errorf("refusing to follow non-regular tombstone path %q", markerPath)
		}
		return err
	}
	_, wErr := f.WriteString("pending\n")
	cErr := f.Close()
	return errors.Join(wErr, cErr)
}

// removeTombstonedDir deletes all non-tombstone children before removing the
// tombstone file and directory itself, so a partial failure (such as a locked
// weight file on Windows) never strips the tombstone and lets the model reappear.
func removeTombstonedDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var firstErr error
	hasTombstone := false
	for _, entry := range entries {
		name := entry.Name()
		if name == asrDeletePendingMarker {
			hasTombstone = true
			continue
		}
		child := filepath.Join(dir, name)
		if rmErr := asrRemoveAllFn(child); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && firstErr == nil {
			firstErr = rmErr
		}
	}
	if firstErr != nil {
		return firstErr
	}
	if hasTombstone {
		tombstone := filepath.Join(dir, asrDeletePendingMarker)
		if rmErr := asrRemoveFn(tombstone); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			return rmErr
		}
	}
	if rmErr := asrRemoveFn(dir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		if hasTombstone && pathExistsLstat(dir) {
			_ = writeTombstoneFile(filepath.Join(dir, asrDeletePendingMarker))
		}
		return rmErr
	}
	return nil
}

// newASRReapPath returns a unique unused sibling path for a vacated model
// directory. PID plus the per-process sequence is unique among live processes;
// the existence check also skips leftovers of a previous process that had the
// same PID.
func newASRReapPath(parent string) string {
	pid := os.Getpid()
	for range 16 {
		path := filepath.Join(parent, fmt.Sprintf("%s%d-%d", asrReapPrefix, pid, asrReapSeq.Add(1)))
		if !pathExistsLstat(path) {
			return path
		}
	}
	return ""
}

// newASRVerifyPath returns a unique unused path in the verification namespace.
// Sweeps never delete anything under this prefix, so a fresh install that lands
// here is safe from every other process's cleanup.
func newASRVerifyPath(parent string) string {
	pid := os.Getpid()
	for range 16 {
		path := filepath.Join(parent, fmt.Sprintf("%s%d-%d", asrVerifyPrefix, pid, asrReapSeq.Add(1)))
		if !pathExistsLstat(path) {
			return path
		}
	}
	return ""
}

// newASRVerifyFilePath returns a unique unused file path in the verification
// namespace, carrying the given suffix so a parked deletion marker still reads
// as one while every sweep ignores it.
func newASRVerifyFilePath(parent, suffix string) string {
	pid := os.Getpid()
	for range 16 {
		path := filepath.Join(parent, fmt.Sprintf("%s%d-%d%s", asrVerifyPrefix, pid, asrReapSeq.Add(1), suffix))
		if !pathExistsLstat(path) {
			return path
		}
	}
	return ""
}

// restoreVerifiedASRPathLocked puts a directory moved into the verification
// namespace back at its live path, but never replaces a directory another
// process installed there in the meantime. The restore uses an atomic
// no-replace rename, so a directory created at the live path after the check
// cannot be silently replaced. If the live path is occupied the directory stays
// parked under the verification prefix, which every sweep ignores, instead of
// ever being exposed to the reap namespace. Callers must hold asrDirMu.
func restoreVerifiedASRPathLocked(verifyPath, livePath string) {
	if verifyPath == "" {
		return
	}
	if err := renameNoReplace(verifyPath, livePath); err == nil {
		return
	}
	// Either the live path was reused by a fresh install or the restore rename
	// failed. Keep the directory parked where no sweep can reach it.
}

// vacateASRPathLocked atomically moves a model path scheduled for deletion to a
// private reap path. Callers must hold asrDirMu. Once the live path is free a
// concurrent download may reinstall to the exact same location; the deferred
// removal then only ever touches the private path, so a fresh install can never
// be deleted by an in-flight sweep.
func vacateASRPathLocked(path string) (string, bool) {
	clean := canonicalPath(path)
	if clean == "" || filepath.Dir(clean) == clean {
		return "", false
	}
	reapPath := newASRReapPath(filepath.Dir(clean))
	if reapPath == "" {
		return "", false
	}
	if err := asrRenameFn(clean, reapPath); err != nil {
		return "", false
	}
	asrActiveTempPaths[reapPath]++
	return reapPath, true
}

// vacateTombstonedASRPathLocked is the sweep-only variant of
// vacateASRPathLocked. It re-checks the tombstone immediately before the rename
// and verifies it again on the renamed directory. The candidate is first moved
// into the verification namespace, which no sweep ever reaps: a replacement
// install that slipped in between the check and the rename is restored (or
// parked there) instead of ever becoming sweepable, and only a verified
// tombstone is promoted into the reap namespace. Callers must hold asrDirMu.
func vacateTombstonedASRPathLocked(path string) (string, bool) {
	clean := canonicalPath(path)
	if clean == "" || filepath.Dir(clean) == clean ||
		!isRegularFileLstat(filepath.Join(clean, asrDeletePendingMarker)) {
		return "", false
	}
	verifyPath := newASRVerifyPath(filepath.Dir(clean))
	if verifyPath == "" {
		return "", false
	}
	if err := asrRenameFn(clean, verifyPath); err != nil {
		return "", false
	}
	// The directory now sits in a namespace every sweep ignores, so no other
	// process can reap it while the marker is inspected.
	if isRegularFileLstat(filepath.Join(verifyPath, asrDeletePendingMarker)) {
		reapPath := newASRReapPath(filepath.Dir(clean))
		if reapPath == "" {
			restoreVerifiedASRPathLocked(verifyPath, clean)
			return "", false
		}
		if err := asrRenameFn(verifyPath, reapPath); err != nil {
			// Promotion failed. Put the verified directory back for a later
			// retry when possible; otherwise it stays parked in the
			// verification namespace and is never deleted from there.
			restoreVerifiedASRPathLocked(verifyPath, clean)
			return "", false
		}
		asrActiveTempPaths[reapPath]++
		return reapPath, true
	}
	// The directory we moved does not carry the tombstone: it is a fresh
	// install that replaced the queued model between the check and the rename.
	// Restore it, or keep it parked under a name no sweep recognizes.
	restoreVerifiedASRPathLocked(verifyPath, clean)
	return "", false
}

func isASRReapDirName(name string) bool {
	value, ok := strings.CutPrefix(name, asrReapPrefix)
	if !ok {
		return false
	}
	pid, seq, ok := strings.Cut(value, "-")
	if !ok {
		return false
	}
	p, pidErr := strconv.ParseUint(pid, 10, 32)
	s, seqErr := strconv.ParseUint(seq, 10, 64)
	return pidErr == nil && seqErr == nil && p > 0 && s > 0
}

// reapASRDir removes a directory previously vacated by vacateASRPathLocked. It
// runs without asrDirMu; a partial failure leaves a tombstone inside the
// leftover directory so the next sweep retries instead of leaking it silently.
func reapASRDir(dir string) {
	if dir == "" {
		return
	}
	_ = asrRemoveAllFn(dir)
	if pathExistsLstat(dir) {
		_ = writeTombstoneFile(filepath.Join(dir, asrDeletePendingMarker))
	}
	asrDirMu.Lock()
	delete(asrActiveTempPaths, dir)
	asrDirMu.Unlock()
}

// reapASRDirLocked is reapASRDir for callers that already hold asrDirMu.
func reapASRDirLocked(dir string) {
	if dir == "" {
		return
	}
	_ = asrRemoveAllFn(dir)
	if pathExistsLstat(dir) {
		_ = writeTombstoneFile(filepath.Join(dir, asrDeletePendingMarker))
	}
	delete(asrActiveTempPaths, dir)
}

func isStaleASRStageDir(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	latest := info.ModTime()
	walkErr := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		if fi.ModTime().After(latest) {
			latest = fi.ModTime()
		}
		return nil
	})
	if walkErr != nil {
		return false
	}
	return asrNowFn().Sub(latest) >= asrStaleStageMaxAge
}

func isValidActivePointerTempName(name string) bool {
	base, suffix, ok := strings.Cut(strings.ToLower(name), ".active.tmp-")
	if !ok || base == "" || suffix == "" {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	if strings.EqualFold(base, punctuationModelDirectory) || strings.EqualFold(base, punctuationModelID) {
		return true
	}
	for _, m := range builtinASRModels {
		if strings.EqualFold(base, m.directory) || strings.EqualFold(base, m.id) {
			return true
		}
	}
	return false
}

// isASRReservedFlatName reports whether name is a private model-root control
// path that no sidecar-derived sweep may ever unlink: the cross-process lock,
// the verification / transaction / reap / staging namespaces, deletion markers,
// and .active pointers (including their temporary files). A sidecar such as
// ".kankan-asr-flat.lock.delete-pending" must never be allowed to derive a
// mutation target that removes the lock inode the sweep itself depends on.
//
// The comparison is case-insensitive because a case-insensitive filesystem
// treats ".KANKAN-ASR-FLAT.LOCK" as an alias of the live lock inode.
func isASRReservedFlatName(name string) bool {
	if name == "" {
		return true
	}
	lower := strings.ToLower(name)
	if lower == asrFlatLockName || lower == asrDeletePendingMarker {
		return true
	}
	if strings.HasPrefix(lower, asrVerifyPrefix) || strings.HasPrefix(lower, asrFlatTxPrefix) ||
		strings.HasPrefix(lower, asrReapPrefix) || strings.HasPrefix(lower, ".tmp-asr-stage-") {
		return true
	}
	return strings.HasSuffix(lower, ".active") || isValidActivePointerTempName(lower)
}

// asrPinIdentity is the identity captured when a path is pinned. The OS file
// identity is decisive against a replacement occupant, and the full SHA-256
// catches an in-place rewrite that preserved size, modification time, mode and
// even the inode (for example a truncating write plus Chtimes), which no stat
// field can see.
type asrPinIdentity struct {
	size    int64
	modTime int64
	mode    uint32
	sha256  [sha256.Size]byte
	hasSHA  bool
	fileID  asrFileIdentity
	isDir   bool
	hasMeta bool
}

func asrPinIdentityOf(path string, info os.FileInfo) (asrPinIdentity, bool) {
	if info == nil {
		return asrPinIdentity{}, false
	}
	pin := asrPinIdentity{
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		mode:    uint32(info.Mode()),
		fileID:  asrFileIdentityOf(path, info),
		isDir:   info.IsDir(),
		hasMeta: !info.IsDir(),
	}
	if pin.hasMeta {
		if sum, ok := asrPinDigest(path, pin); ok {
			pin.sha256, pin.hasSHA = sum, true
		}
	}
	return pin, true
}

// asrPinDigest returns the SHA-256 of a pin target, always computed from the
// bytes on disk. There is deliberately no cross-pin digest cache: a cache keyed
// by size, mtime, mode and file identity can survive an in-place rewrite that
// preserves all four, and a later pin would then inherit a digest that no
// longer describes the file. A pin is taken once per model load, not in a hot
// loop, so re-reading the weight is cheap enough to be exact.
//
// Only regular files (and symlinks to them) are hashed: opening a FIFO or
// device could block or never end.
func asrPinDigest(path string, pin asrPinIdentity) ([sha256.Size]byte, bool) {
	var zero [sha256.Size]byte
	mode := os.FileMode(pin.mode)
	if mode&os.ModeSymlink != 0 {
		target, err := os.Stat(path)
		if err != nil || !target.Mode().IsRegular() {
			return zero, false
		}
	} else if !mode.IsRegular() {
		return zero, false
	}
	sum, err := hashASRWeightFile(path)
	if err != nil {
		return zero, false
	}
	return sum, true
}

// matches reports whether info still describes the occupant that was pinned.
// A directory is identified by its own inode only: its size and mtime change
// whenever a child is written. A file also has to keep its full mode (including
// permission bits), its metadata and, when it was captured, its content digest.
func (p asrPinIdentity) matches(path string, info os.FileInfo) bool {
	if (!p.isDir && !p.hasMeta) || info == nil || info.IsDir() != p.isDir {
		return false
	}
	if p.fileID.valid {
		current := asrFileIdentityOf(path, info)
		if !current.valid || current != p.fileID {
			return false
		}
	}
	if p.isDir {
		return true
	}
	if info.Size() != p.size || info.ModTime().UnixNano() != p.modTime || uint32(info.Mode()) != p.mode {
		return false
	}
	if p.hasSHA {
		sum, err := hashASRWeightFile(path)
		if err != nil || sum != p.sha256 {
			return false
		}
	}
	return true
}

// asrPinAncestor is one directory identity captured the moment a path was
// pinned. It is owned by exactly one pin record: another pin can never lend its
// ancestor identities to a directory it does not belong to.
type asrPinAncestor struct {
	path     string
	identity asrPinIdentity
}

// asrPinRecord is the immutable snapshot taken the first time a path is pinned.
// Everything a later deletion check needs is captured here, once: the spelling
// the session used, the fully resolved target at that moment, the identity of
// the written occupant (the symlink itself when the pin targets a link), the
// identity of the real file or directory, and every directory identity the pin
// depended on.
//
// Nothing here is re-resolved later. A live symlink may be retargeted or
// removed while the session still reads the object it pinned; the snapshot
// keeps protecting that original object until the last unpin. A replacement
// directory, even one containing a hard link of the pinned inode, has its own
// directory identity and never matches an ancestor captured here.
type asrPinRecord struct {
	// token is the acquisition handle used to release exactly this record.
	token               uint64
	writtenPath         string
	resolvedWrittenPath string
	writtenParentID     asrFileIdentity
	writtenBase         string
	resolvedPath        string
	resolvedParentID    asrFileIdentity
	resolvedBase        string
	writtenIdentity     asrPinIdentity
	hasWritten          bool
	targetIdentity      asrPinIdentity
	hasTarget           bool
	ancestors           []asrPinAncestor
}

// pinASRPathWithIDLocked records one acquisition of path and returns its token.
// Every acquisition captures its own immutable snapshot: when a symlink is
// retargeted between two sessions, the first session keeps protecting the
// original target and the second protects the new one, and releasing one
// session never releases the other's target. Callers must hold asrDirMu.
func pinASRPathWithIDLocked(path string) uint64 {
	clean := canonicalPath(path)
	if clean == "" {
		return 0
	}
	asrPinSeq++
	id := asrPinSeq
	rec := captureASRPinRecordLocked(clean)
	if rec == nil {
		rec = &asrPinRecord{writtenPath: clean, resolvedWrittenPath: clean, resolvedPath: clean}
	}
	rec.token = id
	asrPinRecords[id] = rec
	asrPinnedDirs[clean]++
	return id
}

// pinASRPathLocked records one acquisition of path and returns its token. It is
// the convenience form for callers that do not need the handle themselves (or
// that release by path). Callers must hold asrDirMu.
func pinASRPathLocked(path string) uint64 {
	return pinASRPathWithIDLocked(path)
}

// asrPinRecordsForPathLocked returns the live acquisition records taken for the
// canonical spelling clean, oldest first. Callers must hold asrDirMu.
func asrPinRecordsForPathLocked(clean string) []*asrPinRecord {
	var records []*asrPinRecord
	for _, rec := range asrPinRecords {
		if rec != nil && rec.writtenPath == clean {
			records = append(records, rec)
		}
	}
	slices.SortFunc(records, func(a, b *asrPinRecord) int {
		switch {
		case a.token < b.token:
			return -1
		case a.token > b.token:
			return 1
		default:
			return 0
		}
	})
	return records
}

type asrPinMatch struct {
	rec        *asrPinRecord
	viaWritten bool
}

// asrPinRecordsForTargetLocked returns the live acquisition records that name
// the exact canonical path clean, either as the spelling the session opened or
// as the resolved target a symlink pin bound. A pin taken through a symlink
// owns that target until its own release, so a deletion directed at the
// resolved target must be compared against the identity captured when the link
// was pinned instead of looking unpinned. resolvedClean is the fully resolved
// spelling of clean; it bridges namespace aliases such as /var -> /private/var
// the same way isPathPinnedLocked compares resolved spellings. Callers pass an
// empty resolvedClean for a symlink occupant to match the link's own location.
// A link that merely resolves to a pinned target uses its own live identity
// to bind the marker. Records are returned oldest first. Callers must hold asrDirMu.
func asrPinRecordsForTargetLocked(clean, resolvedClean, resolvedWrittenClean string) []asrPinMatch {
	var records []asrPinMatch
	targetParent, targetParentID, targetBase := asrWrittenSlotInfo(clean)
	matchesSpelling := func(path string) bool {
		return path != "" && (path == clean || path == resolvedClean || path == resolvedWrittenClean)
	}
	for _, rec := range asrPinRecords {
		if rec == nil {
			continue
		}
		slot := rec.matchingSlot(targetParent, targetParentID, targetBase)
		viaWritten := slot == asrWrittenPinSlot || matchesSpelling(rec.writtenPath) || matchesSpelling(rec.resolvedWrittenPath)
		if viaWritten || slot == asrResolvedPinSlot || matchesSpelling(rec.resolvedPath) {
			records = append(records, asrPinMatch{rec: rec, viaWritten: viaWritten})
		}
	}
	slices.SortFunc(records, func(a, b asrPinMatch) int {
		switch {
		case a.rec.token < b.rec.token:
			return -1
		case a.rec.token > b.rec.token:
			return 1
		default:
			return 0
		}
	})
	return records
}

// asrLatestPinRecordForPathLocked returns the newest live acquisition record
// for clean, or nil. Callers must hold asrDirMu.
func asrLatestPinRecordForPathLocked(clean string) *asrPinRecord {
	records := asrPinRecordsForPathLocked(clean)
	if len(records) == 0 {
		return nil
	}
	return records[len(records)-1]
}

// captureASRPinRecordLocked snapshots the object a session is about to open.
// The written identity is taken with Lstat so a pin on a model symlink records
// the link itself; the target identity is taken after EvalSymlinks so a pin
// taken through a link binds the real weight or directory. Both ancestor chains
// are recorded (written spelling via Lstat, resolved spelling via Stat), which
// lets a later deletion of a containing directory prove the pinned object still
// lives under the directory the pin was taken in.
func captureASRPinRecordLocked(clean string) *asrPinRecord {
	resolvedWritten := asrResolvedWrittenPath(clean)
	if resolvedWritten == "" {
		resolvedWritten = clean
	}
	_, parentID, base := asrWrittenSlotInfo(clean)
	rec := &asrPinRecord{
		writtenPath:         clean,
		resolvedWrittenPath: resolvedWritten,
		writtenParentID:     parentID,
		writtenBase:         base,
		resolvedPath:        clean,
	}
	var lstatInfo os.FileInfo
	var lstatMeta asrPinIdentity
	var hasLstatMeta bool
	if info, err := os.Lstat(clean); err == nil {
		lstatInfo = info
		lstatMeta = asrPinMetadataOf(clean, info)
		hasLstatMeta = true
		if lstatMeta.isSymlink() || lstatMeta.isDir {
			rec.writtenIdentity, rec.hasWritten = lstatMeta, true
		}
	}
	if asrPinCaptureAfterLstatHook != nil {
		asrPinCaptureAfterLstatHook(clean)
	}
	if resolved := asrResolvedPathSpelling(clean); resolved != "" {
		rec.resolvedPath = resolved
	}
	_, rec.resolvedParentID, rec.resolvedBase = asrWrittenSlotInfo(rec.resolvedPath)
	if info, err := os.Stat(rec.resolvedPath); err == nil {
		// Always capture and hash the resolved target after EvalSymlinks/Stat
		// instead of trusting size+mtime+mode from Lstat: a same-size in-place
		// rewrite that preserves mtime and mode keeps SameFile and metadata
		// identical while changing the bytes on disk.
		if id, ok := asrPinIdentityOf(rec.resolvedPath, info); ok {
			rec.targetIdentity, rec.hasTarget = id, true
		}
		if hasLstatMeta && !lstatMeta.isSymlink() && !lstatMeta.isDir {
			if rec.hasTarget && os.SameFile(lstatInfo, info) && asrPinIdentityStillMatches(lstatMeta, info) {
				// Lstat and Stat observed the same regular file with unchanged
				// metadata; share the freshly hashed target identity so the
				// weight is hashed only once under asrDirMu and never carries a
				// stale pre-rewrite digest.
				rec.writtenIdentity, rec.hasWritten = rec.targetIdentity, true
			} else {
				rec.writtenIdentity, rec.hasWritten = lstatMeta, true
			}
		}
	} else if hasLstatMeta && !lstatMeta.isSymlink() {
		// For a non-symlink, Lstat and Stat describe the same object; compute
		// the digest from the Lstat snapshot if the second stat failed transiently.
		if !lstatMeta.isDir && lstatMeta.hasMeta {
			if sum, ok := asrPinDigest(clean, lstatMeta); ok {
				lstatMeta.sha256, lstatMeta.hasSHA = sum, true
			}
		}
		rec.writtenIdentity, rec.hasWritten = lstatMeta, true
		rec.targetIdentity, rec.hasTarget = lstatMeta, true
	}
	rec.ancestors = captureASRPinAncestorsLocked(rec.writtenPath, rec.resolvedPath)
	return rec
}

// asrPinCaptureAfterLstatHook runs between the written (Lstat) snapshot and the
// resolved (Stat) snapshot so tests can model an in-place rewrite in that
// window. It is nil in production. Callers hold asrDirMu.
var asrPinCaptureAfterLstatHook func(path string)

// asrPinIdentityStillMatches reports whether a fresh Stat still matches the
// metadata observed at Lstat. It is used only to decide whether the written
// snapshot can share the freshly hashed target identity (avoiding a second
// hash pass on unchanged regular files), never to skip hashing the resolved
// target.
func asrPinIdentityStillMatches(pin asrPinIdentity, info os.FileInfo) bool {
	return info != nil && !info.IsDir() && pin.hasMeta &&
		pin.size == info.Size() &&
		pin.modTime == info.ModTime().UnixNano() &&
		pin.mode == uint32(info.Mode())
}

// asrPinMetadataOf captures the stat metadata and OS file identity of path
// without hashing its contents.
func asrPinMetadataOf(path string, info os.FileInfo) asrPinIdentity {
	if info == nil {
		return asrPinIdentity{}
	}
	return asrPinIdentity{
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		mode:    uint32(info.Mode()),
		fileID:  asrFileIdentityOf(path, info),
		isDir:   info.IsDir(),
		hasMeta: !info.IsDir(),
	}
}

// asrPinLstatIdentity captures the written occupant without following a final
// symlink. A symlink's inode, size (the link text length), mode and mtime are
// recorded; the target bytes are deliberately not hashed, because the identity
// describes the link itself and POSIX cannot rewrite link text in place.
func asrPinLstatIdentity(path string, info os.FileInfo) (asrPinIdentity, bool) {
	if info == nil {
		return asrPinIdentity{}, false
	}
	pin := asrPinMetadataOf(path, info)
	if pin.hasMeta && info.Mode()&os.ModeSymlink == 0 {
		if sum, ok := asrPinDigest(path, pin); ok {
			pin.sha256, pin.hasSHA = sum, true
		}
	}
	return pin, true
}

// isSymlink reports whether the identity was captured for a symlink inode.
func (p asrPinIdentity) isSymlink() bool {
	return os.FileMode(p.mode)&os.ModeSymlink != 0
}

// captureASRPinAncestorsLocked records the identity of every directory the pin
// depends on. The written chain is walked with Lstat and the fully resolved
// chain with Stat, so a pin taken through a symlinked parent records both the
// spelling the session used and the real directory chain. Duplicates (the same
// directory object reached through both chains) are kept once.
func captureASRPinAncestorsLocked(written, resolved string) []asrPinAncestor {
	var ancestors []asrPinAncestor
	seenID := map[asrFileIdentity]struct{}{}
	seenPath := map[string]struct{}{}
	add := func(path string, info os.FileInfo) {
		if info == nil || !info.IsDir() {
			return
		}
		identity, ok := asrPinIdentityOf(path, info)
		if !ok {
			return
		}
		if identity.fileID.valid {
			if _, dup := seenID[identity.fileID]; dup {
				return
			}
			seenID[identity.fileID] = struct{}{}
		} else {
			if _, dup := seenPath[path]; dup {
				return
			}
			seenPath[path] = struct{}{}
		}
		ancestors = append(ancestors, asrPinAncestor{path: path, identity: identity})
	}
	for dir := filepath.Dir(written); dir != "" && dir != "." && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if err != nil {
			continue
		}
		add(dir, info)
	}
	if resolved != written {
		for dir := filepath.Dir(resolved); dir != "" && dir != "." && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
			info, err := os.Stat(dir)
			if err != nil {
				continue
			}
			add(dir, info)
		}
	}
	return ancestors
}

// hasAncestorIdentity reports whether info, the live directory at path, is one
// of the directories captured for this pin. The comparison is by OS file
// identity, never by spelling: a case-variant path (APFS/NTFS) and a directory
// reached through a since-removed symlink still match their exact inode, while a
// replacement directory with a different inode never does.
func (rec *asrPinRecord) hasAncestorIdentity(path string, info os.FileInfo) bool {
	if rec == nil || info == nil || !info.IsDir() {
		return false
	}
	liveID := asrFileIdentityOf(path, info)
	if !liveID.valid {
		return false
	}
	for _, ancestor := range rec.ancestors {
		if ancestor.identity.fileID.valid && ancestor.identity.fileID == liveID {
			return true
		}
	}
	return false
}

// asrResolvedPathSpelling returns the canonical spelling of path with every
// symlink component resolved, when the path exists. It is used only to compare
// path namespaces (for example /var versus /private/var on macOS); it never
// re-resolves a pin's own link, which is what the immutable pin snapshot
// exists to avoid.
func asrResolvedPathSpelling(path string) string {
	if path == "" {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return ""
	}
	return canonicalFilesystemPath(resolved)
}

// asrWrittenSlotInfo returns the parent directory path, its OS file identity,
// and the final basename of clean without trimming whitespace from directory
// names. Comparing parent OS file identities recognizes the same physical
// directory even across case-variant aliases on case-insensitive volumes while
// keeping distinct directories such as "models " and "models" separate.
func asrWrittenSlotInfo(clean string) (parent string, parentID asrFileIdentity, base string) {
	if clean == "" {
		return "", asrFileIdentity{}, ""
	}
	parent = filepath.Dir(clean)
	base = filepath.Base(clean)
	if parent == "" || parent == clean || base == "" || base == "." || base == string(filepath.Separator) {
		return "", asrFileIdentity{}, ""
	}
	if info, err := os.Stat(parent); err == nil && info.IsDir() {
		parentID = asrFileIdentityOf(parent, info)
	}
	return parent, parentID, base
}

type asrPinSlot uint8

const (
	asrNoPinSlot asrPinSlot = iota
	asrWrittenPinSlot
	asrResolvedPinSlot
)

// matchingSlot compares the physical parent and basename, preferring the
// written slot when both spellings name the same entry.
func (rec *asrPinRecord) matchingSlot(targetParent string, targetParentID asrFileIdentity, targetBase string) asrPinSlot {
	if !targetParentID.valid || targetBase == "" {
		return asrNoPinSlot
	}
	matches := func(parentID asrFileIdentity, base string) bool {
		return parentID == targetParentID && sameASRSlotBase(targetParent, base, targetBase, asrDirCaseSensitivityOf)
	}
	if matches(rec.writtenParentID, rec.writtenBase) {
		return asrWrittenPinSlot
	}
	if matches(rec.resolvedParentID, rec.resolvedBase) {
		return asrResolvedPinSlot
	}
	return asrNoPinSlot
}

type asrDirCaseSensitivity uint8

const (
	asrCaseSensitive asrDirCaseSensitivity = iota
	asrCaseInsensitive
	asrCaseUnknown
)

// asrDirCaseSensitiveFlag is FILE_CASE_SENSITIVE_INFO.Flags' "directory is
// case sensitive" bit. It is defined here, next to the platform-neutral
// classifier, so the Windows probe and its regression test share one value.
const asrDirCaseSensitiveFlag = 0x00000001

// asrCaseSensitivityFromDirFlags classifies one directory case-sensitivity
// query. A failed query is unknown, not insensitive: treating an unreadable or
// access-denied probe as "case-insensitive" would let two distinct files whose
// names differ only by case collapse onto one ASR slot; unknown instead makes
// sameASRSlotBase fall back to identity checks that cannot merge them.
func asrCaseSensitivityFromDirFlags(flags uint32, queryOK bool) asrDirCaseSensitivity {
	if !queryOK {
		return asrCaseUnknown
	}
	if flags&asrDirCaseSensitiveFlag != 0 {
		return asrCaseSensitive
	}
	return asrCaseInsensitive
}

func sameASRSlotBase(dir, a, b string, dirCase func(string) asrDirCaseSensitivity) bool {
	if a == b {
		return true
	}
	if !strings.EqualFold(a, b) {
		return false
	}
	switch dirCase(dir) {
	case asrCaseInsensitive:
		return true
	case asrCaseUnknown:
		// A searchable directory may still allow lookup when it cannot be
		// opened for a casefold query. Preserve the pin unless the lookups
		// prove that the spellings refer to distinct entries.
		infoA, errA := os.Lstat(filepath.Join(dir, a))
		infoB, errB := os.Lstat(filepath.Join(dir, b))
		switch {
		case errA == nil && errB == nil:
			return os.SameFile(infoA, infoB)
		case errA == nil && errors.Is(errB, os.ErrNotExist),
			errB == nil && errors.Is(errA, os.ErrNotExist):
			return false
		default:
			return true
		}
	default:
		return false
	}
}

// asrResolvedWrittenPath resolves symlinked parent directories of clean while
// leaving the final path component untouched and preserving trailing spaces in
// parent directory names. For a symlink pinned through an aliased parent
// (alias1/weight.bin -> oldTarget), this captures the physical slot
// (realDir/weight.bin) so a later delete through another parent alias
// (alias2/weight.bin) after a regular file replaces the link still recognizes
// the slot and compares against the captured pin identity.
func asrResolvedWrittenPath(clean string) string {
	if clean == "" {
		return ""
	}
	dir := filepath.Dir(clean)
	base := filepath.Base(clean)
	if dir == "" || dir == clean || base == "" || base == "." || base == string(filepath.Separator) {
		return clean
	}
	resolvedDir := asrResolvedPathSpelling(dir)
	if resolvedDir == "" {
		return clean
	}
	return canonicalFilesystemPath(filepath.Join(resolvedDir, base))
}

// isPathPinnedLocked reports whether target is an actively pinned path. The
// comparison uses the immutable snapshot taken at pin time: the canonical
// spelling, the resolved spelling, the written and resolved directory slots,
// the written occupant's identity, the real target's identity and the pin's own
// ancestor identities. A retargeted or removed symlink therefore keeps
// protecting the object it originally bound, and a directory target is pinned
// when it still is a directory the pin lives under, even under a case-variant
// or aliased spelling. Callers must hold asrDirMu.
func isPathPinnedLocked(target string) bool {
	cleanTarget := canonicalPath(target)
	if cleanTarget == "" {
		return false
	}
	lstatInfo, lstatErr := os.Lstat(cleanTarget)
	statInfo, statErr := os.Stat(cleanTarget)
	resolvedTarget := asrResolvedPathSpelling(cleanTarget)
	resolvedWrittenTarget := asrResolvedWrittenPath(cleanTarget)
	targetParent, targetParentID, targetBase := asrWrittenSlotInfo(cleanTarget)
	for pinned, count := range asrPinnedDirs {
		if count <= 0 {
			continue
		}
		cleanPinned := canonicalPath(pinned)
		if cleanPinned == "" {
			continue
		}
		if cleanPinned == cleanTarget || isSafeChildPath(cleanTarget, cleanPinned) {
			return true
		}
		for _, rec := range asrPinRecordsForPathLocked(cleanPinned) {
			if rec.matchingSlot(targetParent, targetParentID, targetBase) != asrNoPinSlot {
				return true
			}
			if rec.writtenPath == cleanTarget || isSafeChildPath(cleanTarget, rec.writtenPath) {
				return true
			}
			if rec.resolvedWrittenPath != "" && (rec.resolvedWrittenPath == cleanTarget || isSafeChildPath(cleanTarget, rec.resolvedWrittenPath)) {
				return true
			}
			if rec.resolvedPath == cleanTarget || isSafeChildPath(cleanTarget, rec.resolvedPath) {
				return true
			}
			if resolvedTarget != "" {
				// The deletion path and the pin were captured under different
				// spellings of the same namespace (a symlinked ancestor such as
				// /var -> /private/var); compare the resolved spellings.
				if rec.writtenPath == resolvedTarget || isSafeChildPath(resolvedTarget, rec.writtenPath) {
					return true
				}
				if rec.resolvedWrittenPath != "" && (rec.resolvedWrittenPath == resolvedTarget || isSafeChildPath(resolvedTarget, rec.resolvedWrittenPath)) {
					return true
				}
				if rec.resolvedPath == resolvedTarget || isSafeChildPath(resolvedTarget, rec.resolvedPath) {
					return true
				}
			}
			if resolvedWrittenTarget != "" && resolvedWrittenTarget != cleanTarget && resolvedWrittenTarget != resolvedTarget {
				if rec.writtenPath == resolvedWrittenTarget || isSafeChildPath(resolvedWrittenTarget, rec.writtenPath) {
					return true
				}
				if rec.resolvedWrittenPath != "" && (rec.resolvedWrittenPath == resolvedWrittenTarget || isSafeChildPath(resolvedWrittenTarget, rec.resolvedWrittenPath)) {
					return true
				}
				if rec.resolvedPath == resolvedWrittenTarget || isSafeChildPath(resolvedWrittenTarget, rec.resolvedPath) {
					return true
				}
			}
			if rec.hasTarget && statErr == nil && rec.targetIdentity.matches(cleanTarget, statInfo) {
				return true
			}
			if rec.hasWritten && lstatErr == nil && rec.writtenIdentity.matches(cleanTarget, lstatInfo) {
				return true
			}
			if statErr == nil && statInfo.IsDir() && rec.hasAncestorIdentity(cleanTarget, statInfo) {
				return true
			}
		}
	}
	return false
}

// pinnedIdentityLocked returns the identity a pinned-delete marking must match
// for the live occupant of target. The exact pin key wins and, for a symlink
// occupant, the identity captured with Lstat at pin time is the one to compare
// (the link itself, not the file it points at). A pin taken through a symlink
// also owns the resolved target it bound: deleting that exact target is
// compared against the identity captured at pin time, so an unpinned
// replacement published at the resolved path is never queued on behalf of the
// old snapshot. A pin recorded under an alias (case variant, hardlink,
// symlinked parent) is matched by OS file identity. A symlink that merely
// resolves to a pinned object is not the pinned object itself: unlinking the
// link cannot touch the pinned weight, so the link's own live identity is
// returned and the marker binds the link. Callers must hold asrDirMu.
func pinnedIdentityLocked(target string, info os.FileInfo) (asrPinIdentity, bool) {
	clean := canonicalPath(target)
	if clean == "" {
		return asrPinIdentity{}, false
	}
	isLink := info != nil && info.Mode()&os.ModeSymlink != 0
	resolvedClean := ""
	if !isLink {
		resolvedClean = asrResolvedPathSpelling(clean)
	}
	resolvedWrittenClean := asrResolvedWrittenPath(clean)
	if records := asrPinRecordsForTargetLocked(clean, resolvedClean, resolvedWrittenClean); len(records) > 0 {
		// Prefer the record that still describes the live occupant: a symlink
		// retargeted between two acquisitions, or a weight replaced at a pinned
		// link's resolved path, leaves an older record that binds a previous
		// object. If none matches, report the newest record's identity (which
		// can be empty if capture failed) so the caller refuses to queue the
		// replacement.
		var fallback asrPinIdentity
		for _, match := range records {
			// The resolved slot belongs to the target's identity. A written
			// symlink can retain its inode after being moved into that slot.
			identity, ok := match.rec.targetIdentity, match.rec.hasTarget
			if match.viaWritten {
				identity, ok = match.rec.pinIdentity(isLink)
			}
			if ok && identity.matches(clean, info) {
				return identity, true
			}
			fallback = identity
		}
		return fallback, true
	}
	if info == nil {
		return asrPinIdentity{}, false
	}
	targetInfo := info
	if isLink {
		// The link itself cannot be the pinned regular object; compare the
		// target a session would open through it.
		if statInfo, err := os.Stat(clean); err == nil {
			targetInfo = statInfo
		}
	}
	for pinned, count := range asrPinnedDirs {
		if count <= 0 {
			continue
		}
		cleanPinned := canonicalPath(pinned)
		if cleanPinned == "" || cleanPinned == clean {
			continue
		}
		for _, rec := range asrPinRecordsForPathLocked(cleanPinned) {
			if rec.hasTarget && rec.targetIdentity.matches(clean, targetInfo) {
				if isLink {
					if live, liveOK := asrPinLstatIdentity(clean, info); liveOK {
						return live, true
					}
					return asrPinIdentity{}, false
				}
				return rec.targetIdentity, true
			}
			if isLink && rec.hasWritten && rec.writtenIdentity.matches(clean, info) {
				if live, liveOK := asrPinLstatIdentity(clean, info); liveOK {
					return live, true
				}
			}
		}
	}
	return asrPinIdentity{}, false
}

// pinIdentity returns the identity a marking on this pin must compare: the
// written (Lstat) identity for a symlink occupant, otherwise the resolved
// target, falling back to whichever identity was captured.
func (rec *asrPinRecord) pinIdentity(isLink bool) (asrPinIdentity, bool) {
	if rec == nil {
		return asrPinIdentity{}, false
	}
	if isLink && rec.hasWritten {
		return rec.writtenIdentity, true
	}
	if rec.hasTarget {
		return rec.targetIdentity, true
	}
	if rec.hasWritten {
		return rec.writtenIdentity, true
	}
	return asrPinIdentity{}, false
}

// pinnedDescendantsMatchLocked reports whether an active pin still describes
// the directory or an intact descendant. A descendant must match both its own
// captured occupant and its own captured ancestor identity. Stale pins alone
// cannot authorize tombstoning a replacement. Callers must hold asrDirMu and
// the model-root OS lock.
func pinnedDescendantsMatchLocked(dir string) bool {
	cleanDir := canonicalPath(dir)
	dirInfo, err := os.Stat(cleanDir)
	if err != nil || !dirInfo.IsDir() {
		return false
	}
	resolvedDir := asrResolvedPathSpelling(cleanDir)
	for _, rec := range asrPinRecords {
		if rec.namesDirLocked(cleanDir, resolvedDir, dirInfo) {
			if rec.hasTarget && rec.targetIdentity.matches(cleanDir, dirInfo) {
				return true
			}
		} else if rec.hasAncestorIdentity(cleanDir, dirInfo) && rec.occupantIntactLocked() {
			return true
		}
	}
	return false
}

// namesDirLocked reports whether the pin was taken on the directory itself.
func (rec *asrPinRecord) namesDirLocked(cleanDir, resolvedDir string, dirInfo os.FileInfo) bool {
	if rec == nil {
		return false
	}
	if rec.writtenPath == cleanDir || rec.resolvedPath == cleanDir {
		return true
	}
	if resolvedDir != "" && (rec.writtenPath == resolvedDir || rec.resolvedPath == resolvedDir) {
		return true
	}
	if !rec.hasTarget || !rec.targetIdentity.isDir {
		return false
	}
	liveID := asrFileIdentityOf(cleanDir, dirInfo)
	return liveID.valid && rec.targetIdentity.fileID.valid && liveID == rec.targetIdentity.fileID
}

// occupantIntactLocked verifies the real object a pin bound is still the one on
// disk at the resolved path captured at pin time.
func (rec *asrPinRecord) occupantIntactLocked() bool {
	if rec == nil || !rec.hasTarget {
		return false
	}
	info, err := os.Stat(rec.resolvedPath)
	if err != nil {
		return false
	}
	return rec.targetIdentity.matches(rec.resolvedPath, info)
}

// markDeferredCleanupRootLocked is markDeferredCleanupLocked for callers that
// already hold the model-root OS lock. Callers must hold asrDirMu too.
func markDeferredCleanupRootLocked(clean string) error {
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		// There is nothing left to queue. A missing path is not hidden: the
		// catalog reports it as uninstalled because no files exist.
		delete(asrDeferredCleanup, clean)
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		// Pinned deletions need an intact pin for this directory. An unpinned
		// directory can also be queued here when direct removal failed.
		if isPathPinnedLocked(clean) && !pinnedDescendantsMatchLocked(clean) {
			delete(asrDeferredCleanup, clean)
			return nil
		}
		if err := writeTombstoneFile(filepath.Join(clean, asrDeletePendingMarker)); err != nil {
			return fmt.Errorf("queue ASR model deletion %q: %w", clean, err)
		}
	} else if pinned, ok := pinnedIdentityLocked(clean, info); ok && !pinned.matches(clean, info) {
		// The old pin cannot authorize deletion of the replacement occupant.
		delete(asrDeferredCleanup, clean)
		return nil
	} else if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		// A marker that is already on disk is validated BEFORE it is replaced.
		// Writing a fresh v2 marker over a corrupt, unreadable or mismatched
		// one would launder a deletion this process cannot justify, and the
		// later unpin would delete whatever occupies the path.
		if err := validateExistingASRDeletionMarker(clean); err != nil {
			return err
		}
		if err := asrWeightTombstoneWriteFn(clean); err != nil {
			return fmt.Errorf("queue ASR model deletion %q: %w", clean, err)
		}
	}
	// Only now, with the marker durably on disk, may in-memory state claim the
	// model is scheduled for deletion.
	asrDeferredCleanup[clean] = true
	return nil
}

// asrDeletionMarkerState classifies one on-disk deletion sidecar relative to
// the weight it would authorize deleting.
type asrDeletionMarkerState uint8

const (
	asrDeletionMarkerAbsent asrDeletionMarkerState = iota
	asrDeletionMarkerValid
	asrDeletionMarkerInvalid
)

// asrSidecarMarkerStateLocked classifies sidecar for weightPath. Only the exact
// legacy marker or a versioned record whose identity still describes the live
// weight at weightPath itself is valid. A symlink's target is classified
// through the target's own sidecar by the callers, never by lending this
// sidecar to the link: the same predicate cleanup uses to authorize an unlink
// must decide whether a model is hidden.
func asrSidecarMarkerStateLocked(weightPath, sidecar string) asrDeletionMarkerState {
	present, err := lstatASRDeletionMarker(sidecar)
	if err != nil {
		// A symlink, directory, FIFO or unreadable marker authorizes nothing.
		return asrDeletionMarkerInvalid
	}
	if !present {
		return asrDeletionMarkerAbsent
	}
	identity, state := asrReadWeightSidecarFn(sidecar)
	switch state {
	case asrWeightSidecarLegacy:
		return asrDeletionMarkerValid
	case asrWeightSidecarVersioned:
		if asrWeightIdentityMatches(identity, weightPath) {
			return asrDeletionMarkerValid
		}
		return asrDeletionMarkerInvalid
	case asrWeightSidecarMissing:
		// The marker vanished between the Lstat and the read; nothing on disk
		// authorizes a deletion any more, but nothing evidently conflicts either.
		return asrDeletionMarkerAbsent
	default:
		return asrDeletionMarkerInvalid
	}
}

// asrWeightIdentityMatches reports whether the sidecar identity still describes
// the weight at weightPath through its exact Lstat identity. It deliberately
// does not follow a symlink: cleanup authorizes unlinking exactly this path, so
// a sidecar beside a replacement symlink must not hide the link merely because
// the link's current target still matches an older regular file. Callers that
// care about a symlink's target check the resolved path (and its own sidecar)
// explicitly, which keeps availability and cleanup authorization identical.
func asrWeightIdentityMatches(identity asrWeightIdentity, weightPath string) bool {
	matches, err := identity.matches(weightPath)
	return err == nil && matches
}

// asrDeletionMarkerPresenceLocked reports whether any deletion marker exists
// for clean and whether at least one of them is actionable. For a directory the
// in-directory tombstone is the marker; for a flat weight the sidecar beside
// the weight and a legacy tombstone in its parent directory are both
// considered. present-but-invalid markers are reported separately so callers
// can refuse to hide an intact model without mistaking absence for corruption.
func asrDeletionMarkerPresenceLocked(clean string) (present, valid bool) {
	info, err := os.Lstat(clean)
	if err != nil {
		return false, false
	}
	if info.IsDir() {
		sidecar := filepath.Join(clean, asrDeletePendingMarker)
		markerInfo, markerErr := os.Lstat(sidecar)
		if markerErr != nil {
			return false, false
		}
		if !markerInfo.Mode().IsRegular() {
			return true, false
		}
		return true, true
	}
	sidecars := []string{clean + asrDeletePendingMarker}
	if parent := filepath.Dir(clean); parent != "" && parent != clean {
		// A deletion queued for the containing directory writes its tombstone
		// inside that directory, under the bare marker name.
		sidecars = append(sidecars,
			filepath.Join(parent, asrDeletePendingMarker),
			parent+asrDeletePendingMarker)
	}
	for _, sidecar := range sidecars {
		switch asrSidecarMarkerStateLocked(clean, sidecar) {
		case asrDeletionMarkerValid:
			return true, true
		case asrDeletionMarkerInvalid:
			present = true
		}
	}
	return present, false
}

func hasDeletePendingMarker(path string) bool {
	return hasDeletePendingMarkerAt(canonicalPath(path))
}

// hasDeletePendingMarkerAt checks a filesystem path with its whitespace intact.
func hasDeletePendingMarkerAt(path string) bool {
	if path == "" {
		return false
	}
	if _, valid := asrDeletionMarkerPresenceLocked(path); valid {
		return true
	}
	// Opening a queued weight through a symlink must also see the marker
	// published beside the canonical weight it resolves to.
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		cleanResolved := canonicalFilesystemPath(resolved)
		if cleanResolved != "" && cleanResolved != path {
			if _, valid := asrDeletionMarkerPresenceLocked(cleanResolved); valid {
				return true
			}
		}
	}
	return false
}

// removeDeferredPathLocked finishes a deletion that was deferred while a model
// path was pinned. It never deletes an unmarked path: a second process can reap
// a queued model and publish a replacement install at the exact same name, and
// the stale process-local deferred state must never erase that fresh install.
// Directories go through the same verified vacate -> verify -> reap path the
// sweep uses; flat weights are removed under the cross-process model-root lock
// after the sidecar's recorded identity matches the file still on disk.
// Callers must hold asrDirMu.
func removeDeferredPathLocked(target string) {
	clean := canonicalPath(target)
	if clean == "" {
		return
	}
	info, err := os.Lstat(clean)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		asrDeferredCleanup[clean] = true
		return
	}
	if err == nil && info.IsDir() {
		if !isRegularFileLstat(filepath.Join(clean, asrDeletePendingMarker)) {
			// Unmarked live directory: a replacement install reused the path
			// after the queued one was reaped. Stale deferred bookkeeping for
			// the old occupant must not hide or delete the new one.
			delete(asrDeferredCleanup, clean)
			return
		}
		reapPath, ok := vacateTombstonedASRPathLocked(clean)
		if !ok {
			// The verified rename failed, or it found a replacement install and
			// put it back. Only keep the deferred entry while the live path
			// still carries its tombstone; a fresh unmarked install must not be
			// hidden as uninstalled.
			if isRegularFileLstat(filepath.Join(clean, asrDeletePendingMarker)) {
				asrDeferredCleanup[clean] = true
			} else {
				delete(asrDeferredCleanup, clean)
			}
			return
		}
		reapASRDirLocked(reapPath)
		delete(asrDeferredCleanup, clean)
		return
	}
	if err == nil && !(info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
		delete(asrDeferredCleanup, clean)
		return
	}
	// A missing path may be a flat weight deleted elsewhere whose sidecar still
	// needs removal; the flat path handles both cases under the cross-process
	// lock.
	removeDeferredFlatPathLocked(clean)
}

// removeDeferredFlatPathLocked removes one flat model weight that still carries
// a deletion sidecar. The versioned sidecar's strong identity (size,
// modification time, file type and full SHA-256) is checked under the
// cross-process model-root lock, so a same-size replacement that preserves the
// metadata is still recognized. Unreadable, corrupt or non-regular sidecars
// authorize nothing: the weight and the marker are left untouched, and the
// deferred entry is dropped so an intact model is not hidden as uninstalled.
// Callers must hold asrDirMu; the flat lock is taken before any target or
// sidecar mutation.
func removeDeferredFlatPathLocked(clean string) {
	sidecar := clean + asrDeletePendingMarker
	clearDeferred := false
	keepDeferred := false
	lockErr := withASRFlatLock(filepath.Dir(clean), func() error {
		markerPresent, markerErr := lstatASRDeletionMarker(sidecar)
		if markerErr != nil {
			// A non-regular marker or an Lstat error never authorizes a
			// deletion, so the target stays live and visible. Only the marker
			// file itself is left for a later sweep to reclassify.
			clearDeferred = true
			return nil
		}
		if !markerPresent {
			// The path is unmarked. It is either a replacement install or a
			// deletion that already completed; either way the deferred entry
			// is stale.
			clearDeferred = true
			return nil
		}
		identity, state := asrReadWeightSidecarFn(sidecar)
		switch state {
		case asrWeightSidecarUnreadable, asrWeightSidecarCorrupt:
			// A marker that cannot be read or parsed must never authorize
			// deleting whatever now sits at the target path. It is equally
			// unable to hide an intact model, so the deferred entry is dropped.
			clearDeferred = true
			return nil
		case asrWeightSidecarMissing:
			// The marker vanished between the Lstat above and the read. Nothing
			// on disk authorizes this deletion any more, and the path may hold a
			// fresh install, so never fall through to an unlink.
			clearDeferred = true
			return nil
		case asrWeightSidecarLegacy, asrWeightSidecarVersioned:
			// Actionable; the versioned identity is verified below.
		default:
			// An unknown classification is neither an authorization nor a
			// reason to hide the target.
			clearDeferred = true
			return nil
		}
		cur, err := os.Lstat(clean)
		if errors.Is(err, os.ErrNotExist) {
			removeRegularFileIfPresent(sidecar)
			clearDeferred = !pathExistsLstat(sidecar)
			keepDeferred = !clearDeferred
			return nil
		}
		if err != nil || cur.IsDir() {
			keepDeferred = true
			return nil
		}
		if state == asrWeightSidecarVersioned {
			matches, matchErr := identity.matches(clean)
			if matchErr != nil {
				// The target could not be hashed; never unlink on a failed
				// identity read.
				keepDeferred = true
				return nil
			}
			if !matches {
				// The sidecar describes a weight that no longer exists: another
				// process replaced it. Drop the stale marker, never the weight.
				removeRegularFileIfPresent(sidecar)
				clearDeferred = !pathExistsLstat(sidecar)
				keepDeferred = !clearDeferred
				return nil
			}
		}
		if asrTargetIsControlAliasLocked(filepath.Dir(clean), clean) {
			// Never unlink the lock inode or a live pointer through an alias.
			keepDeferred = true
			return nil
		}
		rmErr := asrRemoveFn(clean)
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if pathExistsLstat(clean) {
				_ = asrWeightTombstoneWriteFn(clean)
			}
			keepDeferred = true
			return nil
		}
		removeRegularFileIfPresent(sidecar)
		clearDeferred = !pathExistsLstat(sidecar)
		keepDeferred = !clearDeferred
		return nil
	})
	if lockErr != nil {
		// Never mark an unmarked live weight as deferred because the lock could
		// not be taken: another process may have published a fresh install and
		// removed its sidecar while this operation waited.
		keepDeferred = false
		clearDeferred = !hasDeletePendingMarker(clean)
	}
	if clearDeferred {
		delete(asrDeferredCleanup, clean)
	}
	if keepDeferred {
		asrDeferredCleanup[clean] = true
	}
}

// validateExistingASRDeletionMarker fails closed when the sidecar already at
// weightPath+asrDeletePendingMarker is not a marker this code can trust. Both
// direct deletion and pinned deletion call it BEFORE touching the sidecar, so a
// pinned delete can never replace a corrupt, unreadable or mismatched marker
// with a fresh v2 marker. A marker that has to be validated while the target
// still exists must describe exactly the file on disk.
func validateExistingASRDeletionMarker(weightPath string) error {
	sidecar := weightPath + asrDeletePendingMarker
	markerPresent, markerErr := lstatASRDeletionMarker(sidecar)
	if markerErr != nil {
		// A symlink, directory, FIFO or unreadable marker is never treated as
		// absent: skipping validation would let the weight be unlinked while
		// the marker could not be examined.
		return fmt.Errorf("删除标记 %q 非法: %w", sidecar, markerErr)
	}
	if !markerPresent {
		return nil
	}
	// A corrupt, unreadable, vanished or mismatched marker fails closed: the
	// current occupant is not provably the file the marker describes, so it
	// must survive and the marker must stay untouched.
	identity, state := asrReadWeightSidecarFn(sidecar)
	switch state {
	case asrWeightSidecarLegacy:
		return nil
	case asrWeightSidecarVersioned:
		matches, matchErr := identity.matches(weightPath)
		if matchErr != nil {
			return fmt.Errorf("校验删除标记失败 %q: %w", sidecar, matchErr)
		}
		if !matches {
			return fmt.Errorf("删除标记 %q 描述的不是当前文件", sidecar)
		}
		return nil
	case asrWeightSidecarUnreadable, asrWeightSidecarCorrupt:
		return fmt.Errorf("删除标记 %q 已损坏或无法读取", sidecar)
	case asrWeightSidecarMissing:
		return fmt.Errorf("删除标记 %q 在校验期间消失", sidecar)
	default:
		return fmt.Errorf("删除标记 %q 状态未知", sidecar)
	}
}

// deleteFlatASRWeightUnderLock is deleteFlatASRWeightLocked for callers that
// already hold the model-root OS lock (a model deletion keeps it across the
// whole critical section). Callers must hold asrDirMu.
func deleteFlatASRWeightUnderLock(clean string) error {
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		removeRegularFileIfPresent(clean + asrDeletePendingMarker)
		delete(asrDeferredCleanup, clean)
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		// Directory targets never take this path; avoid deleting a tree
		// outside the verified vacate/reap protocol.
		return fmt.Errorf("refusing to unlink directory %q as a flat model file", clean)
	}
	// Validate any existing marker BEFORE the pinned branch: pinning must not
	// turn an untrusted marker into a fresh valid one that a later unpin would
	// act on.
	if err := validateExistingASRDeletionMarker(clean); err != nil {
		return err
	}
	if isPathPinnedLocked(clean) {
		// Re-check under the lock: a pin observed before the lock may be
		// stale, and one observed only here must still defer the deletion.
		// The marker and the process-local deferred flag are updated only
		// after the identity-verified marker write succeeds; a failure (such
		// as a marker that cannot be written) is propagated instead of
		// silently hiding the installed weight.
		return markDeferredCleanupRootLocked(clean)
	}
	if asrTargetIsControlAliasLocked(filepath.Dir(clean), clean) {
		// Never unlink the lock inode (or a live pointer) through a case or
		// hardlink alias that the name checks cannot see.
		return fmt.Errorf("拒绝删除 ASR 控制文件别名 %q", clean)
	}
	rmErr := asrRemoveFn(clean)
	if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
		if pathExistsLstat(clean) {
			_ = asrWeightTombstoneWriteFn(clean)
			asrDeferredCleanup[clean] = true
		}
		return rmErr
	}
	removeRegularFileIfPresent(clean + asrDeletePendingMarker)
	delete(asrDeferredCleanup, clean)
	return nil
}

// asrWeightTombstoneHeader marks a sidecar that records the strong identity of
// the exact flat weight file it queues for deletion.
const asrWeightTombstoneHeader = "kankan-asr-weight-delete v2"

// asrWeightIdentity is the identity a flat-weight sidecar records for its
// target. The full SHA-256 catches a same-size replacement whose bytes differ;
// the OS file identity catches a replacement whose bytes, mode and modification
// time are all identical, because the new file still has a new inode or file
// index. The full mode (including permission bits) is recorded so a chmod also
// invalidates the identity.
type asrWeightIdentity struct {
	size    int64
	modTime int64
	mode    uint32
	sha256  [sha256.Size]byte
	fileID  asrFileIdentity
}

// encodeASRFileIdentity serializes an OS file identity as "<volume>:<index>".
// An empty string means the platform could not provide one.
func encodeASRFileIdentity(id asrFileIdentity) string {
	if !id.valid {
		return ""
	}
	return fmt.Sprintf("%x:%x", id.volume, id.index)
}

func parseASRFileIdentity(value string) (asrFileIdentity, bool) {
	volumeText, indexText, ok := strings.Cut(value, ":")
	if !ok || volumeText == "" || indexText == "" {
		return asrFileIdentity{}, false
	}
	volume, err := strconv.ParseUint(volumeText, 16, 64)
	if err != nil {
		return asrFileIdentity{}, false
	}
	index, err := strconv.ParseUint(indexText, 16, 64)
	if err != nil {
		return asrFileIdentity{}, false
	}
	return asrFileIdentity{volume: volume, index: index, valid: true}, true
}

// asrWeightSidecarState classifies the deletion marker found next to a flat
// weight. Only a complete versioned record or the exact legacy marker may
// authorize a deletion; every other outcome fails closed.
type asrWeightSidecarState uint8

const (
	asrWeightSidecarMissing asrWeightSidecarState = iota
	asrWeightSidecarLegacy
	asrWeightSidecarVersioned
	asrWeightSidecarUnreadable
	asrWeightSidecarCorrupt
)

func hashASRWeightFile(path string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(path)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return sum, err
	}
	copy(sum[:], hasher.Sum(nil))
	return sum, nil
}

func newASRWeightIdentity(path string) (asrWeightIdentity, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return asrWeightIdentity{}, err
	}
	var sum [sha256.Size]byte
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		// A queued model symlink is identified by the link itself: its inode,
		// metadata and target text. Hashing the target contents would describe
		// an external file this deletion never unlinks.
		link, linkErr := os.Readlink(path)
		if linkErr != nil {
			return asrWeightIdentity{}, linkErr
		}
		sum = sha256.Sum256([]byte(link))
	case info.Mode().IsRegular():
		sum, err = hashASRWeightFile(path)
		if err != nil {
			return asrWeightIdentity{}, err
		}
	default:
		return asrWeightIdentity{}, fmt.Errorf("refusing to identify non-regular weight %q", path)
	}
	return asrWeightIdentity{
		size:    info.Size(),
		modTime: info.ModTime().UnixNano(),
		mode:    uint32(info.Mode()),
		sha256:  sum,
		fileID:  asrFileIdentityOf(path, info),
	}, nil
}

// matches reports whether path still is the exact file the sidecar describes.
// A read error keeps the caller from unlinking: it is never treated as a
// mismatch that would drop the marker. A symlink sidecar matches only the same
// link inode with the same target text, so unpin removes exactly the queued
// link and never the file it points at.
func (id asrWeightIdentity) matches(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return false, err
	}
	isLink := id.mode&uint32(os.ModeSymlink) != 0
	if isLink {
		if info.Mode()&os.ModeSymlink == 0 {
			return false, nil
		}
	} else if !info.Mode().IsRegular() {
		return false, nil
	}
	if uint32(info.Mode()) != id.mode || info.Size() != id.size || info.ModTime().UnixNano() != id.modTime {
		return false, nil
	}
	if id.fileID.valid {
		// A file created at the same path with identical bytes, permissions and
		// modification time still has a different inode / file index.
		current := asrFileIdentityOf(path, info)
		if !current.valid || current != id.fileID {
			return false, nil
		}
	}
	if isLink {
		link, err := os.Readlink(path)
		if err != nil {
			return false, err
		}
		return sha256.Sum256([]byte(link)) == id.sha256, nil
	}
	sum, err := hashASRWeightFile(path)
	if err != nil {
		return false, err
	}
	return sum == id.sha256, nil
}

// writeASRFlatSidecarBytes writes exact sidecar bytes atomically. It refuses a
// non-regular existing marker so a symlink can never redirect the write.
func writeASRFlatSidecarBytes(sidecar string, data []byte) error {
	if existing, err := os.Lstat(sidecar); err == nil && !existing.Mode().IsRegular() {
		return fmt.Errorf("refusing to follow non-regular tombstone path %q", sidecar)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := filepath.Join(filepath.Dir(sidecar),
		fmt.Sprintf("%s%d-%d.tmp", asrVerifyPrefix, os.Getpid(), asrReapSeq.Add(1)))
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := fileops.Replace(tmp, sidecar); err != nil {
		_ = asrRemoveFn(tmp)
		return err
	}
	return nil
}

// writeASRWeightTombstone records the target's strong identity in its deletion
// sidecar. The write is atomic (temporary file plus rename), so a concurrent
// sweep never observes a partially written identity. Re-marking an existing
// sidecar refreshes the identity instead of keeping a stale one.
func writeASRWeightTombstone(weightPath string) error {
	identity, err := newASRWeightIdentity(weightPath)
	if err != nil {
		return err
	}
	content := fmt.Sprintf("%s\nsize=%d\nmtime=%d\nmode=%d\nsha256=%x\n",
		asrWeightTombstoneHeader, identity.size, identity.modTime, identity.mode, identity.sha256)
	if fileID := encodeASRFileIdentity(identity.fileID); fileID != "" {
		content += "fileid=" + fileID + "\n"
	}
	return writeASRFlatSidecarBytes(weightPath+asrDeletePendingMarker, []byte(content))
}

// readASRWeightSidecar classifies and parses a flat-weight deletion marker.
// The exact legacy marker (a bare "pending" file written by earlier releases)
// carries no identity but is still actionable under the lock, preserved for
// compatibility. A read error and any malformed versioned record are reported
// separately so callers can fail closed instead of unlinking the target.
func readASRWeightSidecar(sidecar string) (asrWeightIdentity, asrWeightSidecarState) {
	data, err := os.ReadFile(sidecar)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return asrWeightIdentity{}, asrWeightSidecarMissing
		}
		return asrWeightIdentity{}, asrWeightSidecarUnreadable
	}
	return parseASRWeightSidecarBytes(data)
}

// readASRFlatSidecarBytes returns the exact bytes of a flat-weight deletion
// marker so a replacement transaction can journal them before parking it.
func readASRFlatSidecarBytes(sidecar string) ([]byte, bool, error) {
	info, err := os.Lstat(sidecar)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, fmt.Errorf("refusing to follow non-regular tombstone path %q", sidecar)
	}
	data, err := os.ReadFile(sidecar)
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func parseASRWeightSidecarBytes(data []byte) (asrWeightIdentity, asrWeightSidecarState) {
	// Legacy markers are matched byte-for-byte. Trimming whitespace would let a
	// hand-edited "  pending  " (or any other near-miss) authorize an unlink,
	// which the marker format never intended.
	switch string(data) {
	case "", "pending", "pending\n", "pending\r\n":
		return asrWeightIdentity{}, asrWeightSidecarLegacy
	}
	trimmed := strings.TrimSpace(string(data))
	lines := strings.Split(trimmed, "\n")
	if len(lines) < 5 || strings.TrimSpace(lines[0]) != asrWeightTombstoneHeader {
		return asrWeightIdentity{}, asrWeightSidecarCorrupt
	}
	var id asrWeightIdentity
	var haveSize, haveMTime, haveMode, haveSHA bool
	for _, line := range lines[1:] {
		key, raw, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			return asrWeightIdentity{}, asrWeightSidecarCorrupt
		}
		switch key {
		case "size":
			value, parseErr := strconv.ParseInt(raw, 10, 64)
			if parseErr != nil {
				return asrWeightIdentity{}, asrWeightSidecarCorrupt
			}
			id.size, haveSize = value, true
		case "mtime":
			value, parseErr := strconv.ParseInt(raw, 10, 64)
			if parseErr != nil {
				return asrWeightIdentity{}, asrWeightSidecarCorrupt
			}
			id.modTime, haveMTime = value, true
		case "mode":
			value, parseErr := strconv.ParseUint(raw, 10, 32)
			if parseErr != nil {
				return asrWeightIdentity{}, asrWeightSidecarCorrupt
			}
			id.mode, haveMode = uint32(value), true
		case "sha256":
			decoded, decodeErr := hex.DecodeString(raw)
			if decodeErr != nil || len(decoded) != sha256.Size {
				return asrWeightIdentity{}, asrWeightSidecarCorrupt
			}
			copy(id.sha256[:], decoded)
			haveSHA = true
		case "fileid":
			fileID, parseErr := parseASRFileIdentity(raw)
			if !parseErr {
				return asrWeightIdentity{}, asrWeightSidecarCorrupt
			}
			id.fileID = fileID
		default:
			return asrWeightIdentity{}, asrWeightSidecarCorrupt
		}
	}
	if !haveSize || !haveMTime || !haveMode || !haveSHA {
		return asrWeightIdentity{}, asrWeightSidecarCorrupt
	}
	return id, asrWeightSidecarVersioned
}

// errASRFlatLockTimeout reports that the cross-process flat-weight lock could
// not be acquired before asrFlatLockWait elapsed.
var errASRFlatLockTimeout = errors.New("ASR 模型目录锁超时")

// withASRFlatLock serializes flat-weight publication, deletion and sidecar
// mutation across processes with a kernel-owned file lock on a stable
// model-root path. The lock file is never removed: unlink-based locks let two
// waiters delete each other's live lock, and a paused owner could be mistaken
// for a crashed one. The kernel releases the lock when the holder exits, so no
// stale-lock stealing is needed. The in-process mutex serializes goroutines
// before they contend for the kernel lock. The callback runs while the lock is
// held; callers must hold asrDirMu (lock order documented on asrFlatOpMu).
func withASRFlatLock(modelRoot string, fn func() error) error {
	if modelRoot == "" {
		return fn()
	}
	// The lock file must never be created at "." or a filesystem root, and
	// journal recovery must never run there. Validate before the in-process
	// mutex or the kernel lock is touched.
	if _, ok := asrValidModelRoot(modelRoot); !ok {
		return fmt.Errorf("invalid ASR model directory: %q", modelRoot)
	}
	asrFlatOpMu.Lock()
	defer asrFlatOpMu.Unlock()
	lockPath := filepath.Join(modelRoot, asrFlatLockName)
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	deadline := time.Now().Add(asrFlatLockWait)
	for {
		err := lockASRFlatFile(f)
		if err == nil {
			break
		}
		if !asrFlatLockBusy(err) {
			return err
		}
		if time.Now().After(deadline) {
			return errASRFlatLockTimeout
		}
		time.Sleep(asrFlatLockPoll)
	}
	defer func() { _ = unlockASRFlatFile(f) }()
	return fn()
}

// asrAutoStageSweepInterval bounds how often the automatic model-list poll
// walks staging directories for stale leftovers. Explicit
// CleanupStaleASRTempDirs calls are never throttled.
const asrAutoStageSweepInterval = 5 * time.Minute

var (
	asrAutoSweepMu   sync.Mutex
	asrAutoSweepLast = map[string]time.Time{}
)

// asrStageSweepDue reports whether the automatic sweep may walk staging
// directories for modelDir now, recording the attempt when it may.
func asrStageSweepDue(modelDir string) bool {
	base := canonicalPath(asrModelDir(modelDir))
	if base == "" {
		return true
	}
	now := asrNowFn()
	asrAutoSweepMu.Lock()
	defer asrAutoSweepMu.Unlock()
	if last, ok := asrAutoSweepLast[base]; ok && !now.Before(last) && now.Sub(last) < asrAutoStageSweepInterval {
		return false
	}
	asrAutoSweepLast[base] = now
	return true
}

// CleanupStaleASRTempDirs sweeps stale staging directories, abandoned reap
// directories, pointer temp files and unpinned deletion tombstones.
func CleanupStaleASRTempDirs(modelsDir string) {
	cleanupStaleASRTempDirs(modelsDir, true)
}

// cleanupStaleASRTempDirsAuto runs the cheap tombstone and pointer sweep on
// every model-list poll, but walks staging directories only once per
// asrAutoStageSweepInterval so polling the catalog is not a disk sweep.
func cleanupStaleASRTempDirsAuto(modelsDir string) {
	cleanupStaleASRTempDirs(modelsDir, asrStageSweepDue(modelsDir))
}

// asrFlatCleanup is one flat-weight sidecar whose target still exists. The
// removal runs outside asrDirMu under the cross-process model-root lock and
// re-verifies the target identity before unlinking it.
type asrFlatCleanup struct {
	sidecar string
	target  string
}

// asrCleanupPlan collects removal work found while holding asrDirMu. Tombstoned
// model directories are atomically renamed to private reap paths under the
// lock, so the recursive filesystem operations (WalkDir and RemoveAll) can run
// afterwards, outside the lock, without ever racing a concurrent reinstall.
type asrCleanupPlan struct {
	root string
	// pointerTemps holds .active pointer temp files. They are removed outside
	// asrDirMu under the model-root OS lock, exactly like pointer publication,
	// so a publisher creating or renaming its temp file can never race the
	// sweep's unlink.
	pointerTemps []string
	stages       []string
	reap         []string
	flat         []asrFlatCleanup
	// tombstoned is retained for tests that inspect the plan. Production
	// collection never populates it: a live model path is never deleted after
	// the lock is released, because another process (or a path alias) could
	// vacate the path and install a fresh model in between.
	tombstoned []string
	marked     []string
}

func (p *asrCleanupPlan) markLocked(path string) {
	asrActiveTempPaths[path]++
	p.marked = append(p.marked, path)
}

func (p *asrCleanupPlan) run() {
	if p == nil || len(p.marked)+len(p.reap)+len(p.flat) == 0 {
		return
	}
	for _, cand := range p.stages {
		// Stage directories get unique MkdirTemp names, so a reinstall can
		// never race into one. They also must stay in place until the staleness
		// check below: another process may still be writing its fresh stage.
		// Removal runs under the model-root lock so it cannot interleave with a
		// publication moving entries out of a stage.
		_ = withASRFlatLock(p.root, func() error {
			if isStaleASRStageDir(cand) {
				_ = asrRemoveAllFn(cand)
			}
			return nil
		})
	}
	for _, temp := range p.pointerTemps {
		_ = withASRFlatLock(p.root, func() error {
			// Re-check under the lock: a publisher may have renamed or removed
			// the temp file while this sweep waited.
			if !isValidActivePointerTempName(filepath.Base(temp)) {
				return nil
			}
			_ = asrRemoveFn(temp)
			return nil
		})
	}
	for _, cand := range p.reap {
		reapASRDir(cand)
	}
	for _, flat := range p.flat {
		cleanupFlatASRWeight(flat.sidecar, flat.target)
	}
	asrDirMu.Lock()
	for _, marked := range p.marked {
		if n := asrActiveTempPaths[marked]; n > 1 {
			asrActiveTempPaths[marked] = n - 1
		} else {
			delete(asrActiveTempPaths, marked)
		}
	}
	asrDirMu.Unlock()
}

func cleanupStaleASRTempDirs(modelsDir string, sweepStages bool) {
	// Reject an unusable model root before journal recovery or any lock is
	// attempted. Recovering journals under "." or a filesystem root would put
	// the cross-process lock in the wrong directory, possibly a system root.
	if _, ok := asrValidModelRoot(asrModelDir(modelsDir)); !ok {
		return
	}
	// Recover abandoned flat-weight replacement transactions first. A record
	// restored here recreates the sidecar the next collection sees, so a crash
	// between parking the marker and replacing the weight stays recoverable.
	reconcileASRFlatTransactions(modelsDir)
	asrDirMu.Lock()
	plan := collectStaleASRTempDirsLocked(modelsDir, sweepStages)
	asrDirMu.Unlock()
	plan.run()
}

func collectStaleASRTempDirsLocked(modelsDir string, sweepStages bool) *asrCleanupPlan {
	plan := &asrCleanupPlan{}
	cleanBase, ok := asrValidModelRoot(asrModelDir(modelsDir))
	if !ok {
		return plan
	}
	entries, err := os.ReadDir(cleanBase)
	if err != nil {
		return plan
	}
	plan.root = cleanBase
	for _, entry := range entries {
		name := entry.Name()
		cand := canonicalPath(filepath.Join(cleanBase, name))
		if !isSafeChildPath(cleanBase, cand) {
			continue
		}
		// The verification namespace, the flat transaction records and the
		// cross-process flat-weight lock are private workspaces: nothing parked
		// there may ever be swept, even when it still carries a marker.
		if strings.HasPrefix(name, asrVerifyPrefix) || strings.HasPrefix(name, asrFlatTxPrefix) ||
			name == asrFlatLockName {
			continue
		}
		if asrActiveTempPaths[cand] > 0 || isPathPinnedLocked(cand) {
			continue
		}
		info, lErr := os.Lstat(cand)
		if lErr != nil {
			continue
		}
		if strings.HasPrefix(name, ".tmp-asr-stage-") {
			// Staleness needs a recursive WalkDir, so defer it outside the lock.
			if sweepStages && info.IsDir() {
				plan.markLocked(cand)
				plan.stages = append(plan.stages, cand)
			}
			continue
		}
		if isASRReapDirName(name) && info.IsDir() {
			asrActiveTempPaths[cand]++
			plan.reap = append(plan.reap, cand)
			continue
		}
		if isValidActivePointerTempName(name) {
			if info.Mode().IsRegular() {
				// Pointer temp files are published and renamed under the
				// model-root OS lock. Removal is deferred to plan.run so it can
				// run under the same lock instead of unlinking here.
				plan.markLocked(cand)
				plan.pointerTemps = append(plan.pointerTemps, cand)
			}
			continue
		}
		if strings.HasSuffix(name, asrDeletePendingMarker) && name != asrDeletePendingMarker {
			if !info.Mode().IsRegular() {
				continue
			}
			target := canonicalPath(strings.TrimSuffix(cand, asrDeletePendingMarker))
			if !isSafeChildPath(cleanBase, target) || isPathPinnedLocked(target) || asrActiveTempPaths[target] > 0 {
				continue
			}
			// A sidecar-derived target must never be a private control path. A
			// marker named ".kankan-asr-flat.lock.delete-pending", for example,
			// would otherwise let a sweep unlink the very lock inode its
			// cross-process mutual exclusion depends on.
			if isASRReservedFlatName(filepath.Base(target)) {
				continue
			}
			tInfo, tErr := os.Lstat(target)
			if errors.Is(tErr, os.ErrNotExist) {
				// Queue the orphaned sidecar for removal under the same
				// cross-process lock: a publisher in another process may be
				// about to install a weight at this exact name, and an
				// unlocked unlink could erase its fresh marker.
				plan.flat = append(plan.flat, asrFlatCleanup{sidecar: cand, target: target})
				continue
			}
			if tErr != nil || tInfo.IsDir() {
				continue
			}
			if tInfo.Mode().IsRegular() || tInfo.Mode()&os.ModeSymlink != 0 {
				// Read and unlink under the cross-process model-root lock, and
				// compare the identity recorded in the sidecar before removing
				// the target. A publisher in another process can otherwise
				// replace this weight after the sweep read the sidecar, and a
				// blind unlink would erase the replacement.
				plan.flat = append(plan.flat, asrFlatCleanup{sidecar: cand, target: target})
			}
			continue
		}
		if info.IsDir() {
			tombstone := filepath.Join(cand, asrDeletePendingMarker)
			if isRegularFileLstat(tombstone) {
				// Vacate the live path under the lock before queueing the
				// recursive removal. A concurrent download that reinstalls the
				// model at this exact path afterwards can never be caught by
				// the background deletion, which now targets a private name.
				if reapPath, ok := vacateTombstonedASRPathLocked(cand); ok {
					plan.reap = append(plan.reap, reapPath)
					delete(asrDeferredCleanup, cand)
					continue
				}
				// The rename failed (for example a busy file on Windows). Never
				// fall back to deleting the live path after the lock is
				// released: another process (or a caller using a symlink alias)
				// can vacate the path and install a fresh model in between, and
				// the sweep would then recursively delete that install. Keep
				// the tombstone on disk and defer the removal to a future
				// sweep that manages to rename it to a private reap path.
				if !isRegularFileLstat(filepath.Join(cand, asrDeletePendingMarker)) {
					// The verification rename found a fresh install and restored
					// it; nothing is queued for deletion any more.
					delete(asrDeferredCleanup, cand)
					continue
				}
				asrDeferredCleanup[cand] = true
				continue
			}
			// No tombstone: the path is a live install (or a fresh replacement
			// reused it after the old one was deleted), so any pending-deletion
			// bookkeeping for it is stale and must not hide it as uninstalled.
			delete(asrDeferredCleanup, cand)
		}
	}
	return plan
}

// cleanupFlatASRWeight removes one flat weight queued by a deletion sidecar.
// The deferred entry, pin state, marker and target are re-checked under asrDirMu
// immediately before the cross-process flat lock is taken, and the sidecar's
// recorded identity is verified immediately before the unlink, so a replacement
// weight published at the same name is never erased. On lock contention the
// deferred flag is derived from a validated marker, never from stale pre-lock
// state: a publisher that finished while this sweep waited has already removed
// the marker and must be reported as installed, and a corrupt or mismatched
// marker must not hide the weight it fails to authorize deleting.
func cleanupFlatASRWeight(sidecar, target string) {
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	if isPathPinnedLocked(target) || asrActiveTempPaths[target] > 0 {
		return
	}
	clearDeferred := false
	keepDeferred := false
	lockErr := withASRFlatLock(filepath.Dir(sidecar), func() error {
		markerPresent, markerErr := lstatASRDeletionMarker(sidecar)
		if markerErr != nil {
			// A non-regular marker or an Lstat error never authorizes a
			// deletion, so the weight stays live and visible.
			clearDeferred = true
			return nil
		}
		if !markerPresent {
			// The queue entry is already gone; a publisher may have replaced
			// both the weight and its marker.
			clearDeferred = true
			return nil
		}
		identity, state := asrReadWeightSidecarFn(sidecar)
		switch state {
		case asrWeightSidecarUnreadable, asrWeightSidecarCorrupt:
			// An unreadable or corrupt marker must never authorize unlinking
			// the target. It also cannot prove a deletion is queued, so it must
			// not hide the target from the catalog.
			clearDeferred = true
			return nil
		case asrWeightSidecarMissing:
			// The marker disappeared between the Lstat above and the read: no
			// deletion is queued any more, so the weight must survive.
			clearDeferred = true
			return nil
		case asrWeightSidecarLegacy, asrWeightSidecarVersioned:
			// Actionable; a versioned identity is verified below.
		default:
			// An unknown classification is neither an authorization nor a
			// reason to hide the target.
			clearDeferred = true
			return nil
		}
		if isASRReservedFlatName(filepath.Base(target)) {
			// A sidecar whose derived target is a private control path can never
			// authorize unlinking it. Leave all deferred bookkeeping untouched.
			return nil
		}
		// Tests model a second process publishing a replacement weight while
		// this sweep is paused right after reading the sidecar.
		asrFlatSweepReadFn()
		cur, err := os.Lstat(target)
		if errors.Is(err, os.ErrNotExist) {
			removeRegularFileIfPresent(sidecar)
			clearDeferred = !pathExistsLstat(sidecar)
			keepDeferred = !clearDeferred
			return nil
		}
		if err != nil || cur.IsDir() {
			keepDeferred = true
			return nil
		}
		if state == asrWeightSidecarVersioned {
			matches, matchErr := identity.matches(target)
			if matchErr != nil {
				keepDeferred = true
				return nil
			}
			if !matches {
				// The weight at this name is a replacement: the sidecar
				// describes a file another process already reaped. Drop the
				// stale marker and leave the replacement untouched.
				removeRegularFileIfPresent(sidecar)
				clearDeferred = !pathExistsLstat(sidecar)
				keepDeferred = !clearDeferred
				return nil
			}
		}
		if asrTargetIsControlAliasLocked(filepath.Dir(sidecar), target) {
			// Never unlink the lock inode or a live pointer through an alias.
			keepDeferred = true
			return nil
		}
		rmErr := asrRemoveFn(target)
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if pathExistsLstat(target) {
				_ = asrWeightTombstoneWriteFn(target)
			}
			keepDeferred = true
			return nil
		}
		removeRegularFileIfPresent(sidecar)
		clearDeferred = !pathExistsLstat(sidecar)
		keepDeferred = !clearDeferred
		return nil
	})
	if lockErr != nil {
		// A competing operation holds the model-root lock. Leave the weight and
		// its marker for the next sweep and derive visibility from the marker
		// actually on disk: only a valid legacy or identity-matching v2 marker
		// may hide an installed weight.
		keepDeferred = hasDeletePendingMarker(target)
		clearDeferred = !keepDeferred
	}
	if clearDeferred {
		delete(asrDeferredCleanup, target)
	}
	if keepDeferred {
		asrDeferredCleanup[target] = true
	}
}

// unpinASRPathByIDLocked releases exactly the acquisition recorded for id.
// Releasing one acquisition never releases another acquisition of the same
// spelling, so a session that pinned a symlink before it was retargeted keeps
// protecting its original target until its own release. Callers must hold
// asrDirMu.
func unpinASRPathByIDLocked(id uint64) {
	rec, ok := asrPinRecords[id]
	if !ok {
		return
	}
	// The record owns every ancestor identity captured for this acquisition, so
	// dropping it releases all of them at once; nothing is shared between
	// acquisitions and no global ancestor table can outlive its pin.
	delete(asrPinRecords, id)
	if n := asrPinnedDirs[rec.writtenPath]; n > 1 {
		asrPinnedDirs[rec.writtenPath] = n - 1
	} else {
		delete(asrPinnedDirs, rec.writtenPath)
	}
	drainASRDeferredCleanupLocked()
}

// drainASRDeferredCleanupLocked removes every deferred path no longer covered
// by a live pin. Entries are filtered with isPathPinnedLocked rather than by
// spelling because a queued target may be named through a case or hardlink
// alias, or may have been reached through a since-retargeted symlink. Each
// removal is marker-gated and identity-verified, so a replacement install or
// another acquisition's pin is never touched. Callers must hold asrDirMu.
func drainASRDeferredCleanupLocked() {
	var toRemove []string
	for deferred := range asrDeferredCleanup {
		if isPathPinnedLocked(deferred) {
			continue
		}
		toRemove = append(toRemove, deferred)
	}
	for _, deferred := range toRemove {
		removeDeferredPathLocked(deferred)
	}
}

// unpinASRPathByID releases the acquisition recorded for id.
func unpinASRPathByID(id uint64) {
	if id == 0 {
		return
	}
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	unpinASRPathByIDLocked(id)
}

// unpinASRPathLocked releases the newest acquisition recorded for path.
// Callers must hold asrDirMu.
func unpinASRPathLocked(path string) {
	clean := canonicalPath(path)
	if clean == "" {
		return
	}
	if rec := asrLatestPinRecordForPathLocked(clean); rec != nil {
		unpinASRPathByIDLocked(rec.token)
		return
	}
	// Legacy or test-cleared state: no snapshot remains, so only the count and
	// any now-unprotected deferred paths need attention.
	delete(asrPinnedDirs, clean)
	drainASRDeferredCleanupLocked()
}

// unpinASRModelDir releases one acquisition recorded for dir. Sessions that
// need to release their own snapshot (for example after a symlink was
// retargeted) should use unpinASRPathByID with the token returned by
// pinASRPathWithIDLocked.
func unpinASRModelDir(dir string) {
	if dir == "" {
		return
	}
	clean := canonicalPath(dir)
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	unpinASRPathLocked(clean)
}

// SupportsAutoDownload reports whether the model provides a file manifest or a .tar.bz2 archive.
func SupportsAutoDownload(spec ASRModelSpec) bool {
	if len(spec.Files) > 0 {
		return true
	}
	u, err := url.Parse(strings.TrimSpace(spec.DownloadURL))
	return err == nil && strings.HasSuffix(strings.ToLower(u.Path), ".tar.bz2")
}

// BuiltinASRModelIDs returns the built-in model IDs in catalog order. Unlike
// BuiltinASRModels it performs no disk I/O, so it is safe on a UI thread.
func BuiltinASRModelIDs() []string {
	ids := make([]string, len(builtinASRModels))
	for i, model := range builtinASRModels {
		ids[i] = model.id
	}
	return ids
}

// BuiltinASRModels reads the catalog and checks the model directory selected by
// KANKAN_ASR_MODEL_DIR or the user's kankan/asr-models configuration directory.
func BuiltinASRModels() []ASRModelSpec {
	return BuiltinASRModelsIn("")
}

// isDeferredCleanupPathLocked reports whether path is scheduled for deletion
// according to what is actually on disk. In-memory asrDeferredCleanup entries
// are bookkeeping only: an intact model with no actionable marker — or with a
// corrupt, unreadable, non-regular or mismatched sidecar — stays visible even
// when stale bookkeeping claims it was queued. A symlinked path is classified
// through the canonical weight it resolves to as well, and a corrupt sidecar
// beside the link never masks a valid marker beside the target: the marker
// checks below are independent, so a broken alias marker only fails to prove
// anything on its own and is never treated as proof of absence.
//
// Ancestors are walked on disk rather than only through asrDeferredCleanup: a
// tombstone published by another process, or left behind before a restart,
// hides everything inside the queued directory even when this process never
// queued it. Callers must hold asrDirMu.
func isDeferredCleanupPathLocked(path string) bool {
	clean := canonicalFilesystemPath(path)
	if clean == "" {
		return false
	}
	if _, valid := asrDeletionMarkerPresenceLocked(clean); valid {
		return true
	}
	resolved := clean
	if target, err := filepath.EvalSymlinks(clean); err == nil {
		if cleanResolved := canonicalFilesystemPath(target); cleanResolved != "" {
			resolved = cleanResolved
			if cleanResolved != clean {
				if _, valid := asrDeletionMarkerPresenceLocked(cleanResolved); valid {
					return true
				}
			}
		}
	}
	// A path inside a directory that is queued with a valid tombstone is hidden
	// with that directory; a stale in-memory entry for an ancestor whose marker
	// is gone hides nothing. Both the written spelling and the resolved target
	// spelling are checked, so a link into a queued generation stays hidden.
	if hasAncestorDeletePendingMarker(clean) {
		return true
	}
	if resolved != clean && hasAncestorDeletePendingMarker(resolved) {
		return true
	}
	// In-memory entries can name an alias spelling that neither walked chain
	// reaches (for example a deferred spelling whose symlinked component was
	// removed after the queue was written); keep them as an additional hint,
	// still gated on a marker that is actually on disk.
	for deferred := range asrDeferredCleanup {
		d := canonicalPath(deferred)
		if d == "" {
			continue
		}
		if !isSafeChildPath(d, clean) && (resolved == clean || !isSafeChildPath(d, resolved)) {
			continue
		}
		if hasDeletePendingMarker(d) {
			return true
		}
	}
	return false
}

// hasAncestorDeletePendingMarker reports whether a strict ancestor directory of
// path carries a valid in-directory deletion tombstone. The walk is bounded so a
// filesystem that never converges on a root (or a pathological spelling) cannot
// spin forever. Ancestors use the same marker validation as direct lookups.
func hasAncestorDeletePendingMarker(path string) bool {
	cur := canonicalFilesystemPath(path)
	if cur == "" {
		return false
	}
	for depth := 0; depth < 128; depth++ {
		parent := filepath.Dir(cur)
		if parent == "" || parent == cur {
			return false
		}
		if hasDeletePendingMarkerAt(parent) {
			return true
		}
		cur = parent
	}
	return false
}

func isSafeChildPath(baseDir, candidate string) bool {
	cleanBase := canonicalPath(baseDir)
	cleanCand := canonicalPath(candidate)
	if cleanBase == "" || cleanCand == "" || cleanCand == cleanBase || filepath.Dir(cleanCand) == cleanCand {
		return false
	}
	rel, err := filepath.Rel(cleanBase, cleanCand)
	if err != nil || rel == "" || rel == "." || rel == ".." ||
		strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return runtime.GOOS != "windows" || asrChildPrefixMatches(cleanBase, cleanCand, rel)
}

// filepath.Rel on Windows folds case even in case-sensitive directories.
// Recover the candidate's original prefix and compare directory identities
// whenever Rel accepted a differently spelled prefix.
func asrChildPrefixMatches(base, candidate, rel string) bool {
	prefix := candidate
	for range strings.Count(rel, string(filepath.Separator)) + 1 {
		prefix = filepath.Dir(prefix)
	}
	if prefix == base {
		return true
	}
	baseInfo, err := os.Stat(base)
	if err != nil || !baseInfo.IsDir() {
		return false
	}
	prefixInfo, err := os.Stat(prefix)
	return err == nil && os.SameFile(baseInfo, prefixInfo)
}

// DeleteASRModel removes an installed built-in ASR model from the directory
// selected by KANKAN_ASR_MODEL_DIR or the user's kankan/asr-models configuration directory.
// It is idempotent when the model is not installed and defers removal of any
// model path currently pinned by an active LiveASRSession until that session ends.
// The optional punctuation model (ID "punctuation") is handled by DeletePunctuationModel.
func DeleteASRModel(spec ASRModelSpec) error {
	return DeleteASRModelIn(spec, "")
}

// DeleteASRModelIn removes an installed built-in ASR model from modelDir
// (falling back to KANKAN_ASR_MODEL_DIR or the user's configuration directory when empty).
// A spec whose ID is "punctuation" is delegated to DeletePunctuationModelIn.
func DeleteASRModelIn(spec ASRModelSpec, modelDir string) error {
	id := strings.TrimSpace(spec.ID)
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`+"\x00") || strings.Contains(id, "..") {
		return fmt.Errorf("invalid ASR model ID: %q", spec.ID)
	}
	if strings.EqualFold(id, punctuationModelID) {
		return DeletePunctuationModelIn(modelDir)
	}
	var model *asrModel
	for i := range builtinASRModels {
		if strings.EqualFold(builtinASRModels[i].id, id) {
			model = &builtinASRModels[i]
			break
		}
	}
	if model == nil {
		return fmt.Errorf("unknown ASR model ID: %q", spec.ID)
	}

	rawBase := asrModelDir(modelDir)
	if rawBase == "" {
		return errors.New("cannot determine ASR model directory")
	}
	cleanBase, ok := asrValidModelRoot(rawBase)
	if !ok {
		return fmt.Errorf("invalid ASR model directory: %q", rawBase)
	}

	asrDirMu.Lock()

	if _, err := os.Stat(cleanBase); errors.Is(err, os.ErrNotExist) {
		asrDirMu.Unlock()
		return nil
	} else if err != nil {
		asrDirMu.Unlock()
		return err
	}

	var firstErr error
	var reaps []string
	// The model-root OS lock is held from before the .active pointer removal
	// through generation enumeration and every removal or tombstoning. Holding
	// it only around the pointer removal left a window in which a concurrent
	// publisher could install a generation that the deletion then enumerated
	// and removed.
	lockErr := withASRFlatLock(cleanBase, func() error {
		ptrPath := filepath.Join(cleanBase, model.directory+".active")
		if isSafeChildPath(cleanBase, ptrPath) {
			if asrSameFileIdentity(ptrPath, filepath.Join(cleanBase, asrFlatLockName)) {
				return fmt.Errorf("refusing to unlink ASR control lock via pointer %q", ptrPath)
			}
			if err := winproc.RetrySharingViolation(func() error { return os.Remove(ptrPath) }); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove ASR model pointer %q: %w", ptrPath, err)
			}
			asrDeleteCriticalSectionFn("pointer-removed")
		}

		seen := map[string]struct{}{}
		var targets []string
		addTarget := func(p string) {
			p = canonicalPath(p)
			if !isSafeChildPath(cleanBase, p) {
				return
			}
			if _, ok := seen[p]; ok {
				return
			}
			seen[p] = struct{}{}
			targets = append(targets, p)
		}

		addTarget(filepath.Join(cleanBase, model.directory))
		addTarget(filepath.Join(cleanBase, model.id))
		if aliasPointer := filepath.Join(cleanBase, model.id+".active"); isRegularFileLstat(aliasPointer) {
			addTarget(aliasPointer)
		}
		if entries, err := os.ReadDir(cleanBase); err == nil {
			for _, entry := range entries {
				if entry.IsDir() && (asrVersionName(entry.Name(), model.directory) || asrVersionName(entry.Name(), model.id)) {
					addTarget(filepath.Join(cleanBase, entry.Name()))
				}
			}
		}
		for _, name := range flatASRWhisperNames(model.id) {
			addTarget(filepath.Join(cleanBase, name))
		}
		asrDeleteCriticalSectionFn("targets-enumerated")

		for _, cand := range targets {
			info, err := os.Lstat(cand)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("stat ASR model path %q: %w", cand, err)
				}
				continue
			}
			if isPathPinnedLocked(cand) {
				if deferErr := markDeferredCleanupRootLocked(cand); deferErr != nil && firstErr == nil {
					firstErr = deferErr
				}
				asrDeleteCriticalSectionFn("target-deferred")
				continue
			}
			if info.IsDir() {
				// Vacate the live path under the lock and delete the private path
				// afterwards: a concurrent download may reinstall to the same
				// directory name the instant the lock is released.
				if reapPath, ok := vacateASRPathLocked(cand); ok {
					reaps = append(reaps, reapPath)
					delete(asrDeferredCleanup, cand)
					asrDeleteCriticalSectionFn("target-removed")
					continue
				}
			}
			var rmErr error
			if info.IsDir() {
				rmErr = removeTombstonedDir(cand)
			} else {
				// Flat weights and pointer files are deleted under the same
				// cross-process lock their publication uses. The lock is
				// already held for the whole deletion, so the under-lock
				// variant is required.
				rmErr = deleteFlatASRWeightUnderLock(cand)
			}
			if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				if pathExistsLstat(cand) && info.IsDir() {
					if deferErr := markDeferredCleanupRootLocked(cand); deferErr != nil && firstErr == nil {
						firstErr = deferErr
					}
				}
				if firstErr == nil {
					firstErr = fmt.Errorf("remove ASR model path %q: %w", cand, rmErr)
				}
			} else if !pathExistsLstat(cand) && info.IsDir() {
				delete(asrDeferredCleanup, cand)
			}
			asrDeleteCriticalSectionFn("target-removed")
		}
		return nil
	})
	asrDirMu.Unlock()
	for _, reapPath := range reaps {
		reapASRDir(reapPath)
	}
	if lockErr != nil {
		return lockErr
	}
	return firstErr
}

// BuiltinASRModelsIn checks an explicit directory, as used by LiveASRConfig.
func BuiltinASRModelsIn(modelDir string) []ASRModelSpec {
	// Catalog polling is frequent; only the staging-directory walk is
	// throttled. Tombstone and pointer cleanup stay immediate so a deleted
	// model never reappears.
	cleanupStaleASRTempDirsAuto(modelDir)
	asrDirMu.RLock()
	defer asrDirMu.RUnlock()
	modelDir = asrModelDir(modelDir)
	models := make([]ASRModelSpec, 0, len(builtinASRModels))
	for _, model := range builtinASRModels {
		download := asrModelCDN + model.directory + "/"
		if model.archive {
			download = asrModelCDN + model.directory + ".tar.bz2"
		}
		path, _, err := model.sherpaFilesLocked(modelDir)
		if err == nil && isDeferredCleanupPathLocked(path) {
			path = ""
			err = errors.New("model scheduled for deletion")
		}
		if err != nil {
			path = findWhisperModel(modelDir, model.id)
			if isDeferredCleanupPathLocked(path) {
				path = ""
			}
		}
		models = append(models, ASRModelSpec{
			ID: model.id, Name: model.name, Language: model.language, Runtime: model.runtime,
			DownloadURL: download, Installed: path != "", LocalPath: path,
			Files: asrModelDownloadFiles(model),
		})
	}
	return models
}

// asrModelDownloadFiles expands a multi-file model's relative paths into the
// absolute CDN URLs and model-root-relative paths that DownloadASRModel needs.
func asrModelDownloadFiles(model asrModel) []ASRDownloadFile {
	if len(model.files) == 0 {
		return nil
	}
	files := make([]ASRDownloadFile, 0, len(model.files))
	for _, file := range model.files {
		relative := strings.Trim(filepath.ToSlash(strings.TrimSpace(file.RelativePath)), "/")
		if relative == "" || relative == "." || strings.HasPrefix(relative, "../") {
			continue
		}
		downloadURL := strings.TrimSpace(file.URL)
		if downloadURL == "" {
			downloadURL = asrModelCDN + model.directory + "/" + relative
		}
		files = append(files, ASRDownloadFile{
			URL:          downloadURL,
			RelativePath: model.directory + "/" + relative,
			Size:         file.Size,
			SHA256:       file.SHA256,
		})
	}
	return files
}

func asrModelDir(modelDir string) string {
	if strings.TrimSpace(modelDir) != "" {
		return modelDir
	}
	if dir := os.Getenv("KANKAN_ASR_MODEL_DIR"); strings.TrimSpace(dir) != "" {
		return dir
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "kankan", "asr-models")
	}
	return ""
}

// asrResolveExistingPath resolves every symlink in p, following the deepest
// existing ancestor and re-appending the not-yet-existing suffix. The final
// path does not have to exist.
func asrResolveExistingPath(p string) (string, bool) {
	p = filepath.Clean(p)
	suffix := ""
	for {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			if suffix != "" {
				resolved = filepath.Join(resolved, suffix)
			}
			return filepath.Clean(resolved), true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", false
		}
		base := filepath.Base(p)
		if suffix == "" {
			suffix = base
		} else {
			suffix = filepath.Join(base, suffix)
		}
		p = parent
	}
}

// asrIsFilesystemRoot reports whether p names a filesystem root ("/" or a
// Windows volume root). filepath.Dir is its own parent only for such a root.
func asrIsFilesystemRoot(p string) bool {
	return p == "" || p == string(filepath.Separator) || filepath.Dir(p) == p
}

// asrValidModelRoot canonicalizes a model-root path and rejects every value
// that must never receive the cross-process lock file or a journal sweep:
// empty, the current directory, parent traversal roots and filesystem roots
// ("/" or a Windows volume root). Symlinks are resolved as well, so a link that
// points at a filesystem root is rejected like the root itself. Validation
// happens before any lock is taken or any journal recovery walks the directory.
func asrValidModelRoot(raw string) (string, bool) {
	if strings.TrimSpace(raw) == "" {
		return "", false
	}
	clean := filepath.Clean(raw)
	if clean == "." || clean == ".." || filepath.Dir(clean) == clean {
		return "", false
	}
	cleanBase := canonicalFilesystemPath(clean)
	if cleanBase == "" || asrIsFilesystemRoot(cleanBase) {
		return "", false
	}
	// Resolve symlinks: a link whose target is a filesystem root would put the
	// lock file and journal recovery at that root. The original canonical path
	// is returned so callers keep their spelling; only the resolved target is
	// judged.
	resolved, ok := asrResolveExistingPath(cleanBase)
	if !ok || asrIsFilesystemRoot(resolved) {
		return "", false
	}
	return cleanBase, true
}

var (
	ErrASRBackendUnavailable = errors.New("local ASR backend unavailable")
	ErrASRAlreadyRunning     = errors.New("live ASR session is already running")
)

// APTV's SherpaASRError cases. Each one names a distinct install or recognizer
// problem so the UI can tell the user exactly what to fix instead of collapsing
// every failure into one generic message.
var (
	ErrASRNoActiveModel        = errors.New("模型未选择")
	ErrASRModelDirMissing      = errors.New("模型目录不存在")
	ErrASRTokensMissing        = errors.New("缺 tokens.txt")
	ErrASRMissingModelFiles    = errors.New("缺少模型权重文件")
	ErrASRUnsupportedFamily    = errors.New("模型类型不支持")
	ErrASRRecognizerInitFailed = errors.New("模型初始化失败")
)

// sherpaASRErrorReasons keeps the user-facing reason for every sentinel in one
// place. Order matters: when a wrapped error carries several sentinels the most
// actionable reason wins.
var sherpaASRErrorReasons = []struct {
	err    error
	reason string
}{
	{ErrASRNoActiveModel, "模型未选择"},
	{ErrASRModelDirMissing, "模型目录不存在"},
	{ErrASRTokensMissing, "缺 tokens.txt"},
	{ErrASRMissingModelFiles, "缺少模型权重文件"},
	{ErrASRUnsupportedFamily, "模型类型不支持"},
	{ErrASRRecognizerInitFailed, "模型初始化失败"},
}

// FormatASRError returns the exact user-facing Chinese reason for a
// SherpaASRError sentinel, without collapsing the six cases. Unknown errors
// fall back to their own message so no diagnostic detail is lost.
func FormatASRError(err error) string {
	if err == nil {
		return ""
	}
	for _, item := range sherpaASRErrorReasons {
		if errors.Is(err, item.err) {
			return item.reason
		}
	}
	return err.Error()
}

type LiveSubtitleLine struct {
	ID             uint64
	Original       string
	Translated     string
	TranslationGen uint64
	Final          bool
	Timestamp      time.Time
	MediaStart     time.Duration // start of the captured chunk for finite media
	MediaEnd       time.Duration // end of the captured chunk; zero for live input
}

type LiveASRConfig struct {
	ModelDir    string
	ModelID     string // a built-in ID, a local model name, or a Whisper model file
	StreamURL   string
	IsFinite    bool          // pace audio capture and preserve every chunk for finite media
	StartOffset time.Duration // seek to this position before capturing audio
	// PlaybackRate is the player's current speed for a finite input (VOD or a
	// local file). Capture is read at the same rate so subtitles stay aligned
	// with the audio at 0.5x/2x. Positive finite rates are clamped to
	// [0.25, 4.0]. Other values mean normal speed.
	PlaybackRate       float64
	UserAgent          string
	Headers            map[string]string
	ProxyURL           string
	DisableSystemProxy bool
	FFmpegPath         string
	WhisperBinPath     string // optional explicit path to a Whisper or sherpa-onnx executable
	AudioTrackIndex    int    // zero-indexed audio track (-map 0:a:<idx>)
	ChunkSeconds       int
	Translator         *Translator
	Media              MediaContext

	// DisplayMode opts into the 3-tier subtitle stabilizer. The empty zero
	// value keeps the legacy behavior: every caption update is emitted
	// immediately. Setting realtime/smooth/stable routes updates through a
	// SubtitleStabilizer before translation and display.
	DisplayMode DisplayMode
	// EnablePunctuation cleans caption whitespace and restores terminal
	// punctuation on finalized chunks, using the optional punctuation model
	// when available and a deterministic local fallback otherwise.
	EnablePunctuation bool

	// OnTranslationError is called when Run emits an original without its
	// translation after a provider error. FeedCaption returns that error.
	OnTranslationError func(error)

	// OnChunkError is called when one audio chunk could not be transcribed and
	// was skipped. The session keeps running until
	// asrMaxConsecutiveChunkFailures chunks fail in a row.
	OnChunkError func(error)
}

// LiveASRSession feeds local ASR and external captions through the same
// rolling context. Its callback runs synchronously in caption order.
type LiveASRSession struct {
	config  LiveASRConfig
	onLine  func(LiveSubtitleLine)
	running atomic.Bool
	gate    chan struct{}
	nextID  uint64
	partial uint64
	history []string

	// Optional caption post-processing. Both stay nil unless the config opts
	// in, preserving the legacy emission path exactly.
	stabilizer  *SubtitleStabilizer
	punctuation *PunctuationRestorer
}

// NewLiveASRSession creates a session. The onLine callback may be nil. A
// callback must return before submitting another caption to the same session.
func NewLiveASRSession(config LiveASRConfig, onLine func(LiveSubtitleLine)) *LiveASRSession {
	config.Headers = maps.Clone(config.Headers)
	if config.ChunkSeconds <= 0 {
		config.ChunkSeconds = 4
	}
	config.ChunkSeconds = min(config.ChunkSeconds, 30)
	config.PlaybackRate = sanitizeASRPlaybackRate(config.PlaybackRate)
	// No disk I/O here: constructors run on the UI thread. The stale-stage
	// sweep happens in Run, via acquireBackend, on the caller's worker.
	session := &LiveASRSession{config: config, onLine: onLine, gate: make(chan struct{}, 1)}
	if config.DisplayMode != "" {
		session.stabilizer = NewSubtitleStabilizer(config.DisplayMode, 0)
	}
	if config.EnablePunctuation {
		session.punctuation = NewPunctuationRestorer(config.ModelDir, "")
	}
	return session
}

func sanitizeASRPlaybackRate(rate float64) float64 {
	if math.IsNaN(rate) || math.IsInf(rate, 0) || rate <= 0 {
		return 1
	}
	return min(max(rate, 0.25), 4)
}

// FeedCaption emits a caption. Partial updates and their final line reuse one
// ID. Only final captions are translated and added to context. A provider
// failure still emits the original line and returns the translation error.
func (s *LiveASRSession) FeedCaption(ctx context.Context, text string, final bool) error {
	return s.feedCaption(ctx, LiveSubtitleLine{Original: text, Final: final, Timestamp: time.Now()}, nil)
}

func (s *LiveASRSession) feedCaption(ctx context.Context, line LiveSubtitleLine, jobs chan<- captionTranslation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.gate == nil {
		return errors.New("construct the ASR session with NewLiveASRSession")
	}
	text := strings.TrimSpace(line.Original)
	if text == "" && !line.Final {
		return nil
	}
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if text == "" {
		// An empty final closes the open utterance. Without this the next
		// utterance would keep reusing the abandoned partial's caption ID.
		s.partial = 0
		s.stabilizer.Reset()
		return nil
	}

	line.Original = text
	if s.punctuation != nil {
		restored := s.punctuation.Restore(ctx, text, line.Final)
		if restored == "" {
			// A punctuation-only final (for example "，") can normalize down to
			// nothing. Never drop a non-empty caption here: the stabilizer and
			// the active partial ID must still see the final, otherwise the
			// partial stays open and the next utterance reuses its ID.
			restored = text
		}
		line.Original = restored
	}
	if s.stabilizer != nil {
		// Dropped partials never consume caption IDs or reach translation.
		out, emit := s.stabilizer.Process(line)
		if !emit {
			return nil
		}
		line = out
	}
	text = line.Original

	id := s.partial
	if id == 0 {
		s.nextID++
		id = s.nextID
	}
	line.ID = id
	line.Original = text
	var translationErr error
	var queued captionTranslation
	if line.Final {
		if s.config.Translator != nil {
			if jobs == nil {
				translationErr = s.translateCaption(ctx, &line, s.history)
			} else {
				// The queue holds optional translations only. Every original
				// reaches the callback below, including under queue pressure.
				if len(jobs) < cap(jobs) {
					queued = captionTranslation{line: line, history: slices.Clone(s.history)}
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(s.history) == maxContextLines {
			copy(s.history, s.history[1:])
			s.history = s.history[:maxContextLines-1]
		}
		s.history = append(s.history, text)
		s.partial = 0
	} else {
		s.partial = id
	}
	// Translation, punctuation, or the callback of another goroutine may have
	// outlived the playback that owns ctx; never emit into a cancelled session.
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.onLine != nil {
		s.onLine(line)
	}
	if queued.line.ID != 0 {
		// The submission gate admits one producer. Capacity checked above
		// remains available while the original is delivered.
		jobs <- queued
	}
	return translationErr
}

type captionTranslation struct {
	line    LiveSubtitleLine
	history []string
}

func (s *LiveASRSession) translateCaption(ctx context.Context, line *LiveSubtitleLine, history []string) error {
	t := s.config.Translator
	// Retry once if settings changed during the provider call.
	for range 2 {
		version := t.ConfigVersion()
		translated, err := t.Translate(ctx, line.Original, history, s.config.Media)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if t.ConfigVersion() != version {
			continue
		}
		if translated != "" {
			line.Translated = translated
			line.TranslationGen = version
		}
		return err
	}
	return nil
}

// One worker per audio capture. The submission gate serializes callbacks so a
// translated update cannot overtake its own original. Provider I/O never owns it.
func (s *LiveASRSession) translateCaptions(ctx context.Context, jobs <-chan captionTranslation) {
	for job := range jobs {
		if ctx.Err() != nil {
			return
		}
		err := s.translateCaption(ctx, &job.line, job.history)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			if s.config.OnTranslationError != nil {
				s.config.OnTranslationError(err)
			}
			continue
		}
		if job.line.Translated == "" || s.onLine == nil {
			continue
		}
		s.publishTranslation(ctx, job.line)
	}
}

func (s *LiveASRSession) publishTranslation(ctx context.Context, line LiveSubtitleLine) {
	select {
	case s.gate <- struct{}{}:
		defer func() { <-s.gate }()
	case <-ctx.Done():
		return
	}
	if ctx.Err() == nil && line.TranslationGen == s.config.Translator.ConfigVersion() {
		s.onLine(line)
	}
}

type localASR struct {
	bin      string
	args     []string
	language string
	model    string
	kind     string
	modelDir string
	// pinPaths lists the exact model files this backend opens (tokens table and
	// every selected ONNX weight). A selected file can be a symlink into a
	// sibling installation; pinning only modelDir would leave that sibling
	// deletable while the session still reads through the link. acquireBackend
	// pins modelDir plus every path here.
	pinPaths []string
}

const (
	asrWhisperCLI    = "whisper-cli"
	asrWhisper       = "whisper"
	asrSherpa        = "sherpa-onnx"
	asrSherpaOffline = "sherpa-onnx-offline"
)

func (s *LiveASRSession) acquireBackend() (localASR, func(), error) {
	// Sweep before taking the lock: the stale-stage walk and tombstone
	// removals must never run while asrDirMu is held.
	CleanupStaleASRTempDirs(s.config.ModelDir)
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	b, err := s.backendLocked()
	if err != nil {
		return localASR{}, func() {}, err
	}
	// Pin the model directory and every selected file. Each acquisition
	// records its own snapshot, so when a selected weight or tokens table is a
	// symlink into a sibling installation, deleting that sibling sees this
	// session's pin (through the resolved target and its captured ancestors)
	// and defers removal until the release below. Duplicate spellings (for
	// example a selected file that is the directory pin itself) are acquired
	// once.
	var pinIDs []uint64
	seen := make(map[string]struct{}, 1+len(b.pinPaths))
	pinOne := func(path string) {
		clean := canonicalPath(path)
		if clean == "" {
			return
		}
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		pinIDs = append(pinIDs, pinASRPathWithIDLocked(clean))
	}
	if b.modelDir != "" {
		pinOne(b.modelDir)
	}
	for _, path := range b.pinPaths {
		pinOne(path)
	}
	if len(pinIDs) == 0 {
		return b, func() {}, nil
	}
	// Release exactly this acquisition's snapshots: another session may have
	// acquired the same spelling after a symlink was retargeted, and its target
	// must stay protected until its own release.
	return b, func() {
		for _, id := range pinIDs {
			unpinASRPathByID(id)
		}
	}, nil
}

func (s *LiveASRSession) backend() (localASR, error) {
	asrDirMu.RLock()
	defer asrDirMu.RUnlock()
	return s.backendLocked()
}

func (s *LiveASRSession) backendLocked() (localASR, error) {
	config := s.config
	dir := asrModelDir(config.ModelDir)
	id := strings.TrimSpace(config.ModelID)
	if id == "" {
		return localASR{}, fmt.Errorf("%w: %w: select a built-in model or set ModelID to a local Whisper model file", ErrASRBackendUnavailable, ErrASRNoActiveModel)
	}
	var requestedBin, requestedKind string
	if config.WhisperBinPath != "" {
		var err error
		requestedBin, err = lookPathOrStandardPaths(config.WhisperBinPath)
		if err != nil {
			return localASR{}, fmt.Errorf("%w: %w: set WhisperBinPath to an installed ASR executable: %w", ErrASRBackendUnavailable, ErrASRRecognizerInitFailed, err)
		}
		requestedKind = strings.TrimSuffix(strings.ToLower(filepath.Base(requestedBin)), ".exe")
	}

	language := "auto"
	var sherpaIssue error
	for _, model := range builtinASRModels {
		if model.id != id {
			continue
		}
		language = model.language
		modelPath, flags, pinPaths, err := model.sherpaFilesWithPathsLocked(dir)
		if err == nil && isDeferredCleanupPathLocked(modelPath) {
			modelPath, flags, pinPaths, err = "", nil, nil, fmt.Errorf("model %s is scheduled for deletion", model.id)
		}
		sherpaIssue = err
		if err == nil {
			kind := asrSherpaOffline
			if model.runtime == "online" {
				kind = asrSherpa
			}
			bin := requestedBin
			if bin == "" {
				bin, err = lookPathOrStandardPaths(kind)
				if err != nil {
					err = fmt.Errorf("%w: %w", ErrASRRecognizerInitFailed, err)
				}
			} else if requestedKind != kind {
				err = fmt.Errorf("%w: the %s model requires %s", ErrASRUnsupportedFamily, model.id, kind)
			}
			if err == nil {
				for i, flag := range flags {
					name, value, _ := strings.Cut(flag, "=")
					if name == "--num-threads" {
						continue
					}
					argPath, err := narrowCLIPath(value)
					if err != nil {
						return localASR{}, fmt.Errorf("%s model path: %w", kind, err)
					}
					flags[i] = name + "=" + argPath
				}
				return localASR{kind: kind, bin: bin, args: flags, modelDir: modelPath, pinPaths: pinPaths}, nil
			}
			sherpaIssue = err
		}
		break
	}
	model := findWhisperModel(dir, id)
	if isDeferredCleanupPathLocked(model) {
		model = ""
	}
	if model == "" {
		if sherpaIssue != nil {
			return localASR{}, fmt.Errorf("%w: %w; install the matching sherpa-onnx executable and unpack its model in %q, or select a local Whisper model", ErrASRBackendUnavailable, sherpaIssue, dir)
		}
		return localASR{}, fmt.Errorf("%w: %w: install whisper-cli or whisper and place the selected model in %q or set ModelID to its file path", ErrASRBackendUnavailable, ErrASRRecognizerInitFailed, dir)
	}
	kind := asrWhisperCLI
	if strings.EqualFold(filepath.Ext(model), ".pt") {
		kind = asrWhisper
	}
	bin := requestedBin
	if bin == "" {
		if kind == asrWhisperCLI {
			// whisper.cpp may be installed as whisper-cli, whisper, or legacy main.
			bin = findBinaryInStandardPaths(asrWhisperCLI, asrWhisper, "main")
		} else {
			bin = findBinaryInStandardPaths(kind)
		}
	}
	if bin == "" || requestedKind == asrSherpa || requestedKind == asrSherpaOffline || (kind == asrWhisper && requestedKind == asrWhisperCLI) {
		return localASR{}, fmt.Errorf("%w: %w: install the %s executable for model %q and set WhisperBinPath if needed", ErrASRBackendUnavailable, ErrASRRecognizerInitFailed, kind, model)
	}
	pinPath := filepath.Clean(model)
	if dir != "" && filepath.Dir(pinPath) == filepath.Join(filepath.Clean(dir), id) {
		pinPath = filepath.Dir(pinPath)
	}
	return localASR{kind: kind, bin: bin, language: language, model: model, modelDir: pinPath}, nil
}

func findWhisperModel(dir, id string) string {
	ext := strings.ToLower(filepath.Ext(id))
	if ext == ".bin" || ext == ".pt" {
		if filepath.IsAbs(id) {
			if regularModelFile(id) {
				return id
			}
			return ""
		}
		if dir != "" && regularModelFile(filepath.Join(dir, id)) {
			return filepath.Join(dir, id)
		}
		if regularModelFile(id) {
			return id
		}
		return ""
	}
	if dir == "" {
		return ""
	}
	sizesByDir := map[string]map[string]int64{}
	for _, name := range []string{id + ".bin", "ggml-" + id + ".bin", id + ".pt", filepath.Join(id, "model.bin"), filepath.Join(id, "model.pt")} {
		path := filepath.Join(dir, name)
		markerDir := filepath.Dir(path)
		sizes, ok := sizesByDir[markerDir]
		if !ok {
			sizes = readASRCompleteSizes(markerDir)
			sizesByDir[markerDir] = sizes
		}
		if weightFileMatches(sizes, path) {
			return path
		}
	}
	return ""
}

const (
	asrCompleteMarker           = ".kankan-asr-complete"
	asrDeletePendingMarker      = ".kankan-delete-pending"
	minVerifiedModelWeightBytes = int64(64 << 10) // 64 KiB floor rejects legacy 1-byte/truncated partial weights
)

func regularModelFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}

// readASRCompleteSizes parses .kankan-asr-complete once so validating a model
// directory reads the marker a single time instead of once per weight file.
func readASRCompleteSizes(dir string) map[string]int64 {
	data, err := os.ReadFile(filepath.Join(dir, asrCompleteMarker))
	if err != nil {
		return nil
	}
	sizes := make(map[string]int64)
	for _, line := range strings.Split(string(data), "\n") {
		name, rawSize, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || name == "" {
			continue
		}
		size, err := strconv.ParseInt(rawSize, 10, 64)
		if err != nil {
			continue
		}
		sizes[name] = size
	}
	return sizes
}

func weightFileMatches(sizes map[string]int64, path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() < minVerifiedModelWeightBytes {
		return false
	}
	if recorded, ok := sizes[filepath.Base(path)]; ok {
		return info.Size() == recorded
	}
	return true
}

func writeASRCompleteMarker(modelDir string) error {
	entries, err := os.ReadDir(modelDir)
	if err != nil {
		return err
	}
	var b strings.Builder
	for _, entry := range entries {
		if entry.IsDir() || entry.Name() == asrCompleteMarker || entry.Name() == asrDeletePendingMarker {
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			continue
		}
		fmt.Fprintf(&b, "%s=%d\n", entry.Name(), info.Size())
	}
	return os.WriteFile(filepath.Join(modelDir, asrCompleteMarker), []byte(b.String()), 0o644)
}

// Published versions use the model directory name followed by .v and a numeric timestamp.
func asrVersionName(name, id string) bool {
	suffix, ok := strings.CutPrefix(name, id+".v")
	if !ok {
		return false
	}
	_, err := strconv.ParseUint(suffix, 10, 64)
	return err == nil
}

func (m asrModel) readInstallDir(root, name string) (string, []os.DirEntry, error) {
	if data, err := os.ReadFile(filepath.Join(root, name+".active")); err == nil {
		active := strings.TrimSpace(string(data))
		if active != "" && active != "." && active != ".." && !strings.ContainsAny(active, `/\`) &&
			(name != m.id || active == name || asrVersionName(active, name)) {
			path := filepath.Join(root, active)
			if entries, err := os.ReadDir(path); err == nil {
				return path, entries, nil
			}
		}
	}
	path := filepath.Join(root, name)
	entries, err := os.ReadDir(path)
	return path, entries, err
}

// sherpaFiles validates the Sherpa model installed under dir. It acquires
// asrDirMu for the deferred-cleanup checks, so callers that already hold the
// lock (for example backendLocked and BuiltinASRModelsIn) must call
// sherpaFilesLocked instead.
func (m asrModel) sherpaFiles(dir string) (string, []string, error) {
	asrDirMu.RLock()
	defer asrDirMu.RUnlock()
	return m.sherpaFilesLocked(dir)
}

// sherpaFilesLocked is sherpaFiles for callers already holding asrDirMu (read
// or write). Every required file is checked for a pending deletion, including
// a queued weight reached through a symlinked tokens.txt or ONNX weight, so a
// catalog listing and a backend acquisition agree about an unavailable model.
func (m asrModel) sherpaFilesLocked(dir string) (string, []string, error) {
	path, args, _, err := m.sherpaFilesWithPathsLocked(dir)
	return path, args, err
}

// sherpaFilesWithPathsLocked is sherpaFilesLocked that also reports the exact
// files a backend invocation opens: tokens.txt plus every selected ONNX weight.
// acquireBackend pins each of them, because a selected file can be a symlink
// into a sibling installation and pinning only the model directory would leave
// that sibling deletable while the session is still reading through the link.
// Callers must hold asrDirMu.
func (m asrModel) sherpaFilesWithPathsLocked(dir string) (string, []string, []string, error) {
	if dir == "" {
		return "", nil, nil, fmt.Errorf("%w: set the ASR model directory", ErrASRModelDirMissing)
	}
	path, entries, err := m.readInstallDir(dir, m.directory)
	if errors.Is(err, os.ErrNotExist) {
		path, entries, err = m.readInstallDir(dir, m.id)
	}
	if err != nil {
		return "", nil, nil, fmt.Errorf("%w: cannot read model directory %q: %w", ErrASRModelDirMissing, path, err)
	}
	tokens := filepath.Join(path, "tokens.txt")
	if !regularModelFile(tokens) || isDeferredCleanupPathLocked(tokens) {
		return "", nil, nil, fmt.Errorf("%w: missing tokens.txt in %q", ErrASRTokensMissing, path)
	}
	pinPaths := appendASRPinPath(nil, tokens)
	sizes := readASRCompleteSizes(path)
	args := []string{"--tokens=" + tokens, "--num-threads=2"}
	if m.ctcFlag != "" {
		for _, name := range []string{"model.int8.onnx", "model.onnx"} {
			file := filepath.Join(path, name)
			if weightFileMatches(sizes, file) && !isDeferredCleanupPathLocked(file) {
				return path, append(args, "--"+m.ctcFlag+"="+file), appendASRPinPath(pinPaths, file), nil
			}
		}
		return "", nil, nil, fmt.Errorf("%w: missing or incomplete CTC ONNX model in %q", ErrASRMissingModelFiles, path)
	}
	for _, role := range []string{"encoder", "decoder", "joiner"} {
		var candidates []string
		for _, entry := range entries {
			name := entry.Name()
			candidate := filepath.Join(path, name)
			if strings.HasSuffix(name, ".onnx") && (strings.HasPrefix(name, role+"-") || strings.HasPrefix(name, role+".")) &&
				weightFileMatches(sizes, candidate) && !isDeferredCleanupPathLocked(candidate) {
				candidates = append(candidates, name)
			}
		}
		if len(candidates) == 0 {
			return "", nil, nil, fmt.Errorf("%w: missing or incomplete %s ONNX model in %q", ErrASRMissingModelFiles, role, path)
		}
		chosen := candidates[0]
		if i := slices.IndexFunc(candidates, func(name string) bool { return strings.HasSuffix(name, ".int8.onnx") }); i >= 0 {
			chosen = candidates[i]
		}
		file := filepath.Join(path, chosen)
		args = append(args, "--"+role+"="+file)
		pinPaths = appendASRPinPath(pinPaths, file)
	}
	return path, args, pinPaths, nil
}

// appendASRPinPath appends path to paths unless the same canonical spelling is
// already present, so a duplicated selection is pinned once.
func appendASRPinPath(paths []string, path string) []string {
	clean := canonicalPath(path)
	if clean == "" {
		return paths
	}
	for _, existing := range paths {
		if existing == clean {
			return paths
		}
	}
	return append(paths, clean)
}

const (
	asrSampleRate     = 16_000
	asrBytesPerSample = 2
)

// Run captures audio from StreamURL and emits finalized local transcripts until
// EOF, a backend error, or context cancellation. Use one session per playback
// stream to keep the subtitle context scoped to that stream.
func (s *LiveASRSession) Run(ctx context.Context) error {
	if !s.running.CompareAndSwap(false, true) {
		return ErrASRAlreadyRunning
	}
	defer s.running.Store(false)

	if err := ctx.Err(); err != nil {
		return err
	}
	args, err := s.audioCaptureArgs()
	if err != nil {
		return err
	}
	backend, unpinBackend, err := s.acquireBackend()
	if err != nil {
		return err
	}
	defer unpinBackend()
	ffmpeg := strings.TrimSpace(s.config.FFmpegPath)
	if ffmpeg == "" {
		ffmpeg = "ffmpeg"
	}
	bin, err := lookPathOrStandardPaths(ffmpeg)
	if err != nil {
		return fmt.Errorf("%w: install FFmpeg or set FFmpegPath: %w", ErrASRBackendUnavailable, err)
	}
	dir, err := os.MkdirTemp("", "kankan-asr-")
	if err != nil {
		return fmt.Errorf("create ASR workspace: %w", err)
	}
	defer func() { _ = winproc.RetrySharingViolation(func() error { return os.RemoveAll(dir) }) }()

	trimmedURL := strings.TrimSpace(s.config.StreamURL)
	isLocal := IsLocalASRInput(s.config.StreamURL)
	isHTTP := isHTTPMediaInput(trimmedURL)
	if p := strings.TrimSpace(s.config.ProxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return fmt.Errorf("invalid ASR proxy: %w", pErr)
		}
		return errors.New("proxy routing is not supported for non-HTTP ASR streams")
	}
	origURL := trimmedURL
	origTrackIndex := max(0, s.config.AudioTrackIndex)
	origArgs := args
	captureURL := origURL
	audioTrackIndex := origTrackIndex
	usingResolved := false
	audioInputIsHLS := false
	if isHTTP {
		var resolution hlsAudioResolution
		if s.isFinite() {
			resolution = s.resolveFiniteHLSAudioCaptureStream(ctx, origURL)
		} else {
			resolution = s.resolveHLSAudioStreamDetailed(ctx, origURL, false)
		}
		audioInputIsHLS = resolution.isHLS
		if resolution.url != origURL {
			if resolvedArgs, rErr := s.audioCaptureArgsFor(resolution.url, resolution.track); rErr == nil {
				captureURL = resolution.url
				audioTrackIndex = resolution.track
				args = resolvedArgs
				usingResolved = true
			}
		}
	}
	useProxyUpstream := isHTTP && subtitleHTTPInputNeedsProxy(captureURL, s.config.Headers)
	legacyPacing := false
	disableAccurateSeek := false
	disableHLSSegmentRetry := false
	currentStartOffset := max(0, s.config.StartOffset)
	for {
		retry, canFallbackToMaster, deliveredBytes, err := s.runAudioCapture(ctx, bin, captureURL, audioTrackIndex, dir, args, backend, isHTTP, useProxyUpstream, legacyPacing, disableAccurateSeek, disableHLSSegmentRetry, audioInputIsHLS, usingResolved, currentStartOffset)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if retry == retryWithLegacyPacing && !legacyPacing {
			legacyPacing = true
			continue
		}
		if retry == retryWithoutHLSSegmentRetry && !disableHLSSegmentRetry {
			disableHLSSegmentRetry = true
			if fallbackArgs, rErr := s.audioCaptureArgsForOffsetWithSeekPolicy(captureURL, audioTrackIndex, currentStartOffset, !disableAccurateSeek, false); rErr == nil {
				args = fallbackArgs
			}
			continue
		}
		if retry == retryWithoutAccurateSeek && !disableAccurateSeek {
			disableAccurateSeek = true
			if fallbackArgs, rErr := s.audioCaptureArgsForOffsetWithSeek(captureURL, audioTrackIndex, currentStartOffset, false); rErr == nil {
				args = fallbackArgs
			}
			continue
		}
		if usingResolved && canFallbackToMaster {
			usingResolved = false
			disableAccurateSeek = false
			captureURL = origURL
			audioTrackIndex = origTrackIndex
			if s.isFinite() && deliveredBytes > 0 {
				currentStartOffset += pcmBytesDuration(deliveredBytes)
				if resumedArgs, rErr := s.audioCaptureArgsForOffsetWithSeekPolicy(captureURL, audioTrackIndex, currentStartOffset, true, !disableHLSSegmentRetry); rErr == nil {
					args = resumedArgs
				} else {
					args = origArgs
				}
			} else {
				args = origArgs
			}
			useProxyUpstream = isHTTP && subtitleHTTPInputNeedsProxy(captureURL, s.config.Headers)
			continue
		}
		if retry == retryThroughProxy && isHTTP && !useProxyUpstream {
			useProxyUpstream = true
			continue
		}
		return err
	}
}

type audioCaptureRetry uint8

const (
	noCaptureRetry audioCaptureRetry = iota
	retryThroughProxy
	retryWithLegacyPacing
	retryWithoutAccurateSeek
	// retryWithoutHLSSegmentRetry drops -seg_max_retry for FFmpeg builds that
	// predate the HLS demuxer option.
	retryWithoutHLSSegmentRetry
)

// runAudioCapture attempts capture once and reports whether a retry or
// master-playlist fallback is appropriate, along with how many PCM bytes were
// delivered to the recognizer during this attempt.
func (s *LiveASRSession) runAudioCapture(ctx context.Context, bin, streamURL string, audioTrackIndex int, dir string, args []string, backend localASR, isHTTP, useProxyUpstream, legacyPacing, disableAccurateSeek, disableHLSSegmentRetry, hlsInput, mediaPlaylistInput bool, startOffset time.Duration) (audioCaptureRetry, bool, int64, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	inputURL := streamURL
	if useProxyUpstream {
		localURL, stopProxy, sErr := source.StartSameOriginHTTPProxyWithOptions(runCtx, streamURL, source.SameOriginProxyOptions{
			UserAgent: s.config.UserAgent, Headers: s.config.Headers,
			ProxyURL: s.config.ProxyURL, DisableSystemProxy: s.config.DisableSystemProxy,
		})
		if sErr != nil {
			return noCaptureRetry, true, 0, fmt.Errorf("start same-origin ASR proxy: %w", sErr)
		}
		defer stopProxy()
		inputURL = localURL
		args = s.appendAudioCaptureInputForOffsetWithSeekPolicy([]string{"-nostdin", "-v", s.ffmpegLogLevel(isHTTP)}, inputURL, audioTrackIndex, startOffset, !disableAccurateSeek, !disableHLSSegmentRetry)
	}
	// Parsing the input playlist before FFmpeg starts enables two things: a
	// finite seek plan that starts FFmpeg on the enclosing segment and skips
	// the exact leading PCM in Go (immune to #EXT-X-DISCONTINUITY PTS resets),
	// and a segment-skip guard that ignores unmapped video renditions. A known
	// media-playlist input only needs the fetch when a seek is planned.
	usedSeekPlan := false
	var pcmSkip int64
	audioPlaylistIndex := -1
	if isHTTP && s.isFinite() && hlsInput && (startOffset > 0 || !mediaPlaylistInput) {
		if doc := s.fetchCapturePlaylistDocument(runCtx, inputURL, useProxyUpstream); doc != nil {
			if mediaPlaylist, ok := parseASRHLSMediaPlaylist(string(doc.body)); ok {
				if startOffset > 0 {
					if plan, ok := buildASRHLSSegmentSeekPlan(mediaPlaylist, startOffset, func(raw string) (string, bool) {
						return resolveHLSCandidateURI(doc.baseURL, raw)
					}); ok {
						if seekServer, sErr := startASRSeekPlaylistServer(plan.playlist); sErr == nil {
							defer seekServer.Close()
							var planArgs []string
							if useProxyUpstream {
								// The proxy injects the configured credentials upstream;
								// keep them off the FFmpeg command line as before.
								planArgs = s.appendAudioCaptureInputForOffsetWithSeekPolicy([]string{"-nostdin", "-v", s.ffmpegLogLevel(isHTTP)}, seekServer.url, audioTrackIndex, 0, true, !disableHLSSegmentRetry)
							} else {
								var planErr error
								planArgs, planErr = s.audioCaptureArgsForOffsetWithSeekPolicy(seekServer.url, audioTrackIndex, 0, true, !disableHLSSegmentRetry)
								if planErr != nil {
									planArgs = nil
								}
							}
							if planArgs != nil {
								args = planArgs
								pcmSkip = plan.skipBytes
								usedSeekPlan = true
							}
						}
					}
				}
			} else if idx, ok := hlsMasterAudioPlaylistIndex(string(doc.body), audioTrackIndex); ok {
				audioPlaylistIndex = idx
			}
		}
	}
	readrate := -1
	if s.isFinite() && sanitizeASRPlaybackRate(s.config.PlaybackRate) != 1 {
		// The pacing flag follows any user-agent and header arguments.
		for i, arg := range slices.Backward(args) {
			if arg == "-readrate" {
				readrate = i
				break
			}
		}
	}
	if legacyPacing && readrate >= 0 {
		args = slices.Replace(slices.Clone(args), readrate, readrate+2, "-re")
	}
	ffmpegCtx, cancelFFmpeg := context.WithCancel(runCtx)
	defer cancelFFmpeg()
	cmd := exec.CommandContext(ffmpegCtx, bin, args...)
	configureSubprocess(cmd)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), streamURL, s.config.ProxyURL, isHTTP, s.config.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return noCaptureRetry, false, 0, fmt.Errorf("invalid ASR proxy: %w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env
	var upstreamSkipped atomic.Bool
	var upstreamErrMu sync.Mutex
	var upstreamErrLine string
	var upstreamWarnLine string
	var onStderrLine func(string)
	if isHTTP && s.isFinite() {
		onStderrLine = func(line string) {
			if ffmpegStderrSegmentSkipped(line) {
				if !ffmpegSkipIsFatal(line, audioPlaylistIndex) {
					// An unmapped video/alternate rendition skipped a segment;
					// the selected audio playlist is unaffected, so the capture
					// must keep running instead of being torn down.
					return
				}
				upstreamErrMu.Lock()
				if upstreamErrLine == "" {
					upstreamErrLine = strings.TrimSpace(line)
				}
				upstreamErrMu.Unlock()
				if upstreamSkipped.CompareAndSwap(false, true) {
					// Terminate FFmpeg immediately before it moves on to later
					// segments, while keeping decodeAudio's context alive so it
					// cleanly drains and transcribes all PCM already written.
					cancelFFmpeg()
				}
				return
			}
			if ffmpegStderrTransientHTTPError(line) {
				// A 5xx/429 that FFmpeg retried successfully is only a warning:
				// keep it for diagnostics but never fail a completed capture on
				// its own.
				upstreamErrMu.Lock()
				if upstreamWarnLine == "" {
					upstreamWarnLine = strings.TrimSpace(line)
				}
				upstreamErrMu.Unlock()
				return
			}
			if ffmpegStderrHasUpstreamError(line) {
				upstreamErrMu.Lock()
				if upstreamErrLine == "" {
					upstreamErrLine = strings.TrimSpace(line)
				}
				upstreamErrMu.Unlock()
			}
		}
	}
	stderrTail, stderrPipe, err := newStderrTailWithLineHook(cmd, onStderrLine)
	if err != nil {
		return noCaptureRetry, false, 0, fmt.Errorf("start FFmpeg audio capture: %w", err)
	}
	capturePipe, err := startCapturedStdout(cmd)
	stderrPipe.started()
	if err != nil {
		stderrPipe.finish()
		return noCaptureRetry, false, 0, fmt.Errorf("start FFmpeg audio capture: %w", err)
	}
	defer stderrPipe.finish()
	stopClosingAudio := context.AfterFunc(runCtx, func() { _ = capturePipe.Close() })
	defer stopClosingAudio()
	capture := &audioCaptureReader{ReadCloser: capturePipe}
	capture.lastData.Store(time.Now().UnixNano())
	var stalled atomic.Bool
	if isHTTP && !s.isFinite() {
		stopWatchdog := watchCaptureStall(runCtx, capture, asrCaptureStallTimeout, func() {
			// Killing FFmpeg and closing the pipe unblocks the read loop even
			// when the upstream socket is hung and never errors on its own.
			stalled.Store(true)
			cancel()
		})
		defer stopWatchdog()
	}
	decodeErr := s.decodeAudio(runCtx, cancel, capture, dir, backend, startOffset, pcmSkip)
	if decodeErr != nil {
		cancel()
	}
	// The helper is reaped concurrently; finish returns as soon as it exited and
	// its leftover process group was terminated (see capturedStdout), so a
	// descendant holding stdout cannot stall capture until the context expires.
	waitErr := capturePipe.finish()
	stderrPipe.finish() // flush what FFmpeg wrote before it exited
	if ctx.Err() != nil {
		return noCaptureRetry, false, capture.delivered, ctx.Err()
	}
	if stalled.Load() {
		// Retry through the proxy path only if the stream never produced audio,
		// matching the exit-before-PCM rule below.
		retry := noCaptureRetry
		if capture.delivered == 0 {
			retry = retryThroughProxy
		}
		return retry, true, capture.delivered, withFFmpegStderr(
			fmt.Errorf("%w: no PCM data for %s", ErrASRCaptureStalled, asrCaptureStallTimeout),
			stderrTail, streamURL, s.config.Headers)
	}
	if decodeErr != nil {
		return noCaptureRetry, false, capture.delivered, decodeErr
	}
	upstreamErrMu.Lock()
	recordedUpstreamErr := upstreamErrLine
	recordedUpstreamWarn := upstreamWarnLine
	upstreamErrMu.Unlock()
	if upstreamSkipped.Load() {
		retry := noCaptureRetry
		if capture.delivered == 0 {
			retry = retryThroughProxy
		}
		return retry, true, capture.delivered, withFFmpegStderrDetail(
			errors.New("FFmpeg audio capture skipped a failed media segment"), recordedUpstreamErr, stderrTail, streamURL, s.config.Headers)
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		retry := noCaptureRetry
		if capture.delivered == 0 && errors.As(waitErr, &exitErr) {
			retry = retryThroughProxy
			// Older FFmpeg builds only support -re. HLS segment retry is also a
			// newer demuxer option. Retrying before PCM avoids feeding any of
			// the same audio to the recognizer twice.
			if readrate >= 0 && !legacyPacing && ffmpegReadrateUnsupported(stderrTail.String()) {
				retry = retryWithLegacyPacing
			} else if !disableHLSSegmentRetry && slices.Contains(args, "-seg_max_retry") && ffmpegSegMaxRetryUnsupported(stderrTail.String()) {
				retry = retryWithoutHLSSegmentRetry
			}
		}
		return retry, true, capture.delivered, withFFmpegStderr(
			fmt.Errorf("FFmpeg audio capture: %w", waitErr), stderrTail, streamURL, s.config.Headers)
	}
	if capture.delivered == 0 {
		if !usedSeekPlan && !disableAccurateSeek && startOffset > 0 {
			// Discontinuous HLS segments (e.g. #EXT-X-DISCONTINUITY PTS resets)
			// can produce 0 bytes under -copyts -start_at_zero + output -ss;
			// retry once with plain input-side -ss.
			return retryWithoutAccurateSeek, false, 0, nil
		}
		if isHTTP && s.isFinite() && (recordedUpstreamErr != "" || recordedUpstreamWarn != "" ||
			ffmpegStderrHasUpstreamError(stderrTail.String())) {
			// A capture that ended before delivering any audio after an upstream
			// warning is a failed capture, even if FFmpeg exited 0.
			preferred := recordedUpstreamErr
			if preferred == "" {
				preferred = recordedUpstreamWarn
			}
			return noCaptureRetry, true, 0, withFFmpegStderrDetail(
				errors.New("FFmpeg audio capture ended after upstream error"), preferred, stderrTail, streamURL, s.config.Headers)
		}
		return noCaptureRetry, true, 0, nil
	}
	// Live streams exiting cleanly before ctx cancellation should still try
	// the original master URL once (e.g., a pre-resolved child playlist failed
	// to refresh with HTTP 401/404 and FFmpeg exited 0 without error output).
	if !s.isFinite() {
		return noCaptureRetry, true, capture.delivered, nil
	}
	// Finite HTTP captures can exit 0 after a truncated or failed mid-stream
	// segment fetch; fatal upstream stderr errors mean a failed capture rather
	// than clean EOF so Run falls back to master or returns an error. Recovered
	// transient HTTP status warnings do not fail a completed capture.
	if isHTTP && (recordedUpstreamErr != "" || ffmpegStderrHasUpstreamError(stderrTail.String())) {
		return noCaptureRetry, true, capture.delivered, withFFmpegStderrDetail(
			errors.New("FFmpeg audio capture ended after upstream error"), recordedUpstreamErr, stderrTail, streamURL, s.config.Headers)
	}
	return noCaptureRetry, false, capture.delivered, nil
}

func (s *LiveASRSession) ffmpegLogLevel(isHTTP bool) string {
	// Finite HTTP HLS inputs need warning-level stderr so FFmpeg surfaces
	// AV_LOG_WARNING segment-skip messages (e.g. isolated 404/401 segment
	// failures) that -v error suppresses while exiting 0.
	if isHTTP && s.isFinite() {
		return "warning"
	}
	return "error"
}

func ffmpegStderrSegmentSkipped(line string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(line)), "failed too many times, skipping")
}

// ffmpegSkipPlaylistIndex extracts the playlist index from FFmpeg's
// "Segment N of playlist I failed too many times, skipping" warning.
func ffmpegSkipPlaylistIndex(line string) (int, bool) {
	lower := strings.ToLower(strings.TrimSpace(line))
	const marker = " of playlist "
	at := strings.Index(lower, marker)
	if at < 0 {
		return 0, false
	}
	rest := lower[at+len(marker):]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 || !strings.HasPrefix(rest[end:], " ") {
		return 0, false
	}
	idx, err := strconv.Atoi(rest[:end])
	if err != nil {
		return 0, false
	}
	return idx, true
}

// ffmpegSkipIsFatal reports whether a segment-skip warning must fail the
// capture. When the input is a master and FFmpeg's playlist index for the
// selected audio stream is known, a skip on any other playlist belongs to an
// unmapped video or alternate-audio rendition whose failure the selected audio
// survives. Media-playlist inputs (index unknown) stay fatal.
func ffmpegSkipIsFatal(line string, audioPlaylistIndex int) bool {
	idx, ok := ffmpegSkipPlaylistIndex(line)
	return !ok || audioPlaylistIndex < 0 || idx == audioPlaylistIndex
}

func pcmBytesDuration(pcmBytes int64) time.Duration {
	if pcmBytes <= 0 {
		return 0
	}
	samples := pcmBytes / asrBytesPerSample
	secs := samples / asrSampleRate
	rem := samples % asrSampleRate
	return time.Duration(secs)*time.Second + time.Duration(rem)*time.Second/asrSampleRate
}

// ffmpegStderrTransientHTTPError reports an HTTP status warning that FFmpeg can
// recover from by retrying the same request. A capture that FFmpeg completed
// after one of these must not be treated as failed.
func ffmpegStderrTransientHTTPError(line string) bool {
	line = strings.ToLower(strings.TrimSpace(line))
	if line == "" {
		return false
	}
	for _, marker := range []string{
		"http error 4", "http error 5",
		"server returned 4", "server returned 5",
	} {
		if strings.Contains(line, marker) {
			return true
		}
	}
	return false
}

// ffmpegStderrHasUpstreamError reports fatal upstream/transport diagnostics: a
// truncated body, a failed playlist load, or a broken connection. Plain HTTP
// status warnings and per-segment open failures are excluded because FFmpeg
// retries those and reports a definitive "failed too many times, skipping"
// line when the retry budget is exhausted.
func ffmpegStderrHasUpstreamError(stderr string) bool {
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if line == "" {
			continue
		}
		if strings.Contains(line, "stream ends prematurely") ||
			strings.Contains(line, "failed to reload playlist") ||
			strings.Contains(line, "error when loading") ||
			strings.Contains(line, "error reading http response") ||
			strings.Contains(line, "connection reset") ||
			strings.Contains(line, "connection refused") ||
			strings.Contains(line, "broken pipe") ||
			strings.Contains(line, "i/o error") ||
			strings.Contains(line, "input/output error") ||
			strings.Contains(line, "timed out") {
			return true
		}
		if strings.Contains(line, "end of file") &&
			(strings.Contains(line, "[http ") ||
				strings.Contains(line, "[https ") ||
				strings.Contains(line, "[hls ") ||
				strings.Contains(line, "[tls ") ||
				strings.Contains(line, "[tcp ")) {
			return true
		}
	}
	return false
}

func ffmpegReadrateUnsupported(stderr string) bool {
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(line, "unrecognized option 'readrate'") ||
			strings.HasPrefix(line, "option readrate not found") ||
			strings.HasPrefix(line, "option 'readrate' not found") ||
			(strings.HasPrefix(line, "failed to set value ") && strings.HasSuffix(line, " for option 'readrate': option not found")) {
			return true
		}
	}
	return false
}

// ffmpegSegMaxRetryUnsupported reports an FFmpeg build without the HLS
// demuxer's -seg_max_retry option, so capture can retry without it.
func ffmpegSegMaxRetryUnsupported(stderr string) bool {
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(line, "unrecognized option 'seg_max_retry'") ||
			strings.HasPrefix(line, "option seg_max_retry not found") ||
			strings.HasPrefix(line, "option 'seg_max_retry' not found") ||
			(strings.HasPrefix(line, "failed to set value ") && strings.HasSuffix(line, " for option 'seg_max_retry': option not found")) {
			return true
		}
	}
	return false
}

const (
	// asrMaxConsecutiveChunkFailures is how many audio chunks in a row may fail
	// before the live session gives up.
	asrMaxConsecutiveChunkFailures = 4
	// asrCaptureRWTimeoutMicros is FFmpeg's -rw_timeout (15 s, in microseconds).
	asrCaptureRWTimeoutMicros = "15000000"
	// asrFFmpegStderrTail is how much FFmpeg diagnostics output is kept.
	asrFFmpegStderrTail = 4 << 10
)

// asrCaptureStallTimeout is how long a live HTTP capture may deliver no PCM
// bytes before the watchdog kills FFmpeg. A variable so tests can shorten it.
var asrCaptureStallTimeout = 25 * time.Second

// ErrASRCaptureStalled reports that a live HTTP audio capture stopped
// delivering data and was terminated by the stall watchdog.
var ErrASRCaptureStalled = errors.New("FFmpeg audio capture stalled")

type audioCaptureReader struct {
	io.ReadCloser
	receivedAudio bool
	bytesRead     int64
	// delivered counts PCM bytes handed to the recognizer. It excludes any
	// finite-seek leading samples discarded by decodeAudio, so resume offsets
	// and "no audio was produced" retry decisions reflect transcribed audio.
	delivered int64

	// readStart is the UnixNano start of the Read in flight (0 when idle) and
	// lastData the UnixNano of the last Read that returned bytes. The watchdog
	// only counts time spent blocked inside Read, so a slow recognizer that
	// keeps the decode loop from reading never looks like a stalled stream.
	readStart atomic.Int64
	lastData  atomic.Int64
}

func (r *audioCaptureReader) Read(p []byte) (int, error) {
	r.readStart.Store(time.Now().UnixNano())
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.receivedAudio = true
		r.bytesRead += int64(n)
		r.lastData.Store(time.Now().UnixNano())
	}
	r.readStart.Store(0)
	return n, err
}

// stalledFor returns how long the Read in flight has gone without data, or
// zero when no Read is blocked.
func (r *audioCaptureReader) stalledFor(now time.Time) time.Duration {
	start := r.readStart.Load()
	if start == 0 {
		return 0
	}
	return now.Sub(time.Unix(0, max(start, r.lastData.Load())))
}

// watchCaptureStall calls onStall once when the capture has been blocked in
// Read without PCM data for timeout. The returned stop function ends the
// watchdog.
func watchCaptureStall(ctx context.Context, capture *audioCaptureReader, timeout time.Duration, onStall func()) (stop func()) {
	watchCtx, cancel := context.WithCancel(ctx)
	go func() {
		interval := min(max(timeout/5, 5*time.Millisecond), time.Second)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-watchCtx.Done():
				return
			case now := <-ticker.C:
				if capture.stalledFor(now) >= timeout {
					onStall()
					return
				}
			}
		}
	}()
	return cancel
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if n == 0 || t.limit <= 0 {
		return n, nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.buf == nil {
		t.buf = make([]byte, 0, t.limit)
	}
	if n >= t.limit {
		t.buf = append(t.buf[:0], p[n-t.limit:]...)
		return n, nil
	}
	if extra := len(t.buf) + n - t.limit; extra > 0 {
		t.buf = t.buf[:copy(t.buf, t.buf[extra:])]
	}
	t.buf = append(t.buf, p...)
	return n, nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// stderrTailPipe feeds a helper's stderr into a tailBuffer through an owned
// pipe. Assigning a plain io.Writer to cmd.Stderr would make Wait block on a
// copy goroutine for as long as any descendant keeps the pipe open, which is
// exactly the hang capturedStdout exists to avoid.
type stderrTailPipe struct {
	read, write *os.File
	done        chan struct{}
	once        sync.Once
}

// newStderrTail points cmd.Stderr at a fresh pipe. The caller must call
// started() after cmd starts (or fails to) and finish() when done.
func newStderrTail(cmd *exec.Cmd) (*tailBuffer, *stderrTailPipe, error) {
	return newStderrTailWithLineHook(cmd, nil)
}

func newStderrTailWithLineHook(cmd *exec.Cmd, onLine func(string)) (*tailBuffer, *stderrTailPipe, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	tail := &tailBuffer{limit: asrFFmpegStderrTail}
	p := &stderrTailPipe{read: pr, write: pw, done: make(chan struct{})}
	cmd.Stderr = pw
	go func() {
		defer close(p.done)
		if onLine == nil {
			_, _ = io.Copy(tail, pr)
			return
		}
		w := &stderrLineWatcher{dst: tail, onLine: onLine}
		_, _ = io.Copy(w, pr)
		w.flush()
	}()
	return tail, p, nil
}

type stderrLineWatcher struct {
	dst    io.Writer
	onLine func(string)
	buf    []byte
}

func (w *stderrLineWatcher) Write(p []byte) (int, error) {
	n, err := w.dst.Write(p)
	for _, b := range p[:n] {
		if b == '\n' || b == '\r' {
			w.flush()
			continue
		}
		if len(w.buf) < asrFFmpegStderrTail {
			w.buf = append(w.buf, b)
		}
	}
	return n, err
}

func (w *stderrLineWatcher) flush() {
	if len(w.buf) == 0 {
		return
	}
	line := string(w.buf)
	w.buf = w.buf[:0]
	w.onLine(line)
}

// started closes the parent's copy of the write end so the reader sees EOF
// once the helper and its descendants exit.
func (p *stderrTailPipe) started() { _ = p.write.Close() }

// finish stops collecting. It gives the reader a short grace period to drain
// bytes already written, then closes the pipe so a descendant that inherited
// stderr cannot keep the goroutine alive.
func (p *stderrTailPipe) finish() {
	p.once.Do(func() {
		select {
		case <-p.done:
		case <-time.After(200 * time.Millisecond):
		}
		_ = p.read.Close()
		<-p.done
	})
}

// Keep bracketed IPv6 literals in the match so their paths are redacted too.
var ffmpegURLRe = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*(?::/{2}|%3[aA]%2[fF]%2[fF])(?:[^\s'"<>()\[\]]|\[[^\s'"<>()\[\]]+\])+`)

// ffmpegFailureDetail condenses captured FFmpeg stderr into one line, retaining
// only the scheme and host of URLs and redacting request header values.
func ffmpegFailureDetail(stderr, streamURL string, headers map[string]string) string {
	text := strings.ToValidUTF8(stderr, "")
	streamURL = strings.TrimSpace(streamURL)
	// Match configured paths and URLs with stderr delimiters literally before
	// the URL matcher can rewrite only part of the input.
	if streamURL != "" && strings.Contains(text, streamURL) && ffmpegURLRe.FindString(streamURL) != streamURL {
		text = strings.ReplaceAll(text, streamURL, "[stream]")
	}
	text = ffmpegURLRe.ReplaceAllStringFunc(text, func(raw string) string {
		if raw == streamURL {
			return "[stream]"
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return "[URL]"
		}
		return u.Scheme + "://" + u.Host
	})
	for _, value := range headers {
		if value = strings.TrimSpace(value); len(value) >= 4 {
			text = strings.ReplaceAll(text, value, "[redacted]")
		}
	}
	return oneLine(text)
}

// withFFmpegStderr appends the captured stderr tail to err for diagnostics.
func withFFmpegStderr(err error, tail *tailBuffer, streamURL string, headers map[string]string) error {
	return withFFmpegStderrDetail(err, "", tail, streamURL, headers)
}

func withFFmpegStderrDetail(err error, preferred string, tail *tailBuffer, streamURL string, headers map[string]string) error {
	if err == nil {
		return nil
	}
	raw := preferred
	if raw == "" && tail != nil {
		raw = tail.String()
	}
	if detail := ffmpegFailureDetail(raw, streamURL, headers); detail != "" {
		return fmt.Errorf("%w: %s", err, detail)
	}
	return err
}

func (s *LiveASRSession) audioCaptureArgs() ([]string, error) {
	return s.audioCaptureArgsFor(s.config.StreamURL, s.config.AudioTrackIndex)
}

func (s *LiveASRSession) audioCaptureArgsFor(streamURL string, audioTrackIndex int) ([]string, error) {
	return s.audioCaptureArgsForOffset(streamURL, audioTrackIndex, s.config.StartOffset)
}

func (s *LiveASRSession) audioCaptureArgsForOffset(streamURL string, audioTrackIndex int, startOffset time.Duration) ([]string, error) {
	return s.audioCaptureArgsForOffsetWithSeek(streamURL, audioTrackIndex, startOffset, true)
}

func (s *LiveASRSession) audioCaptureArgsForOffsetWithSeek(streamURL string, audioTrackIndex int, startOffset time.Duration, accurateSeek bool) ([]string, error) {
	return s.audioCaptureArgsForOffsetWithSeekPolicy(streamURL, audioTrackIndex, startOffset, accurateSeek, true)
}

// audioCaptureArgsForOffsetWithSeekPolicy is audioCaptureArgsForOffsetWithSeek
// with control over the HLS demuxer segment retry option, which older FFmpeg
// builds reject.
func (s *LiveASRSession) audioCaptureArgsForOffsetWithSeekPolicy(streamURL string, audioTrackIndex int, startOffset time.Duration, accurateSeek, hlsSegmentRetry bool) ([]string, error) {
	config := s.config
	input, err := validatedFFmpegMediaInput(streamURL)
	if err != nil {
		return nil, fmt.Errorf("invalid ASR media input: %w", err)
	}
	isHTTP := isHTTPMediaInput(streamURL)
	args := []string{"-nostdin", "-v", s.ffmpegLogLevel(isHTTP)}
	if isHTTP {
		opts := source.SameOriginProxyOptions{UserAgent: config.UserAgent, Headers: config.Headers}
		if err := opts.ValidateHeaders(); err != nil {
			return nil, err
		}
		if config.UserAgent != "" {
			args = append(args, "-user_agent", config.UserAgent)
		}
		var headers strings.Builder
		writeSubtitleFFmpegHeaderBlock(&headers, config.Headers, config.UserAgent)
		if headers.Len() > 0 {
			args = append(args, "-headers", headers.String())
		}
	}
	return s.appendAudioCaptureInputForOffsetWithSeekPolicy(args, input, audioTrackIndex, startOffset, accurateSeek, hlsSegmentRetry), nil
}

func (s *LiveASRSession) appendAudioCaptureInput(args []string, input string) []string {
	return s.appendAudioCaptureInputForOffset(args, input, s.config.AudioTrackIndex, s.config.StartOffset)
}

func (s *LiveASRSession) appendAudioCaptureInputFor(args []string, input string, audioTrackIndex int) []string {
	return s.appendAudioCaptureInputForOffset(args, input, audioTrackIndex, s.config.StartOffset)
}

func (s *LiveASRSession) appendAudioCaptureInputForOffset(args []string, input string, audioTrackIndex int, startOffset time.Duration) []string {
	return s.appendAudioCaptureInputForOffsetWithSeek(args, input, audioTrackIndex, startOffset, true)
}

func (s *LiveASRSession) appendAudioCaptureInputForOffsetWithSeek(args []string, input string, audioTrackIndex int, startOffset time.Duration, accurateSeek bool) []string {
	return s.appendAudioCaptureInputForOffsetWithSeekPolicy(args, input, audioTrackIndex, startOffset, accurateSeek, true)
}

func (s *LiveASRSession) appendAudioCaptureInputForOffsetWithSeekPolicy(args []string, input string, audioTrackIndex int, startOffset time.Duration, accurateSeek, hlsSegmentRetry bool) []string {
	tail := make([]string, 0, len(args)+28)
	if startOffset > 0 && accurateSeek {
		// Normalize input timestamps to zero and pair fast input-side -ss with
		// exact output-side -ss. On audio-only MPEG-TS HLS playlists, input-side
		// -ss alone lands on the enclosing segment boundary (~1s early), which
		// would shift handoff offsets by ~1s when resuming onto the master.
		tail = append(tail, "-copyts", "-start_at_zero")
	}
	if s.isFinite() {
		// Pace a finite input at the player's speed so captions keep matching
		// the audio after a 0.5x/2x rate change. -re is exactly -readrate 1;
		// keeping it for normal speed preserves the historical argument shape.
		rate := sanitizeASRPlaybackRate(s.config.PlaybackRate)
		if rate == 1 {
			tail = append(tail, "-re")
		} else {
			tail = append(tail, "-readrate", strconv.FormatFloat(rate, 'f', -1, 64))
		}
	}
	var ssArg string
	if startOffset > 0 {
		ssArg = fmt.Sprintf("%.3f", startOffset.Seconds())
		tail = append(tail, "-ss", ssArg)
	}
	if isHTTPMediaInput(input) {
		if s.isFinite() {
			// Seekable finite HTTP(S) VOD/catchup inputs omit -reconnect_streamed
			// so byte-range reconnects resume at the current offset instead of
			// restarting from byte 0.
			tail = append(tail, "-reconnect", "1",
				"-reconnect_on_network_error", "1",
				"-reconnect_on_http_error", "5xx",
				"-reconnect_delay_max", "5",
				"-rw_timeout", asrCaptureRWTimeoutMicros)
			// Retry a transiently failing HLS segment (e.g. one HTTP 503) before
			// FFmpeg skips it, which would silently drop audio from the capture.
			if hlsSegmentRetry && isLikelyHLSPlaylistURLString(input) {
				tail = append(tail, "-seg_max_retry", strconv.Itoa(asrHLSSegmentMaxRetry))
			}
		} else {
			// A live HTTP(S) feed drops sockets routinely. Let FFmpeg reconnect
			// and bound a hung read instead of blocking the session forever.
			tail = append(tail, "-reconnect", "1",
				"-reconnect_streamed", "1",
				"-reconnect_on_network_error", "1",
				"-reconnect_on_http_error", "5xx",
				"-reconnect_delay_max", "5",
				"-rw_timeout", asrCaptureRWTimeoutMicros)
		}
	}
	audioMap := fmt.Sprintf("0:a:%d", max(0, audioTrackIndex))
	tail = append(tail, "-i", input)
	if ssArg != "" && accurateSeek {
		tail = append(tail, "-ss", ssArg)
	}
	tail = append(tail, "-map", audioMap, "-vn", "-sn", "-dn",
		"-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	// The demuxer guard is inserted directly before -i: it applies to the input
	// that follows and cannot reach the pipe:1 output arguments.
	return append(args, ffmpegInputOptionsAfterPacing(ffmpegInputOptionsFor(input), tail)...)
}

const (
	// asrHLSMaxPlaylistBytes caps the master playlist body read by the HLS audio pre-resolver.
	asrHLSMaxPlaylistBytes = 1 << 20
	// asrHLSHeaderSniffBytes is the leading prefix inspected for #EXTM3U before
	// reading the remainder of an HLS playlist response.
	asrHLSHeaderSniffBytes = 64
	// asrHLSSegmentMaxRetry retries a transiently failing HLS segment before
	// FFmpeg skips it. Without it a single HTTP 503 silently removes that
	// segment's audio from an otherwise healthy finite capture.
	asrHLSSegmentMaxRetry = 3
)

func isLikelyHLSPlaylistURLString(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && isLikelyHLSPlaylistURL(u)
}

// asrHLSResolveTimeout bounds the HLS master playlist pre-resolution fetch.
// A variable so tests can shorten it.
var asrHLSResolveTimeout = 3 * time.Second

func isLikelyHLSPlaylistURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	switch strings.ToLower(path.Ext(u.Path)) {
	case ".m3u8", ".m3u":
		return true
	case ".mp4", ".m4s", ".m4a", ".m4v", ".ts", ".mkv", ".flv", ".webm", ".mov", ".avi", ".mp3", ".aac", ".ogg", ".wav", ".flac":
		return false
	default:
		return false
	}
}

func isHLSBinaryContentType(contentType string) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if semi := strings.IndexByte(ct, ';'); semi >= 0 {
		ct = strings.TrimSpace(ct[:semi])
	}
	return strings.HasPrefix(ct, "video/") ||
		strings.HasPrefix(ct, "audio/") ||
		ct == "application/octet-stream"
}

func hasHLSPlaylistHeader(prefix []byte) bool {
	s := strings.TrimPrefix(string(prefix), "\xef\xbb\xbf")
	s = strings.TrimLeft(s, " \t\r\n")
	if !strings.HasPrefix(s, "#EXTM3U") {
		return false
	}
	if len(s) == len("#EXTM3U") {
		return true
	}
	switch s[len("#EXTM3U")] {
	case '\r', '\n', ' ', '\t':
		return true
	default:
		return false
	}
}

// hlsAudioResolution reports which URL and audio stream LiveASRSession should
// capture after pre-resolving an HTTP(S) HLS input.
type hlsAudioResolution struct {
	url   string
	track int
	// isHLS reports that the input was confirmed to be an HLS playlist
	// document, so the capture can parse it for seek and segment decisions.
	isHLS bool
}

// resolveHLSAudioStream performs a bounded, fail-open pre-resolution of an
// HTTP(S) HLS master playlist so LiveASRSession fetches a demuxed audio-only
// rendition or the lowest-bitrate muxed variant instead of downloading a 4K
// video stream just to extract 16 kHz mono PCM.
//
// Any failure, timeout, non-master playlist, cross-origin credential mismatch,
// or SSRF restriction falls back cleanly to rawURL and the original track index.
func (s *LiveASRSession) resolveHLSAudioStream(ctx context.Context, rawURL string) (string, int) {
	res := s.resolveHLSAudioStreamDetailed(ctx, rawURL, false)
	return res.url, res.track
}

// resolveFiniteHLSAudioCaptureStream is resolveHLSAudioStream for finite ASR
// captures, where the recognizer never needs a video stream. In addition to the
// strict single-rendition rewrite it selects the requested external audio
// rendition directly when every variant takes its audio from one shared
// AUDIO group of distinct URI renditions. FFmpeg numbers those renditions in
// master order (verified on FFmpeg 9.1), so 0:a:<index> still names the same
// language while the capture never opens a video playlist, whose segment
// failures would otherwise abort an otherwise healthy audio capture.
func (s *LiveASRSession) resolveFiniteHLSAudioCaptureStream(ctx context.Context, rawURL string) hlsAudioResolution {
	return s.resolveHLSAudioStreamDetailed(ctx, rawURL, true)
}

func (s *LiveASRSession) resolveHLSAudioStreamDetailed(ctx context.Context, rawURL string, includeTrackRenditions bool) hlsAudioResolution {
	fallbackTrack := max(0, s.config.AudioTrackIndex)
	res := hlsAudioResolution{url: rawURL, track: fallbackTrack}
	if !isHTTPMediaInput(rawURL) || strings.ContainsRune(rawURL, '\\') {
		return res
	}
	endpoint, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || source.NormalizeMediaHost(endpoint.Hostname()) == "" ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil {
		return res
	}
	if !isLikelyHLSPlaylistURL(endpoint) {
		return res
	}
	opts := source.SameOriginProxyOptions{UserAgent: s.config.UserAgent, Headers: s.config.Headers}
	if err := opts.ValidateHeaders(); err != nil {
		return res
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return res
	}
	doc, ok := s.fetchHLSPlaylistDocument(ctx, endpoint)
	if !ok {
		return res
	}
	res.isHLS = true
	resolvedStr, resolvedTrack, ok := selectHLSAudioPlaylistURI(string(doc.body), doc.baseURL, fallbackTrack)
	if !ok && includeTrackRenditions {
		resolvedStr, ok = selectSharedGroupHLSAudioRenditionURI(string(doc.body), doc.baseURL, fallbackTrack)
		resolvedTrack = 0
	}
	if !ok || resolvedStr == "" {
		return res
	}
	resolvedStr, ok = s.validateHLSAudioCandidate(rawURL, endpoint, doc.baseURL, resolvedStr)
	if !ok {
		return res
	}
	res.url = resolvedStr
	res.track = resolvedTrack
	return res
}

// validateHLSAudioCandidate applies the origin and credential boundaries a
// pre-resolved playlist URI must respect before FFmpeg is pointed at it.
func (s *LiveASRSession) validateHLSAudioCandidate(rawURL string, endpoint, baseURL *url.URL, uri string) (string, bool) {
	resolvedStr, ok := resolveHLSCandidateURI(baseURL, uri)
	if !ok {
		return "", false
	}
	resolvedParsed, err := url.Parse(resolvedStr)
	if err != nil || source.NormalizeMediaHost(resolvedParsed.Hostname()) == "" ||
		(resolvedParsed.Scheme != "http" && resolvedParsed.Scheme != "https") || resolvedParsed.User != nil {
		return "", false
	}
	// Never let a public master playlist steer FFmpeg onto a restricted host.
	if !isRestrictedSubtitleHost(endpoint.Hostname()) && isRestrictedSubtitleHost(resolvedParsed.Hostname()) {
		return "", false
	}
	// Never send origin-scoped/credential headers to a different origin.
	if source.HasCredentialHeaders(s.config.Headers) &&
		source.CanonicalOrigin(resolvedStr) != source.CanonicalOrigin(rawURL) {
		return "", false
	}
	if _, err := validatedFFmpegMediaInput(resolvedStr); err != nil {
		return "", false
	}
	return resolvedStr, true
}

// hlsPlaylistDocument is a bounded playlist body and the URL its relative
// references resolve against.
type hlsPlaylistDocument struct {
	body    []byte
	baseURL *url.URL
}

// fetchHLSPlaylistDocument performs the bounded, credential-scoped playlist
// fetch used by the HLS pre-resolver and the finite seek planner. Every
// failure is reported as ok=false so callers fail open.
func (s *LiveASRSession) fetchHLSPlaylistDocument(ctx context.Context, endpoint *url.URL) (*hlsPlaylistDocument, bool) {
	resolveCtx, cancel := context.WithTimeout(ctx, asrHLSResolveTimeout)
	defer cancel()

	proxyCfg := source.ProxyConfig{
		UseSystemProxy: !s.config.DisableSystemProxy,
	}
	if p := strings.TrimSpace(s.config.ProxyURL); p != "" {
		proxyCfg.UseCustomProxy = true
		proxyCfg.CustomProxyAddr = p
	}
	baseClient, err := source.NewHTTPClient(asrHLSResolveTimeout, proxyCfg)
	if err != nil {
		return nil, false
	}
	doClient, cleanup := subtitleURLClient(baseClient, endpoint)
	defer cleanup()

	req, err := http.NewRequestWithContext(resolveCtx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, false
	}
	nominated := subtitleConnectionHeaders(s.config.Headers)
	for key, value := range s.config.Headers {
		_, hopByHop := nominated[strings.ToLower(key)]
		if !hopByHop && subtitleURLHeaderAllowed(key, value) {
			req.Header.Set(key, value)
		}
	}
	if ua := strings.TrimSpace(s.config.UserAgent); ua != "" {
		req.Header.Set("User-Agent", ua)
	}

	resp, err := doClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, false
	}
	data, ok := readASRPlaylistBody(resp)
	if !ok {
		return nil, false
	}
	baseURL := endpoint
	if resp.Request != nil && resp.Request.URL != nil {
		baseURL = resp.Request.URL
	}
	return &hlsPlaylistDocument{body: data, baseURL: baseURL}, true
}

// readASRPlaylistBody sniffs and reads at most asrHLSMaxPlaylistBytes of a
// playlist response. A binary content type or body size is rejected before the
// rest of the body is drained.
func readASRPlaylistBody(resp *http.Response) ([]byte, bool) {
	if isHLSBinaryContentType(resp.Header.Get("Content-Type")) || resp.ContentLength > asrHLSMaxPlaylistBytes {
		return nil, false
	}
	var prefix [asrHLSHeaderSniffBytes]byte
	n, err := io.ReadFull(resp.Body, prefix[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, false
	}
	head := prefix[:n]
	if !hasHLSPlaylistHeader(head) {
		return nil, false
	}
	remLimit := int64(asrHLSMaxPlaylistBytes - len(head) + 1)
	rest, err := io.ReadAll(io.LimitReader(resp.Body, remLimit))
	if err != nil || int64(len(head)+len(rest)) > asrHLSMaxPlaylistBytes {
		return nil, false
	}
	data := make([]byte, 0, len(head)+len(rest))
	data = append(data, head...)
	data = append(data, rest...)
	return data, true
}

type hlsAudioRendition struct {
	groupID    string
	uri        string
	isDefault  bool
	autoselect bool
}

type hlsStreamVariant struct {
	bandwidth  int64
	codecs     string
	audioGroup string
	uri        string
}

// selectHLSAudioPlaylistURI parses an HLS master playlist and returns the
// resolved URI of the best audio-bearing media playlist for audioTrackIndex.
// It returns ok=false for media playlists, unsupported/encrypted master
// structures, video-only or unverified-codec variants, or ambiguous alternate
// audio track selections.
func selectHLSAudioPlaylistURI(playlist string, baseURL *url.URL, audioTrackIndex int) (string, int, bool) {
	if baseURL == nil {
		return "", audioTrackIndex, false
	}
	audioRenditions, variants, ok := parseHLSMasterLists(playlist)
	if !ok {
		return "", audioTrackIndex, false
	}

	// 1. Demuxed #EXT-X-MEDIA:TYPE=AUDIO renditions: only rewrite when track
	// identity is 100% unambiguous (a single audio rendition with an explicit
	// URI, track 0, and every variant referencing that same audio group). Any
	// multi-track, multi-group, or mixed muxed+demuxed layout fails open to the
	// master playlist so FFmpeg's 0:a:<idx> numbering stays identical to playback.
	if len(audioRenditions) > 0 {
		uri, ok := selectUnambiguousDemuxedHLSAudioURI(audioRenditions, variants, audioTrackIndex)
		if !ok {
			return "", audioTrackIndex, false
		}
		abs, ok := resolveHLSCandidateURI(baseURL, uri)
		if !ok {
			return "", audioTrackIndex, false
		}
		return abs, 0, true
	}

	// 2. Muxed #EXT-X-STREAM-INF variants: only rewrite for default track 0
	// when the variant does not reference an external AUDIO group and declares
	// an explicit recognized audio codec in CODECS.
	if audioTrackIndex != 0 || len(variants) == 0 {
		return "", audioTrackIndex, false
	}

	bestIdx := -1
	bestBW := int64(math.MaxInt64)
	for i, v := range variants {
		if v.uri == "" || strings.Contains(v.uri, "{$") || v.audioGroup != "" {
			continue
		}
		if !hlsCodecsHasExplicitAudio(v.codecs) {
			continue
		}
		bw := v.bandwidth
		if bw <= 0 {
			bw = math.MaxInt64 - 1
		}
		if bestIdx < 0 || bw < bestBW {
			bestIdx = i
			bestBW = bw
		}
	}
	if bestIdx < 0 {
		return "", audioTrackIndex, false
	}
	abs, ok := resolveHLSCandidateURI(baseURL, variants[bestIdx].uri)
	if !ok {
		return "", audioTrackIndex, false
	}
	return abs, 0, true
}

// parseHLSMasterLists parses audio renditions and stream variants from a
// master playlist. ok=false reports a media playlist or an unsupported master
// layout (DRM session keys, malformed header), which every caller fails open.
func parseHLSMasterLists(playlist string) ([]hlsAudioRendition, []hlsStreamVariant, bool) {
	playlist = strings.TrimPrefix(playlist, "\xef\xbb\xbf")
	playlist = strings.ReplaceAll(playlist, "\r\n", "\n")
	playlist = strings.ReplaceAll(playlist, "\r", "\n")

	lines := strings.Split(playlist, "\n")
	firstNonEmpty := ""
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			firstNonEmpty = trimmed
			break
		}
	}
	if firstNonEmpty != "#EXTM3U" {
		return nil, nil, false
	}

	var audioRenditions []hlsAudioRendition
	var variants []hlsStreamVariant
	var pendingVariant *hlsStreamVariant

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			switch {
			case strings.HasPrefix(line, "#EXTINF:"),
				strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"),
				strings.HasPrefix(line, "#EXT-X-SESSION-KEY:"):
				// Already a media playlist or carries session-level DRM/key tags:
				// fail open to the master URL.
				return nil, nil, false
			case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
				attrs := source.ParseHLSAttrList(line[len("#EXT-X-MEDIA:"):])
				if strings.EqualFold(attrs["TYPE"], "AUDIO") {
					audioRenditions = append(audioRenditions, hlsAudioRendition{
						groupID:    strings.TrimSpace(attrs["GROUP-ID"]),
						uri:        strings.TrimSpace(attrs["URI"]),
						isDefault:  strings.EqualFold(attrs["DEFAULT"], "YES"),
						autoselect: strings.EqualFold(attrs["AUTOSELECT"], "YES"),
					})
				}
			case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
				attrs := source.ParseHLSAttrList(line[len("#EXT-X-STREAM-INF:"):])
				bw := parseHLSBandwidth(attrs["BANDWIDTH"])
				if bw <= 0 {
					bw = parseHLSBandwidth(attrs["AVERAGE-BANDWIDTH"])
				}
				pendingVariant = &hlsStreamVariant{
					bandwidth:  bw,
					codecs:     attrs["CODECS"],
					audioGroup: strings.TrimSpace(attrs["AUDIO"]),
				}
			}
			continue
		}
		if pendingVariant != nil {
			pendingVariant.uri = line
			variants = append(variants, *pendingVariant)
			pendingVariant = nil
		}
	}
	return audioRenditions, variants, true
}

// selectSharedGroupHLSAudioRenditionURI selects the media playlist FFmpeg
// exposes as 0:a:audioTrackIndex for a master whose audio comes entirely from
// one shared AUDIO group of distinct URI renditions. FFmpeg 9.1 numbers those
// renditions in master order regardless of the order in which variants
// reference their groups, so selecting the rendition keeps the track identity
// while ASR never opens a video playlist. Mixed muxed+demuxed layouts,
// multiple groups, missing URIs, and duplicated URIs stay ambiguous and fail
// open to the master.
func selectSharedGroupHLSAudioRenditionURI(playlist string, baseURL *url.URL, audioTrackIndex int) (string, bool) {
	if baseURL == nil {
		return "", false
	}
	renditions, variants, ok := parseHLSMasterLists(playlist)
	if !ok {
		return "", false
	}
	rendition, ok := sharedGroupHLSAudioRendition(renditions, variants, audioTrackIndex)
	if !ok {
		return "", false
	}
	return resolveHLSCandidateURI(baseURL, rendition.uri)
}

// sharedGroupHLSAudioRendition is the conservative master layout where
// FFmpeg's 0:a:<index> names the index-th external audio rendition in master
// order: exactly one AUDIO group, every rendition carries a distinct URI, and
// every variant takes its audio from that group. Anything else is ambiguous.
func sharedGroupHLSAudioRendition(renditions []hlsAudioRendition, variants []hlsStreamVariant, audioTrackIndex int) (hlsAudioRendition, bool) {
	if len(renditions) == 0 || len(variants) == 0 || audioTrackIndex < 0 || audioTrackIndex >= len(renditions) {
		return hlsAudioRendition{}, false
	}
	group := renditions[0].groupID
	if group == "" {
		return hlsAudioRendition{}, false
	}
	seen := make(map[string]struct{}, len(renditions))
	for _, r := range renditions {
		if r.groupID != group || r.uri == "" {
			return hlsAudioRendition{}, false
		}
		if _, dup := seen[r.uri]; dup {
			return hlsAudioRendition{}, false
		}
		seen[r.uri] = struct{}{}
	}
	for _, v := range variants {
		if v.audioGroup != group {
			return hlsAudioRendition{}, false
		}
	}
	return renditions[audioTrackIndex], true
}

// hlsMasterAudioPlaylistIndex maps FFmpeg's 0:a:<audioTrackIndex> stream to the
// playlist index used in FFmpeg's "Segment N of playlist I failed too many
// times, skipping" diagnostics. FFmpeg lists external audio renditions before
// stream variants, and only the rendition selected for the captured track is
// fatal to ASR; a skip on any other playlist belongs to an unmapped video (or
// alternate-audio) rendition whose failure the selected audio survives.
// Ambiguous layouts report ok=false so every skip stays fatal.
func hlsMasterAudioPlaylistIndex(playlist string, audioTrackIndex int) (int, bool) {
	renditions, variants, ok := parseHLSMasterLists(playlist)
	if !ok {
		return 0, false
	}
	if _, ok := sharedGroupHLSAudioRendition(renditions, variants, audioTrackIndex); !ok {
		return 0, false
	}
	return audioTrackIndex, true
}

// selectUnambiguousDemuxedHLSAudioURI returns the sole demuxed audio rendition
// URI only when there is literally one audio stream in the master playlist:
// audioTrackIndex == 0, exactly one TYPE=AUDIO rendition with a non-empty
// GROUP-ID and URI, and at least one variant with every variant referencing
// that exact GROUP-ID.
func selectUnambiguousDemuxedHLSAudioURI(renditions []hlsAudioRendition, variants []hlsStreamVariant, audioTrackIndex int) (string, bool) {
	if audioTrackIndex != 0 || len(renditions) != 1 || len(variants) == 0 {
		return "", false
	}
	sole := renditions[0]
	if sole.groupID == "" || sole.uri == "" {
		return "", false
	}
	for _, v := range variants {
		if v.audioGroup != sole.groupID {
			return "", false
		}
	}
	return sole.uri, true
}

func resolveHLSCandidateURI(baseURL *url.URL, rawURI string) (string, bool) {
	rawURI = strings.TrimSpace(rawURI)
	if rawURI == "" || strings.Contains(rawURI, "{$") || strings.ContainsRune(rawURI, '\\') {
		return "", false
	}
	ref, err := url.Parse(rawURI)
	if err != nil {
		return "", false
	}
	resolved := baseURL.ResolveReference(ref)
	if resolved.Scheme != "http" && resolved.Scheme != "https" {
		return "", false
	}
	return resolved.String(), true
}

func parseHLSBandwidth(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// hlsCodecsHasExplicitAudio reports whether a CODECS attribute string
// explicitly declares at least one recognized audio codec. Missing or
// unrecognized CODECS strings return false so the resolver never guesses that
// a variant carries muxed audio.
func hlsCodecsHasExplicitAudio(codecs string) bool {
	codecs = strings.TrimSpace(codecs)
	if codecs == "" {
		return false
	}
	for part := range strings.SplitSeq(codecs, ",") {
		c := strings.ToLower(strings.TrimSpace(part))
		if c != "" && isHLSAudioCodec(c) {
			return true
		}
	}
	return false
}

func isHLSAudioCodec(codec string) bool {
	for _, prefix := range []string{
		"mp4a", "ac-3", "ec-3", "ac-4", "opus", "flac", "alac", "vorbis",
		"mp3", "aac", "dtsc", "dtsh", "dtse", "dtsl", "dtsx", "mlpa", "samr", "sawb",
	} {
		if codec == prefix || strings.HasPrefix(codec, prefix+".") {
			return true
		}
	}
	return false
}

// asrHLSSegment is one media-playlist entry: the tag lines accumulated since
// the previous URI (including its #EXTINF) and the segment URI they describe.
type asrHLSSegment struct {
	tags     []string
	uri      string
	duration time.Duration
}

// asrHLSMediaPlaylist is a finite (ENDLIST) HLS media playlist.
type asrHLSMediaPlaylist struct {
	header   []string
	segments []asrHLSSegment
}

// isASRHLSPreSegmentTag reports whether an HLS tag scopes to the media segment
// that follows it rather than to the playlist as a whole. The EXT-X-CUE-
// prefixes cover the ad markers used by the CUE-OUT/CUE-IN drafts.
func isASRHLSPreSegmentTag(line string) bool {
	if line == "#EXT-X-DISCONTINUITY" || line == "#EXT-X-GAP" {
		return true
	}
	for _, prefix := range []string{
		"#EXT-X-KEY:",
		"#EXT-X-MAP:",
		"#EXT-X-BYTERANGE:",
		"#EXT-X-PROGRAM-DATE-TIME:",
		"#EXT-X-BITRATE:",
		"#EXT-X-DATERANGE:",
		"#EXT-X-CUE-",
	} {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// parseASRHLSMediaPlaylist parses a complete HLS media playlist. ok=false for
// master playlists, playlists without #EXT-X-ENDLIST (a rolling window cannot
// be frozen into a local seek playlist), and malformed durations.
//
// Segment-scoped tags keep their position in the playlist: a tag appearing
// after the first segment, or after another segment-scoped tag, belongs to the
// next #EXTINF entry, never to pl.header. Leaking a rotated #EXT-X-KEY or a
// later #EXT-X-MAP into the header would apply it to earlier segments of the
// truncated seek playlist, decrypting them with the wrong key or init section.
func parseASRHLSMediaPlaylist(body string) (*asrHLSMediaPlaylist, bool) {
	body = strings.TrimPrefix(body, "\xef\xbb\xbf")
	body = strings.ReplaceAll(body, "\r\n", "\n")
	body = strings.ReplaceAll(body, "\r", "\n")
	pl := &asrHLSMediaPlaylist{}
	endList := false
	open := false
	var current asrHLSSegment
	var pendingTags []string
	for _, rawLine := range strings.Split(body, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if line == "#EXTM3U" {
				continue
			}
			if line == "#EXT-X-ENDLIST" {
				endList = true
				continue
			}
			if !open {
				if strings.HasPrefix(line, "#EXTINF:") {
					secs, err := strconv.ParseFloat(strings.TrimSpace(strings.SplitN(line[len("#EXTINF:"):], ",", 2)[0]), 64)
					if err != nil || secs < 0 || math.IsNaN(secs) || math.IsInf(secs, 0) {
						return nil, false
					}
					tags := make([]string, 0, len(pendingTags)+1)
					tags = append(tags, pendingTags...)
					tags = append(tags, line)
					current = asrHLSSegment{tags: tags, duration: time.Duration(math.Round(secs * float64(time.Second)))}
					pendingTags = nil
					open = true
					continue
				}
				// Before the first segment, playlist-level tags apply to the
				// whole playlist even when a segment-scoped tag such as
				// #EXT-X-KEY precedes them (RFC 8216 section 4.3.3.2), so they
				// belong in the header rather than in pendingTags. Once segments
				// exist, every tag between them stays scoped to the next one.
				if len(pl.segments) == 0 && !isASRHLSPreSegmentTag(line) {
					pl.header = append(pl.header, line)
					continue
				}
				pendingTags = append(pendingTags, line)
				continue
			}
			current.tags = append(current.tags, line)
			continue
		}
		if !open {
			// A URI outside a segment entry belongs to a master playlist or a
			// malformed body, neither of which can be truncated safely.
			return nil, false
		}
		current.uri = line
		pl.segments = append(pl.segments, current)
		open = false
	}
	if open || !endList || len(pl.segments) == 0 {
		return nil, false
	}
	// Trailing segment-scoped tags after the last URI describe no segment and
	// must not reach the derived playlist header.
	return pl, true
}

// asrHLSSeekPlan is a media playlist truncated to the segment that contains
// the requested start offset, plus the exact leading PCM bytes to discard from
// the decoded output so the first transcribed sample is startOffset itself.
type asrHLSSeekPlan struct {
	playlist  string
	skipBytes int64
}

// buildASRHLSSegmentSeekPlan truncates pl to the segment enclosing startOffset.
// Starting FFmpeg on that segment with no -ss keeps capture immune to
// #EXT-X-DISCONTINUITY PTS resets: -copyts -start_at_zero with an output -ss
// drops post-discontinuity audio whose reset PTS is below the seek target,
// while a plain input -ss replays the enclosing segment from its start. The
// Go-side sample skip is exact because every segment duration and the 16 kHz
// sample rate are known. resolveURI turns a playlist-relative URI into the
// absolute URL FFmpeg must fetch (already absolute for proxy-rewritten URIs).
func buildASRHLSSegmentSeekPlan(pl *asrHLSMediaPlaylist, startOffset time.Duration, resolveURI func(string) (string, bool)) (*asrHLSSeekPlan, bool) {
	if pl == nil || startOffset <= 0 || len(pl.segments) == 0 || resolveURI == nil {
		return nil, false
	}
	cumulative := make([]time.Duration, len(pl.segments)+1)
	for i, seg := range pl.segments {
		cumulative[i+1] = cumulative[i] + seg.duration
	}
	first := 0
	for i := range pl.segments {
		if cumulative[i] <= startOffset {
			first = i
			continue
		}
		break
	}
	delta := startOffset - cumulative[first]
	samples := int64(math.Round(float64(delta) * asrSampleRate / float64(time.Second)))
	skipBytes := samples * asrBytesPerSample

	resolvedByteRanges, ok := resolveASRHLSImplicitByteRanges(pl)
	if !ok {
		return nil, false
	}

	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	// RFC 8216 defaults an omitted #EXT-X-MEDIA-SEQUENCE to 0, and the default
	// AES-128 IV of a segment is its media sequence number. Re-emitting the
	// sequence of the first kept segment keeps those IVs exact even when the
	// source playlist omitted the tag.
	mediaSequence := 0
	discontinuitySequence, hasDiscontinuitySequence := 0, false
	droppedDiscontinuities := 0
	for i := 0; i < first; i++ {
		for _, tag := range pl.segments[i].tags {
			if tag == "#EXT-X-DISCONTINUITY" {
				droppedDiscontinuities++
			}
		}
	}
	for _, line := range pl.header {
		if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")))
			if err != nil || n < 0 {
				return nil, false
			}
			mediaSequence = n
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:")))
			if err != nil || n < 0 {
				return nil, false
			}
			discontinuitySequence = n
			hasDiscontinuitySequence = true
			continue
		}
		rewritten, ok := absolutizeASRHLSURIAttributes(line, resolveURI)
		if !ok {
			return nil, false
		}
		b.WriteString(rewritten)
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", mediaSequence+first)
	if hasDiscontinuitySequence || droppedDiscontinuities > 0 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", discontinuitySequence+droppedDiscontinuities)
	}
	// Key and init-section tags are stateful: the kept segments depend on the
	// last value seen before the first kept segment. Keys are scoped by
	// KEYFORMAT, and #EXT-X-KEY:METHOD=NONE clears every format.
	var keyFormats []string
	keyByFormat := make(map[string]string)
	applyKey := func(tag string) {
		if method, _ := asrHLSAttributeValue(tag, "METHOD"); strings.EqualFold(strings.TrimSpace(method), "NONE") {
			keyFormats = nil
			clear(keyByFormat)
			return
		}
		format, ok := asrHLSAttributeValue(tag, "KEYFORMAT")
		if !ok || strings.TrimSpace(format) == "" {
			format = "identity"
		}
		if _, seen := keyByFormat[format]; !seen {
			keyFormats = append(keyFormats, format)
		}
		keyByFormat[format] = tag
	}
	lastMap := ""
	// An init section is encrypted only by the EXT-X-KEY that was active when
	// its #EXT-X-MAP tag appeared (RFC 8216 section 4.3.2.4), so each map tag
	// snapshots the key state: replaying the media keys ahead of a map that
	// was declared while no key was active would make FFmpeg decrypt an
	// unencrypted init.mp4 and reject the whole input.
	var mapKeyFormats []string
	mapKeyByFormat := make(map[string]string)
	for i := 0; i < first; i++ {
		for _, tag := range pl.segments[i].tags {
			switch {
			case strings.HasPrefix(tag, "#EXT-X-KEY:"):
				applyKey(tag)
			case strings.HasPrefix(tag, "#EXT-X-MAP:"):
				lastMap = tag
				mapKeyFormats = slices.Clone(keyFormats)
				mapKeyByFormat = maps.Clone(keyByFormat)
			}
		}
	}
	// The first kept segment may declare its own key format or init section;
	// replaying the superseded value would make FFmpeg fetch a key or init
	// section it immediately replaces. Keys appearing after the first kept
	// segment's own #EXT-X-MAP do not apply to that init section (RFC 8216
	// section 4.3.2.4), so they do not supersede the inherited key state that
	// the map needs.
	firstSegKeyFormats := make(map[string]bool)
	firstSegKeyCleared, firstSegHasMap := false, false
	for _, tag := range pl.segments[first].tags {
		switch {
		case strings.HasPrefix(tag, "#EXT-X-KEY:"):
			if firstSegHasMap {
				continue
			}
			if method, _ := asrHLSAttributeValue(tag, "METHOD"); strings.EqualFold(strings.TrimSpace(method), "NONE") {
				firstSegKeyCleared = true
				continue
			}
			format, ok := asrHLSAttributeValue(tag, "KEYFORMAT")
			if !ok || strings.TrimSpace(format) == "" {
				format = "identity"
			}
			firstSegKeyFormats[format] = true
		case strings.HasPrefix(tag, "#EXT-X-MAP:"):
			firstSegHasMap = true
		}
	}
	writeKey := func(tag string) bool {
		rewritten, ok := absolutizeASRHLSURIAttributes(tag, resolveURI)
		if !ok {
			return false
		}
		b.WriteString(rewritten)
		b.WriteByte('\n')
		return true
	}
	emitActiveKeys := func(force bool) bool {
		for _, format := range keyFormats {
			if firstSegKeyFormats[format] {
				continue
			}
			if !force {
				if mapTag, ok := mapKeyByFormat[format]; ok && mapTag == keyByFormat[format] {
					continue
				}
			}
			if !writeKey(keyByFormat[format]) {
				return false
			}
		}
		return true
	}
	carriedMap := lastMap != "" && !firstSegHasMap
	if carriedMap {
		// Replay the map's own key state before the map tag. When nothing was
		// active at the map tag the state stays empty, so the map is emitted
		// before any EXT-X-KEY and FFmpeg knows the init section is clear.
		for _, format := range mapKeyFormats {
			if !writeKey(mapKeyByFormat[format]) {
				return nil, false
			}
		}
		if !writeKey(lastMap) {
			return nil, false
		}
	}
	if !firstSegKeyCleared {
		if carriedMap {
			// #EXT-X-KEY:METHOD=NONE clears every KEYFORMAT, so a format that
			// was active at the map tag but is gone now needs an explicit
			// clear before the kept segments. The clear also drops the formats
			// that are still active, which are then re-emitted.
			needsClear := false
			for _, format := range mapKeyFormats {
				if _, active := keyByFormat[format]; !active {
					needsClear = true
					break
				}
			}
			if needsClear {
				b.WriteString("#EXT-X-KEY:METHOD=NONE\n")
			}
			if !emitActiveKeys(needsClear) {
				return nil, false
			}
		} else {
			// The first segment redeclares the init section, so the carried
			// key state is the one its map tag sees: every active key must be
			// replayed before those tags regardless of the map snapshot.
			if !emitActiveKeys(true) {
				return nil, false
			}
		}
	}
	for i, seg := range pl.segments[first:] {
		resolvedRange, hasResolvedRange := resolvedByteRanges[first+i]
		replacedByteRange := false
		for _, tag := range seg.tags {
			line := tag
			if hasResolvedRange && !replacedByteRange && strings.HasPrefix(tag, "#EXT-X-BYTERANGE:") {
				// An @-less tag counts from the previous sub-range of the same
				// URI, which the truncation may have dropped: pin the offset.
				line = resolvedRange
				replacedByteRange = true
			}
			rewritten, ok := absolutizeASRHLSURIAttributes(line, resolveURI)
			if !ok {
				return nil, false
			}
			b.WriteString(rewritten)
			b.WriteByte('\n')
		}
		uri, ok := resolveURI(seg.uri)
		if !ok {
			return nil, false
		}
		b.WriteString(uri)
		b.WriteByte('\n')
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return &asrHLSSeekPlan{playlist: b.String(), skipBytes: skipBytes}, true
}

// asrHLSAttributeValue returns the value of the named attribute in a tag's
// attribute list, skipping quoted values so embedded commas do not split it.
func asrHLSAttributeValue(tag, name string) (string, bool) {
	colon := strings.IndexByte(tag, ':')
	if colon < 0 {
		return "", false
	}
	attrs := tag[colon+1:]
	for len(attrs) > 0 {
		attrs = strings.TrimLeft(attrs, " \t,")
		if attrs == "" {
			break
		}
		eq := strings.IndexByte(attrs, '=')
		if eq < 0 {
			return "", false
		}
		key := strings.TrimSpace(attrs[:eq])
		rest := attrs[eq+1:]
		var value string
		if strings.HasPrefix(rest, `"`) {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return "", false
			}
			value = rest[1 : end+1]
			attrs = rest[end+2:]
		} else {
			end := strings.IndexByte(rest, ',')
			if end < 0 {
				value = strings.TrimSpace(rest)
				attrs = ""
			} else {
				value = strings.TrimSpace(rest[:end])
				attrs = rest[end:]
			}
		}
		if strings.EqualFold(key, name) {
			return value, true
		}
	}
	return "", false
}

// parseASRHLSByteRange parses the <length>[@<offset>] value of an
// #EXT-X-BYTERANGE tag. explicit reports whether the offset was present.
func parseASRHLSByteRange(tag string) (length, offset int64, explicit, ok bool) {
	raw := strings.TrimSpace(strings.TrimPrefix(tag, "#EXT-X-BYTERANGE:"))
	lenPart, offPart, hasOffset := strings.Cut(raw, "@")
	n, err := strconv.ParseInt(strings.TrimSpace(lenPart), 10, 64)
	if err != nil || n <= 0 {
		return 0, 0, false, false
	}
	if !hasOffset {
		return n, 0, false, true
	}
	o, err := strconv.ParseInt(strings.TrimSpace(offPart), 10, 64)
	if err != nil || o < 0 {
		return 0, 0, false, false
	}
	return n, o, true, true
}

// resolveASRHLSImplicitByteRanges resolves every @-less #EXT-X-BYTERANGE in pl
// to an explicit tag. RFC 8216 section 4.3.2.2 starts such a sub-range where
// the preceding Media Segment's sub-range ended, and that predecessor must be
// a sub-range of the same resource: an @-less tag without an immediately
// preceding same-URI #EXT-X-BYTERANGE is invalid and rejects the playlist.
func resolveASRHLSImplicitByteRanges(pl *asrHLSMediaPlaylist) (map[int]string, bool) {
	resolved := make(map[int]string)
	prevURI := ""
	prevHasByteRange := false
	prevEnd := int64(0)
	for i, seg := range pl.segments {
		var rangeTag string
		for _, tag := range seg.tags {
			if strings.HasPrefix(tag, "#EXT-X-BYTERANGE:") {
				rangeTag = tag
				break
			}
		}
		if rangeTag == "" {
			prevURI = seg.uri
			prevHasByteRange = false
			prevEnd = 0
			continue
		}
		length, offset, explicit, ok := parseASRHLSByteRange(rangeTag)
		if !ok {
			return nil, false
		}
		if !explicit {
			if i == 0 || !prevHasByteRange || prevURI != seg.uri {
				return nil, false
			}
			offset = prevEnd
			resolved[i] = fmt.Sprintf("#EXT-X-BYTERANGE:%d@%d", length, offset)
		}
		if offset > math.MaxInt64-length {
			return nil, false
		}
		prevURI = seg.uri
		prevHasByteRange = true
		prevEnd = offset + length
	}
	return resolved, true
}

// asrHLSURIAttributeRe matches URI="..." attributes in EXT-X-KEY, EXT-X-MAP
// and related tags whose relative value would otherwise resolve against the
// local seek playlist instead of the origin.
var asrHLSURIAttributeRe = regexp.MustCompile(`(?i)\bURI="([^"]*)"`)

// absolutizeASRHLSURIAttributes rewrites every URI="..." attribute in an HLS
// tag line to the absolute URL resolveURI returns.
func absolutizeASRHLSURIAttributes(line string, resolveURI func(string) (string, bool)) (string, bool) {
	if !asrHLSURIAttributeRe.MatchString(line) {
		return line, true
	}
	failed := false
	rewritten := asrHLSURIAttributeRe.ReplaceAllStringFunc(line, func(match string) string {
		raw := asrHLSURIAttributeRe.FindStringSubmatch(match)[1]
		abs, ok := resolveURI(raw)
		if !ok {
			failed = true
			return match
		}
		return `URI="` + abs + `"`
	})
	if failed {
		return "", false
	}
	return rewritten, true
}

// asrSeekPlaylistServer serves one generated media playlist to the FFmpeg
// capture subprocess. A loopback HTTP input is required because FFmpeg only
// forwards -headers/-user_agent to segment requests when the input itself is
// an HTTP URL; a local playlist file would fetch segments anonymously.
type asrSeekPlaylistServer struct {
	server *http.Server
	url    string
}

func startASRSeekPlaylistServer(playlist string) (*asrSeekPlaylistServer, error) {
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	path := "/asr-" + hex.EncodeToString(nonce[:]) + ".m3u8"
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	server := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			w.Header().Set("Cache-Control", "no-store")
			_, _ = io.WriteString(w, playlist)
		}),
	}
	go func() { _ = server.Serve(ln) }()
	return &asrSeekPlaylistServer{server: server, url: "http://" + ln.Addr().String() + path}, nil
}

func (p *asrSeekPlaylistServer) Close() {
	if p != nil && p.server != nil {
		_ = p.server.Close()
	}
}

// fetchCapturePlaylistDocument fetches the playlist that FFmpeg is about to
// capture so the finite seek planner and the segment-skip guard can inspect
// it. A proxied input is fetched through the loopback proxy without the
// configured credentials: the proxy adds those upstream itself.
func (s *LiveASRSession) fetchCapturePlaylistDocument(ctx context.Context, inputURL string, proxied bool) *hlsPlaylistDocument {
	if proxied {
		client, err := source.NewHTTPClient(asrHLSResolveTimeout, source.ProxyConfig{})
		if err != nil {
			return nil
		}
		fetchCtx, cancel := context.WithTimeout(ctx, asrHLSResolveTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(fetchCtx, http.MethodGet, inputURL, nil)
		if err != nil {
			return nil
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil
		}
		body, ok := readASRPlaylistBody(resp)
		if !ok {
			return nil
		}
		baseURL := resp.Request.URL
		if baseURL == nil {
			return nil
		}
		return &hlsPlaylistDocument{body: body, baseURL: baseURL}
	}
	endpoint, err := url.Parse(strings.TrimSpace(inputURL))
	if err != nil || source.NormalizeMediaHost(endpoint.Hostname()) == "" ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.User != nil {
		return nil
	}
	doc, ok := s.fetchHLSPlaylistDocument(ctx, endpoint)
	if !ok {
		return nil
	}
	return doc
}

func (s *LiveASRSession) isFinite() bool {
	return IsFiniteASRInput(s.config.StreamURL, s.config.IsFinite)
}

// IsFinite reports whether this session captures and timestamps captions on a
// finite media timeline (media-position filtering) rather than wall-clock time.
func (s *LiveASRSession) IsFinite() bool {
	return s != nil && s.isFinite()
}

// PlaybackRate returns the sanitized playback speed used to pace finite audio
// capture. Non-finite sessions always pace at live wall-clock speed.
func (s *LiveASRSession) PlaybackRate() float64 {
	if s == nil {
		return 1
	}
	return sanitizeASRPlaybackRate(s.config.PlaybackRate)
}

// StartOffset returns the configured media seek offset for capture.
func (s *LiveASRSession) StartOffset() time.Duration {
	if s == nil {
		return 0
	}
	return s.config.StartOffset
}

// AudioCaptureArgs returns the FFmpeg command arguments for this session's
// audio capture pipeline.
func (s *LiveASRSession) AudioCaptureArgs() ([]string, error) {
	if s == nil {
		return nil, errors.New("nil ASR session")
	}
	return s.audioCaptureArgs()
}

// IsLocalASRInput reports whether streamURL is a local media path or file://
// URL that LiveASRSession always captures on a finite media timeline.
func IsLocalASRInput(streamURL string) bool {
	return isLocalMediaInput(streamURL)
}

// IsFiniteASRInput reports the effective finite timing mode for a
// LiveASRSession configured with streamURL and isFinite.
func IsFiniteASRInput(streamURL string, isFinite bool) bool {
	return isFinite || IsLocalASRInput(streamURL)
}

type limitedDecompressReader struct {
	r     io.Reader
	n     int64
	limit int64
}

func (l *limitedDecompressReader) Read(p []byte) (int, error) {
	if l.n > l.limit {
		return 0, errors.New("模型归档解压内容超出大小限制")
	}
	maxRead := l.limit - l.n + 1
	if int64(len(p)) > maxRead {
		p = p[:maxRead]
	}
	n, err := l.r.Read(p)
	l.n += int64(n)
	if l.n > l.limit {
		return n, errors.New("模型归档解压内容超出大小限制")
	}
	return n, err
}

// nestPunctuationStage moves the files of a flat punctuation archive into the
// canonical model directory inside the staging area. Archives that already wrap
// everything in that directory are left as-is. Validation, installation, and
// deletion all rely on this layout, so model.int8.onnx never lands directly in
// the ASR model root where DeletePunctuationModelIn cannot remove just it.
func nestPunctuationStage(stageDir string) error {
	entries, err := os.ReadDir(stageDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !asrStageNameAllowed(name) || (asrStageNameOwnedByCatalog(name) &&
			name != punctuationModelDirectory && name != punctuationModelID) {
			return fmt.Errorf("模型归档包含不属于该模型的顶层条目：%q", name)
		}
		if entry.IsDir() && len(entries) == 1 {
			continue
		}
		if !entry.Type().IsRegular() || name == punctuationModelDirectory || name == punctuationModelID {
			return fmt.Errorf("模型归档包含不支持的顶层条目：%q", name)
		}
	}
	target := filepath.Join(stageDir, punctuationModelDirectory)
	// A single wrapper directory (whatever its name) that already holds the
	// model is renamed to the canonical directory name.
	if len(entries) == 1 && entries[0].IsDir() && entries[0].Name() != punctuationModelDirectory {
		wrapper := filepath.Join(stageDir, entries[0].Name())
		if _, _, _, ok := punctuationFilesIn(wrapper); ok {
			return os.Rename(wrapper, target)
		}
	}
	for _, entry := range entries {
		if entry.Name() == punctuationModelDirectory {
			continue
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(stageDir, entry.Name()), filepath.Join(target, entry.Name())); err != nil {
			return fmt.Errorf("整理标点模型归档失败：%w", err)
		}
	}
	return nil
}

// DownloadASRModel downloads and atomically installs a built-in ASR model into
// modelDir. Multi-file specs (spec.Files) are fetched one file at a time;
// other specs must point at a .tar.bz2 archive.
func DownloadASRModel(ctx context.Context, client *http.Client, spec ASRModelSpec, modelDir string) (string, error) {
	return DownloadASRModelWithProgress(ctx, client, spec, modelDir, nil)
}

// DownloadASRModelWithProgress installs a built-in ASR model and reports APTV's
// five-state progress: downloading, extracting, installed (or error).
// Extraction runs in a temporary staging directory first and only moves into
// place after clean EOF and required-file validation, so an interrupted
// download can never leave a corrupt model marked installed.
func DownloadASRModelWithProgress(ctx context.Context, client *http.Client, spec ASRModelSpec, modelDir string, onProgress func(ASRDownloadProgress)) (dir string, err error) {
	report := func(progress ASRDownloadProgress) {
		if onProgress != nil {
			onProgress(progress)
		}
	}
	defer func() {
		if err != nil {
			report(ASRDownloadProgress{Status: ASRStatusError})
		}
	}()
	if len(spec.Files) > 0 {
		return downloadASRModelFiles(ctx, client, spec, modelDir, report)
	}
	spec.DownloadURL = strings.TrimSpace(spec.DownloadURL)
	if !SupportsAutoDownload(spec) {
		return "", fmt.Errorf("模型 %s 为多文件目录，请手动下载至 %s", spec.Name, asrModelDir(modelDir))
	}
	return downloadASRModelArchive(ctx, client, spec, modelDir, report)
}

// asrDownloadSchemeError reports a model download URL that is not HTTPS.
var asrDownloadSchemeError = errors.New("模型下载地址必须使用 HTTPS")

var asrDownloadRestrictedError = errors.New("模型下载地址指向受限主机")

var asrDownloadLoopbackRedirectError = errors.New("模型下载禁止从回环地址重定向到非回环地址")

// errASROpaqueTransport rejects a caller RoundTripper that exposes neither a
// dial path nor an inspectable proxy policy. Production downloads must bind
// every destination to a validated address, and an opaque stack gives no way
// to verify or guard what it connects to.
var errASROpaqueTransport = errors.New("模型下载客户端不可检查，已拒绝下载")

// asrAllowTestTransport is enabled once by the package TestMain. Offline mock
// transports have no real connection or proxy policy to bind; production keeps
// it false and fails closed instead.
var asrAllowTestTransport atomic.Bool

// asrDownloadClient selects the transport per initial URL, so files in the
// same manifest can use both public origins and explicit loopback mirrors.
// The caller must release the private connection pools via the returned cleanup.
func asrDownloadClient(client *http.Client) (func(*url.URL) *http.Client, func(), error) {
	cleanup := func() {}
	if client == nil {
		// Honor system proxy settings for the download instead of dialing
		// directly with a bare client.
		systemClient, err := source.NewHTTPClient(5*time.Minute, source.ProxyConfig{UseSystemProxy: true})
		if err != nil {
			return nil, nil, fmt.Errorf("创建模型下载客户端失败：%w", err)
		}
		// NewHTTPClient shares a pool per proxy policy. Keep the same proxy
		// resolver and retry policy on a transport owned by this download.
		client, cleanup = source.CloneClientWithProxy(systemClient, source.BaseHTTPTransport(systemClient.Transport).Proxy)
	}
	cp := *client
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Enforce the hop cap independently of a caller-supplied policy: a
		// callback that returns nil for every hop would otherwise remove
		// net/http's only loop limit.
		if len(via) >= maxASRDownloadRedirects {
			return fmt.Errorf("stopped after %d redirects", maxASRDownloadRedirects)
		}
		if req.URL == nil || source.NormalizeMediaHost(req.URL.Hostname()) == "" {
			return asrDownloadRestrictedError
		}
		if client.CheckRedirect != nil {
			if err := client.CheckRedirect(req, via); err != nil {
				return err
			}
		}
		if req.URL == nil || source.NormalizeMediaHost(req.URL.Hostname()) == "" {
			return asrDownloadRestrictedError
		}
		if len(via) > 0 {
			initialHost, nextHost := via[0].URL.Hostname(), req.URL.Hostname()
			if asrDownloadLoopbackHost(initialHost) && !asrDownloadLoopbackHost(nextHost) {
				return asrDownloadLoopbackRedirectError
			}
			if !isRestrictedASRDownloadHost(initialHost) && isRestrictedASRDownloadHost(nextHost) {
				return asrDownloadRestrictedError
			}
			if err := checkASRDownloadURL(req.URL.String()); err != nil {
				return err
			}
			if strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
				return asrDownloadSchemeError
			}
		}
		return nil
	}

	// The caller's exact proxy policy is preserved. A direct-only stack stays
	// direct-only (with the dial guard); a fixed selector keeps that selector;
	// a guarded stack's captured selector is recovered from the guard instead
	// of being replaced by the system proxy. An opaque stack cannot be
	// inspected, so production fails closed: without destination binding the
	// download could bypass the SSRF guard entirely.
	proxyPolicy, inspectable := asrDownloadProxyPolicy(&cp)
	if !inspectable && !asrAllowTestTransport.Load() {
		return nil, nil, errASROpaqueTransport
	}

	// Direct half: a proxy-less copy of the caller's stack plus the source dial
	// guard. Proxied requests never use it, so the proxy selector is evaluated
	// exactly once per request, inside asrPinnedProxyTransport.
	direct, directCleanup := source.CloneClientWithProxy(&cp, nil)
	directGuarded := source.WithRestrictedDialGuard(direct)
	if !source.IsRestrictedDialGuarded(directGuarded) && !asrAllowTestTransport.Load() {
		directCleanup()
		return nil, nil, errASROpaqueTransport
	}
	closeDirect := directGuarded != direct && !source.IsRestrictedDialGuarded(direct)

	// Proxy half: every proxied destination is resolved and validated locally
	// and pinned into the CONNECT target, so a forward proxy cannot resolve the
	// hostname differently (split DNS / DNS rebinding) or reach a private
	// address. This runs even when the caller already installed the direct dial
	// guard: that guard never sees a proxied connection's DNS answer.
	publicBase := directGuarded
	closePinned := func() {}
	if inspectable && proxyPolicy != nil {
		pinned := newASRPinnedProxyTransport(directGuarded, proxyPolicy, source.BaseHTTPTransport(cp.Transport))
		publicClient := *directGuarded
		publicClient.Transport = pinned
		publicBase = &publicClient
		closePinned = pinned.CloseIdleConnections
	}
	return func(initial *url.URL) *http.Client {
			base := publicBase
			if initial != nil && asrDownloadLoopbackHost(initial.Hostname()) {
				// Loopback mirrors are explicit user configuration and are
				// reached through the caller's direct stack.
				base = &cp
			}
			// Model files may live on several origins (a public CDN plus an
			// explicit loopback mirror). Strip credentials and jar cookies as
			// soon as a redirect crosses origins, while keeping the SSRF guard
			// and redirect limit above on every hop.
			return asrSameOriginClient(base, initial)
		}, func() {
			if closeDirect {
				directGuarded.CloseIdleConnections()
			}
			closePinned()
			directCleanup()
			cleanup()
		}, nil
}

// maxASRDownloadRedirects caps every model-download redirect chain, including
// chains followed by a caller-supplied CheckRedirect callback.
const maxASRDownloadRedirects = 10

// asrSameOriginClient scopes a model-download client to the origin of its
// initial URL. It mirrors subtitleSameOriginClient: the wrapped CheckRedirect
// keeps the SSRF policy and limits, and the origin-scoped jar stops net/http
// from reattaching a domain cookie after the redirect hook stripped it.
func asrSameOriginClient(client *http.Client, endpoint *url.URL) *http.Client {
	scoped := source.SameOriginClient(client)
	var jar *subtitleOriginJar
	if scoped.Jar != nil && endpoint != nil {
		jar = &subtitleOriginJar{base: scoped.Jar, origin: source.CanonicalOrigin(endpoint.String())}
		scoped.Jar = jar
	}
	inner := scoped.CheckRedirect
	scoped.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// The ASR guard owns error classification. Reject a malformed host here
		// first, before source.SameOriginClient's own precheck reports the same
		// condition with its generic error.
		if req == nil || req.URL == nil || source.NormalizeMediaHost(req.URL.Hostname()) == "" {
			return asrDownloadRestrictedError
		}
		if err := inner(req, via); err != nil {
			return err
		}
		if jar != nil {
			jar.left = jar.left || source.CanonicalOrigin(req.URL.String()) != jar.origin
		}
		return nil
	}
	return scoped
}

func asrDownloadLoopbackHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || (err == nil && addr.Unmap().IsLoopback())
}

// asrDownloadLookupIPFn resolves a proxied download destination. Tests replace
// it to model private DNS answers deterministically.
var asrDownloadLookupIPFn = net.DefaultResolver.LookupIPAddr

// resolveASRProxiedDownloadIPs resolves a proxied destination and returns every
// public address to pin into the CONNECT target, IPv4 before IPv6. Every answer
// must be public: one private answer means the name could be rebound to it, and
// resolution failure fails closed because the proxy would use an answer we
// cannot verify. Returning the whole validated set lets the tunnel fail over
// when a proxy rejects one address family (an IPv4-only proxy rejects the IPv6
// answer DNS lists first) or when one edge address is unreachable.
func resolveASRProxiedDownloadIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	norm := source.NormalizeMediaHost(host)
	if norm == "" {
		return nil, asrDownloadRestrictedError
	}
	addrs, err := asrDownloadLookupIPFn(ctx, norm)
	if err != nil {
		return nil, fmt.Errorf("模型下载地址无法验证：%w", err)
	}
	if len(addrs) == 0 {
		return nil, asrDownloadRestrictedError
	}
	ips := make([]netip.Addr, 0, len(addrs))
	seen := make(map[netip.Addr]struct{}, len(addrs))
	for _, addr := range addrs {
		ip, ok := netip.AddrFromSlice(addr.IP)
		if !ok {
			return nil, asrDownloadRestrictedError
		}
		ip = ip.Unmap().WithZone("")
		if source.IsRestrictedMediaAddr(ip) {
			return nil, asrDownloadRestrictedError
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		ips = append(ips, ip)
	}
	if len(ips) == 0 {
		return nil, asrDownloadRestrictedError
	}
	// Most proxies are IPv4-only while dual-stack DNS lists AAAA first, so try
	// IPv4 candidates first and keep IPv6 for hosts that only have one.
	slices.SortStableFunc(ips, func(a, b netip.Addr) int {
		switch {
		case a.Is4() == b.Is4():
			return 0
		case a.Is4():
			return -1
		default:
			return 1
		}
	})
	return ips, nil
}

// asrPinnedProxyTransport sends public model-download requests through the
// caller's proxy policy but owns the upstream connection: the destination is
// resolved and validated locally, and the proxy only ever receives
// CONNECT <validated-ip>:<port>. TLS is then negotiated with the original
// hostname as SNI, and the HTTP Host header keeps the original authority, so a
// split-DNS answer on the proxy side cannot redirect the download to a private
// address while certificate verification still checks the real hostname.
type asrPinnedProxyTransport struct {
	direct http.RoundTripper
	policy func(*http.Request) (*url.URL, error)
	base   *http.Transport

	mu         sync.Mutex
	transports map[string]*http.Transport
}

func newASRPinnedProxyTransport(direct *http.Client, policy func(*http.Request) (*url.URL, error), base *http.Transport) *asrPinnedProxyTransport {
	roundTripper := http.RoundTripper(http.DefaultTransport)
	if direct != nil && direct.Transport != nil {
		roundTripper = direct.Transport
	}
	if base == nil {
		if def, ok := http.DefaultTransport.(*http.Transport); ok && def != nil {
			base = def
		} else {
			base = &http.Transport{}
		}
	}
	return &asrPinnedProxyTransport{
		direct:     roundTripper,
		policy:     policy,
		base:       base,
		transports: map[string]*http.Transport{},
	}
}

func (t *asrPinnedProxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, asrDownloadRestrictedError
	}
	host := req.URL.Hostname()
	if asrDownloadLoopbackHost(host) {
		return t.direct.RoundTrip(req)
	}
	proxy, err := t.policy(req)
	if err != nil {
		closeASRRequestBody(req)
		return nil, err
	}
	if proxy == nil {
		return t.direct.RoundTrip(req)
	}
	if isRestrictedASRDownloadHost(host) {
		closeASRRequestBody(req)
		return nil, asrDownloadRestrictedError
	}
	// ASR downloads are HTTPS only outside explicit loopback mirrors; a proxied
	// cleartext hop would expose the join key and let the proxy alter bytes.
	if !strings.EqualFold(req.URL.Scheme, "https") {
		closeASRRequestBody(req)
		return nil, asrDownloadSchemeError
	}
	ips, err := resolveASRProxiedDownloadIPs(req.Context(), host)
	if err != nil {
		closeASRRequestBody(req)
		return nil, err
	}
	port := req.URL.Port()
	if port == "" {
		port = "443"
	}
	requestCtx := req.Context()
	originalHost := req.URL.Host
	// A proxy may reject the first validated address (most often the IPv6
	// answer of a dual-stack name on an IPv4-only proxy), and one CDN edge may
	// be unreachable. Every candidate was validated locally, so trying the next
	// one keeps the pinning guarantee while letting the download succeed.
	retryable := req.Body == nil || req.Body == http.NoBody
	var lastErr error
	attempted := false
	for _, ip := range ips {
		if err := requestCtx.Err(); err != nil {
			lastErr = err
			break
		}
		pinned := t.transportFor(proxy, host, port, ip)
		// net/http dials with a context detached from the request
		// (context.WithoutCancel), which keeps values but drops cancellation and
		// the caller's deadline. Carry the live request context as a value so the
		// tunnel dialer can bind proxy dial, CONNECT/SOCKS5 and both TLS handshakes
		// to it.
		clone := req.Clone(context.WithValue(requestCtx, asrTunnelRequestContextKey{}, requestCtx))
		clone.URL.Host = net.JoinHostPort(ip.String(), port)
		if clone.Host == "" {
			clone.Host = originalHost
		}
		attempted = true
		resp, err := pinned.RoundTrip(clone)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if !retryable {
			break
		}
	}
	if !attempted {
		// http.Transport owns and closes the request body as soon as RoundTrip
		// is called, on success or failure. Only an attempt that never reached
		// the transport may be closed here; closing after a failed RoundTrip
		// would close the caller's body a second time.
		closeASRRequestBody(req)
	}
	return nil, lastErr
}

// transportFor returns the connection stack pinned to one proxy, one validated
// destination IP and one port. net/http never owns the proxy connection: the
// custom dialer opens the proxy socket (with its own TLS handshake for an
// https:// proxy), sends CONNECT <validated-ip>:<port>, and only then
// negotiates origin TLS with the original hostname as ServerName. A single
// TLSClientConfig for both legs would verify the outer proxy certificate
// against the origin hostname and fail for an https:// proxy.
func (t *asrPinnedProxyTransport) transportFor(proxy *url.URL, host, port string, ip netip.Addr) *http.Transport {
	key := proxy.String() + "\x00" + host + "\x00" + port + "\x00" + ip.String()
	t.mu.Lock()
	defer t.mu.Unlock()
	if tr, ok := t.transports[key]; ok {
		return tr
	}
	tr := t.base.Clone()
	tr.Proxy = nil
	tr.DialTLS = nil
	tr.DialTLSContext = t.tunnelDialer(proxy, host, port, ip)
	tr.TLSClientConfig = cloneASRTLSConfig(t.base.TLSClientConfig, host)
	// A cleartext request must never fall back to an unguarded direct dial;
	// every pinned request is HTTPS and goes through the tunnel dialer.
	tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, asrDownloadSchemeError
	}
	t.transports[key] = tr
	return tr
}

func cloneASRTLSConfig(base *tls.Config, serverName string) *tls.Config {
	var config *tls.Config
	if base == nil {
		config = &tls.Config{}
	} else {
		config = base.Clone()
	}
	config.ServerName = serverName
	// Certificate and hostname verification is mandatory on both tunnel legs.
	// The builder pins every destination to a locally validated public IP, but
	// the origin is authenticated by its certificate; inheriting a caller's
	// InsecureSkipVerify would silently disable that. Trust roots survive so a
	// caller-provided private CA still works.
	config.InsecureSkipVerify = false
	// The tunnel speaks HTTP/1.1. Advertising h2 would make the origin select
	// a protocol this custom dialer never serves.
	config.NextProtos = []string{"http/1.1"}
	return config
}

func (t *asrPinnedProxyTransport) tunnelDialer(proxy *url.URL, host, port string, ip netip.Addr) func(context.Context, string, string) (net.Conn, error) {
	expected := net.JoinHostPort(ip.String(), port)
	return func(ctx context.Context, _, addr string) (net.Conn, error) {
		if addr != expected {
			return nil, asrDownloadRestrictedError
		}
		return t.dialPinnedTunnel(ctx, proxy, host, ip, port)
	}
}

func (t *asrPinnedProxyTransport) dialPinnedTunnel(dialCtx context.Context, proxy *url.URL, host string, ip netip.Addr, port string) (net.Conn, error) {
	if source.IsRestrictedMediaAddr(ip.Unmap()) {
		return nil, asrDownloadRestrictedError
	}
	return dialPinnedProxyTunnel(dialCtx, pinnedProxyTunnelConfig{
		base:            t.base,
		proxy:           proxy,
		host:            host,
		ip:              ip,
		port:            port,
		useTLS:          true,
		errorLabel:      "模型下载",
		invalidHeaderEr: errors.New("模型下载代理请求头非法"),
	})
}

func (t *asrPinnedProxyTransport) CloseIdleConnections() {
	t.mu.Lock()
	transports := make([]*http.Transport, 0, len(t.transports))
	for _, tr := range t.transports {
		transports = append(transports, tr)
	}
	t.transports = map[string]*http.Transport{}
	t.mu.Unlock()
	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
}

func closeASRRequestBody(req *http.Request) {
	if req != nil && req.Body != nil {
		_ = req.Body.Close()
	}
}

// asrInternalDownloadHostSuffixes are reserved or private-use DNS suffixes a
// public model CDN never answers on. A system proxy forwards such a name
// without a local DNS lookup, so neither the dial guard nor an IP check can
// catch it. Each entry matches the bare name and any subdomain.
var asrInternalDownloadHostSuffixes = []string{
	"internal", "local", "localhost", "home.arpa", "localdomain",
	"lan", "home", "corp", "intranet", "private", "localnet", "intra",
}

func asrRestrictedDownloadHostSuffix(norm string) bool {
	for _, suffix := range asrInternalDownloadHostSuffixes {
		if norm == suffix || strings.HasSuffix(norm, "."+suffix) {
			return true
		}
	}
	return false
}

// isRestrictedASRDownloadHost classifies a model-download host. It matches the
// subtitle fetch policy: besides loopback / LAN / metadata destinations, a
// single-label internal name ("intranet", "redis", "nas") and any name under a
// reserved or private-use DNS suffix (".internal", ".home.arpa", ".corp", ...)
// is restricted too. A system HTTP proxy forwards such a name without a local
// DNS lookup, so the dial guard alone cannot catch it. Malformed non-empty
// hosts fail closed.
func isRestrictedASRDownloadHost(host string) bool {
	trimmed := strings.TrimSpace(host)
	norm := source.NormalizeMediaHost(trimmed)
	if norm == "" {
		return trimmed != ""
	}
	return source.IsRestrictedMediaHost(norm) || !strings.ContainsAny(norm, ".:") ||
		asrRestrictedDownloadHostSuffix(norm)
}

// checkASRDownloadURL accepts public HTTPS origins and explicit loopback mirrors.
func checkASRDownloadURL(rawURL string) error {
	if strings.ContainsRune(rawURL, '\\') {
		return errors.New("模型下载地址无效")
	}
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || source.NormalizeMediaHost(parsed.Hostname()) == "" {
		return errors.New("模型下载地址无效")
	}
	host := parsed.Hostname()
	switch strings.ToLower(parsed.Scheme) {
	case "https":
		if isRestrictedASRDownloadHost(host) && !asrDownloadLoopbackHost(host) {
			return asrDownloadRestrictedError
		}
		return nil
	case "http":
		if asrDownloadLoopbackHost(host) {
			return nil
		}
		return asrDownloadSchemeError
	default:
		return asrDownloadSchemeError
	}
}

// maxASRArchiveEntries limits archive headers, manifest files and the number
// of distinct directories materialized by either download path.
const maxASRArchiveEntries = 2048

// asrArchiveTypeAllowed reports whether one TAR entry may be extracted. Only
// regular files and directories are accepted. tar.Reader already consumes PAX
// and GNU long-name records internally, so a link, FIFO, device node or vendor
// type that reaches the caller is rejected instead of silently skipped: skipping
// let an archive validate while carrying payload nothing ever extracted.
func asrArchiveTypeAllowed(typeflag byte) bool {
	switch typeflag {
	case tar.TypeReg, tar.TypeRegA, tar.TypeDir, tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		return true
	default:
		return false
	}
}

// countASRStageDirs accounts for the implicit parent directories of a clean,
// slash-separated path before extraction creates any of them.
func countASRStageDirs(dirs map[string]struct{}, dir string) error {
	for dir != "." {
		if _, exists := dirs[dir]; exists {
			break
		}
		if len(dirs) == maxASRArchiveEntries {
			return fmt.Errorf("模型归档目录过多（上限 %d）", maxASRArchiveEntries)
		}
		dirs[dir] = struct{}{}
		dir = path.Dir(dir)
	}
	return nil
}

// downloadASRModelArchive downloads, validates, and atomically publishes a
// .tar.bz2 model archive.
func downloadASRModelArchive(ctx context.Context, client *http.Client, spec ASRModelSpec, modelDir string, report func(ASRDownloadProgress)) (string, error) {
	targetDir := asrModelDir(modelDir)
	if targetDir == "" {
		return "", errors.New("无法确定 ASR 模型目录")
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", err
	}
	CleanupStaleASRTempDirs(targetDir)
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		return "", err
	}
	defer cleanup()
	if checkErr := checkASRDownloadURL(spec.DownloadURL); checkErr != nil {
		return "", fmt.Errorf("模型下载地址不安全：%w", checkErr)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.DownloadURL, nil)
	if err != nil {
		return "", source.ScrubURLError(err)
	}
	name := path.Base(req.URL.Path)
	report(ASRDownloadProgress{Status: ASRStatusDownloading, FileName: name})
	resp, err := clientForURL(req.URL).Do(req)
	if err != nil {
		return "", source.ScrubURLError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("下载模型失败：HTTP %d", resp.StatusCode)
	}

	asrDirMu.Lock()
	stageDir, err := os.MkdirTemp(targetDir, ".tmp-asr-stage-*")
	if err != nil {
		asrDirMu.Unlock()
		return "", fmt.Errorf("创建模型临时目录失败：%w", err)
	}
	cleanStage := canonicalPath(stageDir)
	asrActiveTempPaths[cleanStage]++
	asrDirMu.Unlock()
	defer func() {
		_ = os.RemoveAll(stageDir)
		asrDirMu.Lock()
		if n := asrActiveTempPaths[cleanStage]; n > 1 {
			asrActiveTempPaths[cleanStage] = n - 1
		} else {
			delete(asrActiveTempPaths, cleanStage)
		}
		asrDirMu.Unlock()
	}()

	const maxArchiveBytes = 512 << 20
	// Report real download progress while the archive streams in: bzip2 only
	// yields decompressed bytes, so an unwrapped body would leave the UI frozen
	// at the initial 0% until extraction starts.
	progressBody := &asrDownloadProgressReader{
		reader:     io.LimitReader(resp.Body, maxArchiveBytes+1),
		report:     report,
		fileName:   name,
		totalBytes: max(0, resp.ContentLength),
	}
	bzr := bzip2.NewReader(progressBody)
	// Enforce maxArchiveBytes across ALL decompressed bytes (including headers, regular files,
	// skipped TAR payloads, and post-TAR trailing blocks).
	countedBZR := &limitedDecompressReader{r: bzr, limit: maxArchiveBytes}
	if err := extractASRTar(countedBZR, stageDir, maxArchiveBytes); err != nil {
		return "", err
	}
	// Drain the underlying bzip2 stream through countedBZR past TAR's zero-block EOF marker
	// so truncated, CRC-corrupt, or oversized streams are always rejected before activation.
	if _, drainErr := io.Copy(io.Discard, countedBZR); drainErr != nil {
		return "", fmt.Errorf("模型归档完整性校验失败：%w", drainErr)
	}
	// Also verify the underlying HTTP response body reached true EOF.
	var extra [1]byte
	if n, bodyErr := resp.Body.Read(extra[:]); bodyErr != nil && !errors.Is(bodyErr, io.EOF) {
		return "", fmt.Errorf("下载模型归档未完整结束：%w", source.ScrubURLError(bodyErr))
	} else if n > 0 {
		return "", errors.New("模型归档尾部包含多余数据或超出大小限制")
	}

	progressBody.flush(false)
	finished := ASRDownloadProgress{
		Status: ASRStatusExtracting, Fraction: 1,
		BytesDone: progressBody.read, BytesTotal: progressBody.totalBytes,
	}
	report(finished)

	entries, err := finalizeASRStage(stageDir, spec.ID)
	if err != nil {
		return "", err
	}
	// A cancellation can arrive while extraction/validation runs, after the
	// last byte was downloaded. Do not publish the validated stage in that
	// case: the deferred cleanup removes it and no model is installed.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := publishASRStage(targetDir, stageDir, entries); err != nil {
		return "", err
	}
	finished.Status = ASRStatusInstalled
	report(finished)
	return targetDir, nil
}

// extractASRTar writes each regular file once into a private staging directory.
// The caller bounds the entire decompressed stream, including trailing data.
func extractASRTar(src io.Reader, stageDir string, maxArchiveBytes int64) error {
	tr := tar.NewReader(src)
	var written int64
	archiveEntries := 0
	dirs := make(map[string]struct{})
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("解压模型归档失败：%w", err)
		}
		// Refuse an over-limit entry before it can create a file or directory.
		archiveEntries++
		if archiveEntries > maxASRArchiveEntries {
			return fmt.Errorf("模型归档条目过多（上限 %d）", maxASRArchiveEntries)
		}
		// Only plain files and directories may appear. tar.Reader hides PAX and
		// GNU long-name meta records itself, so anything else that surfaces here
		// — a symlink, hardlink, FIFO, device node or an unknown vendor type —
		// is rejected explicitly rather than silently skipped, which is what let
		// a hostile archive pass validation with a payload it never extracted.
		if !asrArchiveTypeAllowed(hdr.Typeflag) {
			return fmt.Errorf("模型归档包含不支持的文件类型 %q：%s", hdr.Typeflag, hdr.Name)
		}
		for key := range hdr.PAXRecords {
			if strings.HasPrefix(key, "GNU.sparse.") {
				return fmt.Errorf("模型归档包含不支持的稀疏文件：%s", hdr.Name)
			}
		}
		kind := hdr.Typeflag
		if kind != tar.TypeReg && kind != tar.TypeRegA && kind != tar.TypeDir {
			continue // TAR metadata has no destination on disk.
		}
		name, ok := asrArchivePath(hdr.Name)
		if !ok {
			return errors.New("模型归档包含非法路径")
		}
		relative := path.Clean(name)
		dest := filepath.Join(stageDir, filepath.FromSlash(relative))
		switch kind {
		case tar.TypeDir:
			if err := countASRStageDirs(dirs, relative); err != nil {
				return err
			}
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if relative == "." {
				return errors.New("模型归档包含非法路径")
			}
			if err := countASRStageDirs(dirs, path.Dir(relative)); err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
			if err != nil {
				return err
			}
			n, cpErr := io.Copy(f, io.LimitReader(tr, maxArchiveBytes-written))
			closeErr := f.Close()
			written += n
			if cpErr != nil {
				return cpErr
			}
			if closeErr != nil {
				return closeErr
			}
			if n != hdr.Size {
				return errors.New("模型归档内容不完整或超出大小限制")
			}
		}
	}
	return nil
}

// finalizeASRStage nests flat punctuation archives, records verified file
// sizes, and validates that the staged model is complete. It returns the
// top-level entries that publishASRStage should move into the model root.
func finalizeASRStage(stageDir, specID string) ([]os.DirEntry, error) {
	specID = strings.TrimSpace(specID)
	// Punctuation archives ship their weights and tokens at the archive root.
	// Nest them under the canonical model directory so a flat archive never
	// scatters model files directly into the ASR model root, where deletion
	// cannot tell them apart from other models.
	if strings.EqualFold(specID, punctuationModelID) {
		if err := nestPunctuationStage(stageDir); err != nil {
			return nil, err
		}
	}

	// Record verified extracted file sizes before validating and atomically publishing.
	stagedEntries, err := os.ReadDir(stageDir)
	if err != nil {
		return nil, err
	}
	if len(stagedEntries) == 0 {
		return nil, errors.New("模型归档为空")
	}
	// The stage must contain exactly the entry (or entries) that belong to this
	// model spec — nothing else. Enforcing that boundary here, before the
	// complete-marker write and before publishASRStage, is what stops one
	// archive from overwriting a sibling model, its .active pointer, or a
	// versioned directory it has no business touching.
	if bErr := validateASRStageBoundary(stageDir, specID, stagedEntries); bErr != nil {
		return nil, bErr
	}
	for _, entry := range stagedEntries {
		if entry.IsDir() {
			if mErr := writeASRCompleteMarker(filepath.Join(stageDir, entry.Name())); mErr != nil {
				return nil, fmt.Errorf("写入模型校验标记失败：%w", mErr)
			}
		}
	}

	// Validate that the staged download contains the expected complete model files before publishing.
	validated := false
	for _, m := range builtinASRModels {
		if strings.EqualFold(m.id, specID) {
			if _, _, vErr := m.sherpaFiles(stageDir); vErr != nil {
				return nil, fmt.Errorf("模型归档缺少必要文件：%w", vErr)
			}
			// Normalize accepted short-ID archives before publishing. Both
			// spellings must update the same active pointer on reinstall.
			if stagedEntries[0].Name() == m.id && m.directory != m.id {
				if err := os.Rename(filepath.Join(stageDir, m.id), filepath.Join(stageDir, m.directory)); err != nil {
					return nil, err
				}
				return os.ReadDir(stageDir)
			}
			validated = true
			break
		}
	}
	if !validated && strings.EqualFold(specID, punctuationModelID) {
		// The punctuation model is not part of builtinASRModels, so validate its
		// staged CT-transformer weights and vocabulary explicitly.
		_, _, _, ok := punctuationFilesIn(filepath.Join(stageDir, punctuationModelDirectory))
		if !ok {
			_, _, _, ok = punctuationFilesIn(stageDir)
		}
		if !ok {
			return nil, fmt.Errorf("模型归档缺少必要文件：%w", ErrPunctuationModelMissing)
		}
	}
	return stagedEntries, nil
}

// expectedASRStageNames returns the exact top-level names a validated staging
// directory may contain for specID. An empty result means the spec is not one
// this package can name, and validateASRStageBoundary then only accepts a stage
// that cannot overwrite any catalog model.
func expectedASRStageNames(specID string) []string {
	id := strings.TrimSpace(specID)
	if strings.EqualFold(id, punctuationModelID) {
		// nestPunctuationStage has already folded the archive into the canonical
		// directory; the id spelling is what older archives extract to.
		return []string{punctuationModelDirectory, punctuationModelID}
	}
	for _, m := range builtinASRModels {
		if strings.EqualFold(m.id, id) {
			return []string{m.directory, m.id}
		}
	}
	return nil
}

// asrStageNameOwnedByCatalog includes the directory and flat weight names
// each catalog model can resolve. Case variants can alias those paths on disk.
func asrStageNameOwnedByCatalog(name string) bool {
	if strings.EqualFold(name, punctuationModelDirectory) || strings.EqualFold(name, punctuationModelID) {
		return true
	}
	for _, m := range builtinASRModels {
		if strings.EqualFold(name, m.directory) || strings.EqualFold(name, m.id) {
			return true
		}
		for _, weight := range flatASRWhisperNames(m.id) {
			if strings.EqualFold(name, weight) {
				return true
			}
		}
	}
	return false
}

func flatASRWhisperNames(id string) []string {
	switch strings.ToLower(filepath.Ext(id)) {
	case ".bin", ".pt":
		return []string{id}
	default:
		return []string{id + ".bin", "ggml-" + id + ".bin", id + ".pt"}
	}
}

func asrStageNameAllowed(name string) bool {
	if _, ok := asrArchivePath(name); !ok || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return false
	}
	lower := strings.ToLower(name)
	if strings.Contains(lower, ".active") || strings.Contains(lower, ".tmp-") || strings.Contains(lower, asrDeletePendingMarker) {
		return false
	}
	if i := strings.LastIndex(lower, ".v"); i >= 0 && i+2 < len(lower) {
		_, err := strconv.ParseInt(lower[i+2:], 10, 64)
		return err != nil
	}
	return true
}

// validateASRStageBoundary requires a single catalog directory or one flat
// Whisper weight whose filename belongs to the requested model.
func validateASRStageBoundary(stageDir, specID string, entries []os.DirEntry) error {
	id := strings.TrimSpace(specID)
	if !asrStageNameAllowed(id) || strings.Contains(id, "..") {
		return fmt.Errorf("invalid ASR model ID: %q", specID)
	}
	if len(entries) != 1 {
		return errors.New("模型归档必须包含一个顶层模型条目")
	}
	name := entries[0].Name()
	if !asrStageNameAllowed(name) {
		return fmt.Errorf("模型归档包含非法的顶层条目：%q", name)
	}
	info, err := os.Lstat(filepath.Join(stageDir, name))
	if err != nil {
		return fmt.Errorf("读取模型归档条目失败：%w", err)
	}
	allowed := expectedASRStageNames(id)
	if info.IsDir() && slices.Contains(allowed, name) {
		return nil
	}
	if len(allowed) == 0 && info.Mode().IsRegular() && info.Size() > 0 &&
		slices.Contains(flatASRWhisperNames(id), name) && !asrStageNameOwnedByCatalog(name) {
		return nil
	}
	return fmt.Errorf("模型归档包含不属于该模型的顶层条目：%q", name)
}

// asrPlainBaseName reports whether name is a single path component that can be
// safely re-joined to the model root stored in a transaction record.
func asrPlainBaseName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		filepath.Base(name) == name && !strings.ContainsAny(name, `/\`) &&
		!strings.ContainsRune(name, 0)
}

// asrFlatTxRecord is the crash-recovery journal for one flat-weight
// replacement. It is written into the model root before the queued sidecar is
// parked, so a process exit after parking but before the weight rename is
// recoverable: the next sweep restores the exact original marker bytes. A
// record that survives the committed phase retries the parked-marker cleanup.
type asrFlatTxRecord struct {
	Version         int    `json:"version"`
	Phase           string `json:"phase"`
	Target          string `json:"target"`
	Parked          string `json:"parked,omitempty"`
	OriginalSidecar string `json:"original_sidecar,omitempty"`
	// OriginalSidecarPresent records that a marker was parked even when its
	// exact bytes are empty. A valid legacy marker is a zero-byte file, so
	// testing len(OriginalSidecar) alone loses it on crash recovery.
	OriginalSidecarPresent bool   `json:"original_sidecar_present,omitempty"`
	Size                   int64  `json:"size"`
	ModTime                int64  `json:"mtime"`
	Mode                   uint32 `json:"mode"`
	SHA256                 string `json:"sha256"`
	// FileID is the OS-level "<volume>:<index>" identity of the queued weight
	// captured before the replacement. It is what lets crash recovery tell a
	// reinstallation with identical bytes, mode and mtime apart from the
	// occupant the journal describes.
	FileID string `json:"fileid,omitempty"`
}

var errASRFlatTxCorrupt = errors.New("flat-weight transaction record is corrupt")

func (r asrFlatTxRecord) identity() (asrWeightIdentity, bool) {
	if r.SHA256 == "" {
		return asrWeightIdentity{}, false
	}
	decoded, err := hex.DecodeString(r.SHA256)
	if err != nil || len(decoded) != sha256.Size {
		return asrWeightIdentity{}, false
	}
	var id asrWeightIdentity
	id.size, id.modTime, id.mode = r.Size, r.ModTime, r.Mode
	copy(id.sha256[:], decoded)
	if r.FileID != "" {
		fileID, ok := parseASRFileIdentity(r.FileID)
		if !ok {
			return asrWeightIdentity{}, false
		}
		id.fileID = fileID
	}
	return id, true
}

func newASRFlatTxPath(dir string) string {
	for range 16 {
		path := filepath.Join(dir, fmt.Sprintf("%s%d-%d.json", asrFlatTxPrefix, os.Getpid(), asrReapSeq.Add(1)))
		if !pathExistsLstat(path) {
			return path
		}
	}
	return ""
}

func writeASRFlatTxRecordAt(path string, record asrFlatTxRecord) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := fileops.Replace(tmp, path); err != nil {
		_ = asrRemoveFn(tmp)
		return err
	}
	return nil
}

func readASRFlatTxRecord(path string) (asrFlatTxRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return asrFlatTxRecord{}, err
	}
	var record asrFlatTxRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return asrFlatTxRecord{}, errASRFlatTxCorrupt
	}
	if record.Version != asrFlatTxVersion {
		return asrFlatTxRecord{}, errASRFlatTxCorrupt
	}
	if record.Phase != asrFlatTxPhaseParking && record.Phase != asrFlatTxPhaseCommitted {
		return asrFlatTxRecord{}, errASRFlatTxCorrupt
	}
	if !asrPlainBaseName(record.Target) {
		return asrFlatTxRecord{}, errASRFlatTxCorrupt
	}
	if record.Parked != "" &&
		(!asrPlainBaseName(record.Parked) || !strings.HasPrefix(record.Parked, asrVerifyPrefix)) {
		return asrFlatTxRecord{}, errASRFlatTxCorrupt
	}
	if record.Size < 0 {
		return asrFlatTxRecord{}, errASRFlatTxCorrupt
	}
	if record.SHA256 != "" {
		if decoded, decodeErr := hex.DecodeString(record.SHA256); decodeErr != nil || len(decoded) != sha256.Size {
			return asrFlatTxRecord{}, errASRFlatTxCorrupt
		}
	}
	if record.FileID != "" {
		if _, fileIDErr := parseASRFileIdentity(record.FileID); !fileIDErr {
			return asrFlatTxRecord{}, errASRFlatTxCorrupt
		}
	}
	return record, nil
}

// removeASRFlatTxArtifactsLocked deletes a transaction's parked marker and
// then its record. Callers must hold the model-root OS lock. The record is
// retained until the parked marker is actually gone (or confirmed absent), so a
// later reconcile retries instead of leaking an orphaned marker that every
// sweep has to skip. It reports whether the record was fully cleaned up.
func removeASRFlatTxArtifactsLocked(parked, txPath string) bool {
	if parked != "" {
		if rmErr := asrRemoveFn(parked); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && pathExistsLstat(parked) {
			return false
		}
	}
	if txPath != "" {
		if rmErr := asrRemoveFn(txPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && pathExistsLstat(txPath) {
			return false
		}
	}
	return true
}

// reconcileASRFlatTransactionsLocked recovers abandoned flat-weight replacement
// journals. Callers must hold the cross-process model-root lock and asrDirMu.
func reconcileASRFlatTransactionsLocked(modelRoot string) {
	entries, err := os.ReadDir(modelRoot)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, asrFlatTxPrefix) || !strings.HasSuffix(name, ".json") {
			continue
		}
		txPath := filepath.Join(modelRoot, name)
		record, err := readASRFlatTxRecord(txPath)
		if err != nil {
			// A corrupt record can never authorize a deletion; leave it alone
			// instead of acting on partial data.
			continue
		}
		target := filepath.Join(modelRoot, record.Target)
		var parked string
		if record.Parked != "" {
			parked = filepath.Join(modelRoot, record.Parked)
		}
		if record.Phase == asrFlatTxPhaseCommitted {
			removeASRFlatTxArtifactsLocked(parked, txPath)
			continue
		}
		identity, hasIdentity := record.identity()
		if !hasIdentity {
			// The transaction never captured a live weight (it only parked an
			// orphan sidecar). There is no queued deletion to restore.
			removeASRFlatTxArtifactsLocked(parked, txPath)
			continue
		}
		matches, matchErr := identity.matches(target)
		switch {
		case matchErr == nil && matches:
			// The replacement never committed: the old weight is still live.
			// Restore the exact original marker bytes recorded before parking;
			// never re-stat the current path to synthesize a new identity. The
			// presence flag is authoritative because a valid legacy marker is a
			// zero-byte file whose bytes compare equal to "not recorded".
			sidecar := target + asrDeletePendingMarker
			present, sidecarErr := lstatASRDeletionMarker(sidecar)
			if sidecarErr != nil {
				// A non-regular marker cannot be replaced safely; keep the
				// record and parked marker for a later retry.
				continue
			}
			if !present && (record.OriginalSidecarPresent || record.OriginalSidecar != "") {
				if restoreErr := asrFlatSidecarRestoreFn(sidecar, []byte(record.OriginalSidecar)); restoreErr != nil {
					continue // keep the record and parked marker for a retry
				}
			}
			removeASRFlatTxArtifactsLocked(parked, txPath)
		case errors.Is(matchErr, os.ErrNotExist):
			removeASRFlatTxArtifactsLocked(parked, txPath)
		case matchErr != nil:
			// The target cannot be verified right now; fail closed and retry.
			continue
		default:
			// The weight was already replaced, so the transaction committed:
			// clean up its parked marker and record.
			removeASRFlatTxArtifactsLocked(parked, txPath)
		}
	}
}

// reconcileASRFlatTransactions recovers abandoned flat-weight replacement
// journals under the same lock ordering as every other flat mutation. The
// model root is validated before the in-process mutex or the OS lock is taken,
// so journal recovery can never run against "" , "." or a filesystem root.
func reconcileASRFlatTransactions(modelsDir string) {
	root, ok := asrValidModelRoot(asrModelDir(modelsDir))
	if !ok {
		return
	}
	asrDirMu.Lock()
	_ = withASRFlatLock(root, func() error {
		reconcileASRFlatTransactionsLocked(root)
		return nil
	})
	asrDirMu.Unlock()
}

// retireASRGenerationLocked intentionally retires one superseded versioned
// generation that no user deletion queued. The directory must not be pinned or
// in use; it receives its own tombstone and then follows the verified
// vacate -> verify -> reap path. Callers must hold asrDirMu and the model-root
// OS lock, so the active-pointer decision that selected the keep set cannot
// interleave with another process publishing a new generation.
func retireASRGenerationLocked(dir string) {
	clean := canonicalPath(dir)
	if clean == "" || filepath.Dir(clean) == clean {
		return
	}
	if asrActiveTempPaths[clean] > 0 || isPathPinnedLocked(clean) {
		_ = markDeferredCleanupRootLocked(clean)
		return
	}
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		delete(asrDeferredCleanup, clean)
		return
	}
	if err != nil || !info.IsDir() {
		return
	}
	if isRegularFileLstat(filepath.Join(clean, asrDeletePendingMarker)) {
		// A user deletion already queued this generation: use the verified
		// directory path instead of overwriting its marker. The flat lock is
		// already held by the caller, so the flat deferred path (which would take
		// it again) must not be used here.
		reapPath, ok := vacateTombstonedASRPathLocked(clean)
		if !ok {
			if isRegularFileLstat(filepath.Join(clean, asrDeletePendingMarker)) {
				asrDeferredCleanup[clean] = true
			} else {
				delete(asrDeferredCleanup, clean)
			}
			return
		}
		reapASRDirLocked(reapPath)
		delete(asrDeferredCleanup, clean)
		return
	}
	if err := writeTombstoneFile(filepath.Join(clean, asrDeletePendingMarker)); err != nil {
		asrDeferredCleanup[clean] = true
		return
	}
	reapPath, ok := vacateTombstonedASRPathLocked(clean)
	if !ok {
		// The verified rename failed, or it found a replacement and restored
		// it. Keep the deferred entry only while the tombstone is still on the
		// live path.
		if isRegularFileLstat(filepath.Join(clean, asrDeletePendingMarker)) {
			asrDeferredCleanup[clean] = true
		} else {
			delete(asrDeferredCleanup, clean)
		}
		return
	}
	reapASRDirLocked(reapPath)
	delete(asrDeferredCleanup, clean)
}

// publishASRStage atomically moves validated staging entries into targetDir.
// A zero-gap replacement publishes into a sibling versioned directory and then
// flips the .active pointer in a single rename, so no observer ever sees a
// missing model.
func publishASRStage(targetDir, stageDir string, entries []os.DirEntry) error {
	// Publication takes the model-root OS lock and runs journal recovery. Both
	// are forbidden for "", "." and a filesystem root (including a symlink to
	// one), so validate the root before any mutex, lock or journal is touched.
	root, ok := asrValidModelRoot(targetDir)
	if !ok {
		return fmt.Errorf("invalid ASR model directory: %q", targetDir)
	}
	targetDir = root
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	for _, entry := range entries {
		src := filepath.Join(stageDir, entry.Name())
		dst := filepath.Join(targetDir, entry.Name())
		cleanDst := canonicalPath(dst)
		if !entry.IsDir() {
			// Whisper resolves its weight by filename and never reads an .active
			// pointer. A stale sidecar tombstone left by an earlier deletion
			// would make the next sweep delete the weight we are about to
			// publish, so move it out of the sweep namespace first. Publishing
			// while the tombstone survives is not allowed: the sweep cannot
			// distinguish the replacement weight from the one that was queued.
			//
			// Park + rename + rollback all run under the cross-process
			// model-root lock, so no other process can read the sidecar and
			// unlink the old weight between those steps. The exact sidecar
			// bytes and the old weight's strong identity are journaled first,
			// so a crash after parking is recovered by the next sweep or
			// publication.
			sidecar := dst + asrDeletePendingMarker
			parkedSidecar := ""
			txPath := ""
			attempted := false
			publishErr := withASRFlatLock(targetDir, func() error {
				attempted = true
				reconcileASRFlatTransactionsLocked(targetDir)

				originalSidecar, hasSidecar, sidecarErr := readASRFlatSidecarBytes(sidecar)
				if sidecarErr != nil {
					return fmt.Errorf("安装模型失败：无法读取旧的删除标记：%w", sidecarErr)
				}
				if hasSidecar {
					if _, state := parseASRWeightSidecarBytes(originalSidecar); state == asrWeightSidecarCorrupt {
						// An unparseable marker may describe a deletion this code
						// cannot reason about. Refuse to replace the weight
						// instead of parking a record we might restore wrongly.
						return errors.New("安装模型失败：旧的删除标记已损坏")
					}
					record := asrFlatTxRecord{
						Version:                asrFlatTxVersion,
						Phase:                  asrFlatTxPhaseParking,
						Target:                 entry.Name(),
						OriginalSidecar:        string(originalSidecar),
						OriginalSidecarPresent: true,
					}
					if targetInfo, statErr := os.Lstat(dst); statErr == nil && targetInfo.Mode().IsRegular() {
						identity, identityErr := newASRWeightIdentity(dst)
						if identityErr != nil {
							return fmt.Errorf("安装模型失败：无法校验旧权重：%w", identityErr)
						}
						record.Size = identity.size
						record.ModTime = identity.modTime
						record.Mode = identity.mode
						record.SHA256 = hex.EncodeToString(identity.sha256[:])
						record.FileID = encodeASRFileIdentity(identity.fileID)
					} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
						return fmt.Errorf("安装模型失败：无法读取旧权重：%w", statErr)
					}
					txPath = newASRFlatTxPath(targetDir)
					if txPath == "" {
						return errors.New("安装模型失败：无法创建替换事务记录")
					}
					parked := newASRVerifyFilePath(targetDir, asrDeletePendingMarker)
					if parked == "" {
						return errors.New("安装模型失败：无法创建删除标记回滚路径")
					}
					record.Parked = filepath.Base(parked)
					// The journal names the parked marker before the rename, so
					// a crash immediately after parking always leaves enough
					// information to restore or clean it up.
					if writeErr := writeASRFlatTxRecordAt(txPath, record); writeErr != nil {
						return fmt.Errorf("安装模型失败：无法写入替换事务记录：%w", writeErr)
					}
					if mvErr := asrPublishRenameFn(sidecar, parked); mvErr != nil {
						_ = asrRemoveFn(txPath)
						return fmt.Errorf("安装模型失败：无法移出旧的删除标记：%w", mvErr)
					}
					parkedSidecar = parked
				}
				if err := asrPublishRenameFn(src, dst); err != nil {
					origErr := fmt.Errorf("安装模型失败：%w", err)
					if parkedSidecar == "" {
						if txPath != "" {
							_ = asrRemoveFn(txPath)
						}
						return origErr
					}
					// Preserve the earlier pending deletion for the next sweep.
					if restoreErr := asrPublishRenameFn(parkedSidecar, sidecar); restoreErr == nil {
						removeASRFlatTxArtifactsLocked("", txPath)
						return origErr
					} else if recreateErr := asrFlatSidecarRestoreFn(sidecar, originalSidecar); recreateErr == nil {
						// The marker was recreated, so the live weight still
						// carries its queued deletion. The journal may only go
						// once the parked copy is really gone; otherwise a later
						// sweep would skip the orphan forever.
						removeASRFlatTxArtifactsLocked(parkedSidecar, txPath)
						return origErr
					} else {
						// Both rollback paths failed. The journal and the parked
						// record survive in the model root and the verification
						// namespace, so a later sweep can restore the exact
						// original marker without re-statting the target.
						return errors.Join(origErr, fmt.Errorf(
							"删除标记回滚失败，回滚记录保留在 %q：%w",
							parkedSidecar, errors.Join(restoreErr, recreateErr)))
					}
				}
				if txPath != "" {
					record := asrFlatTxRecord{
						Version: asrFlatTxVersion,
						Phase:   asrFlatTxPhaseCommitted,
						Target:  entry.Name(),
					}
					if parkedSidecar != "" {
						record.Parked = filepath.Base(parkedSidecar)
					}
					// A failed committed-phase write is safe: the parking
					// record plus the replacement identity makes reconcile
					// detect the committed replacement.
					_ = writeASRFlatTxRecordAt(txPath, record)
				}
				// The fresh weight is live. Cleanup runs while the model-root
				// lock is still held, through the same helper rollback uses; if
				// the parked marker cannot be removed the committed journal is
				// retained and the next reconcile retries it.
				removeASRFlatTxArtifactsLocked(parkedSidecar, txPath)
				// A fresh weight replaces whatever was scheduled for deletion, so
				// its stale tombstone and deferred cleanup must not mark it
				// uninstalled.
				delete(asrDeferredCleanup, cleanDst)
				return nil
			})
			if publishErr != nil {
				if !attempted {
					return fmt.Errorf("安装模型失败：无法获取模型目录锁：%w", publishErr)
				}
				return publishErr
			}
			continue
		}
		ptrPath := dst + ".active"
		// Reading the current pointer, moving the staged generation into the
		// model root, publishing the new pointer and pruning superseded
		// generations all happen under the model-root OS lock. Without it a
		// second publisher could switch .active to its own generation between
		// this publisher's read and prune, and the keep set computed from the
		// stale read would retire the generation .active now names.
		entryName := entry.Name()
		publishErr := withASRFlatLock(targetDir, func() error {
			var prevActiveDir string
			if b, rErr := os.ReadFile(ptrPath); rErr == nil {
				if name := strings.TrimSpace(string(b)); name != "" && !strings.ContainsAny(name, `/\`) {
					prevActiveDir = filepath.Join(targetDir, name)
				}
			}

			// If no live installation exists at dst or ptrPath yet, move directly into
			// dst. A fallback sweep that could not vacate dst counts as a live
			// occupant: it is about to delete dst outside the lock, so publishing
			// into it would let that sweep erase the fresh install. Fall back to the
			// versioned path in that case.
			_, dstErr := os.Stat(dst)
			if prevActiveDir == "" && errors.Is(dstErr, os.ErrNotExist) && asrActiveTempPaths[cleanDst] == 0 {
				if mvErr := asrPublishRenameFn(src, dst); mvErr != nil {
					return fmt.Errorf("安装模型失败：%w", mvErr)
				}
				// The path now holds a complete fresh install; drop any tombstone
				// bookkeeping that referred to the previous occupant.
				delete(asrDeferredCleanup, cleanDst)
				return nil
			}

			verName := fmt.Sprintf("%s.v%d", entryName, time.Now().UnixNano())
			verPath := filepath.Join(targetDir, verName)
			if mvErr := asrPublishRenameFn(src, verPath); mvErr != nil {
				return fmt.Errorf("安装模型失败：%w", mvErr)
			}
			tmpPtr := fmt.Sprintf("%s.tmp-%d", ptrPath, time.Now().UnixNano())
			if f, oErr := os.OpenFile(tmpPtr, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644); oErr != nil {
				_ = os.RemoveAll(verPath)
				return fmt.Errorf("写入模型指针失败：%w", oErr)
			} else {
				_, wErr := f.WriteString(verName + "\n")
				cErr := f.Close()
				if err := errors.Join(wErr, cErr); err != nil {
					_ = os.Remove(tmpPtr)
					_ = os.RemoveAll(verPath)
					return fmt.Errorf("写入模型指针失败：%w", err)
				}
			}
			if mvErr := fileops.Replace(tmpPtr, ptrPath); mvErr != nil {
				_ = os.Remove(tmpPtr)
				_ = os.RemoveAll(verPath)
				return fmt.Errorf("切换模型版本失败：%w", mvErr)
			}
			asrActivePointerPublishedFn(verPath)
			// Keep the immediately previous generation intact so already-resolved backends and
			// live sessions continue transcribing without missing-file errors; only prune
			// older-than-previous generations that are not pinned by any running session.
			keepPrev := prevActiveDir
			if keepPrev == "" && dstErr == nil {
				keepPrev = dst
			}
			cleanVerPath := canonicalPath(verPath)
			cleanKeepPrev := canonicalPath(keepPrev)
			if siblings, rErr := os.ReadDir(targetDir); rErr == nil {
				for _, sib := range siblings {
					name := sib.Name()
					if !sib.IsDir() || (name != entryName && !asrVersionName(name, entryName)) {
						continue
					}
					cand := canonicalPath(filepath.Join(targetDir, name))
					if cand == cleanVerPath || cand == cleanKeepPrev {
						continue
					}
					if isPathPinnedLocked(cand) {
						_ = markDeferredCleanupRootLocked(cand)
						continue
					}
					// Intentional generation pruning: an unmarked, unpinned
					// superseded generation gets its own tombstone and follows the
					// verified retirement path. removeDeferredPathLocked only
					// retires already-marked paths, which left old generations
					// leaking forever after three or more installs.
					retireASRGenerationLocked(cand)
				}
			}
			return nil
		})
		if publishErr != nil {
			return publishErr
		}
	}
	return nil
}

const (
	maxASRModelFileBytes  = 512 << 20
	maxASRModelTotalBytes = 1 << 30
)

// downloadASRModelFiles installs a multi-file model one file at a time. Each
// file lands in the staging directory, is optionally verified against its
// SHA-256 checksum, and the complete download is validated before publication.
func downloadASRModelFiles(ctx context.Context, client *http.Client, spec ASRModelSpec, modelDir string, report func(ASRDownloadProgress)) (string, error) {
	return downloadASRModelFilesWithLimit(ctx, client, spec, modelDir, maxASRModelTotalBytes, report)
}

func downloadASRModelFilesWithLimit(ctx context.Context, client *http.Client, spec ASRModelSpec, modelDir string, maxTotalBytes int64, report func(ASRDownloadProgress)) (string, error) {
	if len(spec.Files) > maxASRArchiveEntries {
		return "", fmt.Errorf("模型文件清单条目过多（上限 %d）", maxASRArchiveEntries)
	}
	targetDir := asrModelDir(modelDir)
	if targetDir == "" {
		return "", errors.New("无法确定 ASR 模型目录")
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", err
	}
	CleanupStaleASRTempDirs(targetDir)
	clientForURL, cleanup, err := asrDownloadClient(client)
	if err != nil {
		return "", err
	}
	defer cleanup()
	files := make([]ASRDownloadFile, 0, len(spec.Files))
	dirs := make(map[string]struct{})
	modelDirectory := ""
	for _, m := range builtinASRModels {
		if strings.EqualFold(m.id, strings.TrimSpace(spec.ID)) {
			modelDirectory = m.directory
			break
		}
	}
	for _, file := range spec.Files {
		relative, ok := cleanASRDownloadPath(file.RelativePath)
		// Normalize once: validation and http.NewRequestWithContext must see the
		// same spelling, or a URL with surrounding whitespace passes the trimmed
		// check and then fails when the request is built.
		file.URL = strings.TrimSpace(file.URL)
		if !ok || file.URL == "" {
			return "", fmt.Errorf("模型文件清单非法：%q", file.RelativePath)
		}
		// Catalog specs already root each file in the model directory; callers
		// that hand-write a manifest may omit it, so add it here.
		if modelDirectory != "" && !strings.HasPrefix(relative, modelDirectory+"/") &&
			!strings.HasPrefix(relative, strings.TrimSpace(spec.ID)+"/") {
			relative = modelDirectory + "/" + relative
		}
		if err := countASRStageDirs(dirs, path.Dir(relative)); err != nil {
			return "", err
		}
		file.RelativePath = relative
		if checkErr := checkASRDownloadURL(file.URL); checkErr != nil {
			return "", fmt.Errorf("模型文件下载地址不安全：%w", checkErr)
		}
		files = append(files, file)
	}
	if len(files) == 0 {
		return "", errors.New("模型缺少下载文件清单")
	}
	var totalBytes int64
	for _, file := range files {
		if file.Size <= 0 || file.Size > maxASRModelFileBytes {
			totalBytes = 0
			break
		}
		totalBytes += file.Size
	}

	asrDirMu.Lock()
	stageDir, err := os.MkdirTemp(targetDir, ".tmp-asr-stage-*")
	if err != nil {
		asrDirMu.Unlock()
		return "", fmt.Errorf("创建模型临时目录失败：%w", err)
	}
	cleanStage := canonicalPath(stageDir)
	asrActiveTempPaths[cleanStage]++
	asrDirMu.Unlock()
	defer func() {
		_ = os.RemoveAll(stageDir)
		asrDirMu.Lock()
		if n := asrActiveTempPaths[cleanStage]; n > 1 {
			asrActiveTempPaths[cleanStage] = n - 1
		} else {
			delete(asrActiveTempPaths, cleanStage)
		}
		asrDirMu.Unlock()
	}()

	report(ASRDownloadProgress{
		Status: ASRStatusDownloading, BytesTotal: totalBytes,
		FileName: filepath.Base(files[0].RelativePath),
	})
	var done int64
	for index, file := range files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		progress := asrFileProgress{
			totalBytes: totalBytes,
			offset:     done,
			index:      index,
			count:      len(files),
		}
		written, err := downloadASRModelFile(ctx, clientForURL, stageDir, file, min(maxASRModelFileBytes, maxTotalBytes-done), progress, report)
		if err != nil {
			return "", err
		}
		done += written
	}

	report(ASRDownloadProgress{
		Status: ASRStatusExtracting, Fraction: 1,
		BytesDone: done, BytesTotal: totalBytes,
	})
	entries, err := finalizeASRStage(stageDir, spec.ID)
	if err != nil {
		return "", err
	}
	// Cancellation during extraction or stage validation must abort the
	// installation too: the last file has landed, but the caller no longer
	// wants it. The deferred cleanup removes the staging directory.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := publishASRStage(targetDir, stageDir, entries); err != nil {
		return "", err
	}
	report(ASRDownloadProgress{Status: ASRStatusInstalled, Fraction: 1, BytesDone: done, BytesTotal: totalBytes})
	return targetDir, nil
}

// asrFileProgress describes where one file sits in the manifest download.
type asrFileProgress struct {
	totalBytes int64
	offset     int64
	index      int
	count      int
}

// downloadASRModelFile streams one manifest file into the staging directory and
// returns the number of bytes written.
func downloadASRModelFile(ctx context.Context, clientForURL func(*url.URL) *http.Client, stageDir string, file ASRDownloadFile, limit int64, progress asrFileProgress, report func(ASRDownloadProgress)) (int64, error) {
	dest := filepath.Join(stageDir, filepath.FromSlash(file.RelativePath))
	name := filepath.Base(dest)
	if file.Size > limit {
		return 0, fmt.Errorf("模型文件 %s 超出大小限制", name)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return 0, fmt.Errorf("下载模型文件 %s 失败：%w", name, source.ScrubURLError(err))
	}
	// Ask for raw bytes so Size (when provided) can be verified exactly.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := clientForURL(req.URL).Do(req)
	if err != nil {
		return 0, fmt.Errorf("下载模型文件 %s 失败：%w", name, source.ScrubURLError(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("下载模型文件 %s 失败：HTTP %d", name, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return 0, fmt.Errorf("模型文件 %s 超出大小限制", name)
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return 0, err
	}
	hasher := sha256.New()
	fallbackStart, fallbackEnd := asrFileFallback(progress.index, progress.count)
	fileTotalBytes := file.Size
	if fileTotalBytes <= 0 {
		fileTotalBytes = resp.ContentLength
	}
	reader := &asrDownloadProgressReader{
		reader: resp.Body, report: report, fileName: name,
		totalBytes: progress.totalBytes, offset: progress.offset,
		fileTotalBytes: fileTotalBytes, fallbackStart: fallbackStart, fallbackEnd: fallbackEnd,
	}
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(reader, limit))
	closeErr := out.Close()
	if copyErr == nil && written == limit {
		// Verify EOF without writing past the remaining staging budget.
		if _, err := io.CopyN(io.Discard, resp.Body, 1); err == nil {
			copyErr = errors.New("超出大小限制")
		} else if !errors.Is(err, io.EOF) {
			copyErr = err
		}
	}
	if copyErr != nil {
		_ = os.Remove(dest)
		return 0, fmt.Errorf("下载模型文件 %s 失败：%w", name, source.ScrubURLError(copyErr))
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return 0, closeErr
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".onnx", ".bin", ".pt":
		if written < minVerifiedModelWeightBytes {
			_ = os.Remove(dest)
			return 0, fmt.Errorf("模型权重文件 %s 不完整：收到 %d 字节，至少需要 %d 字节", name, written, minVerifiedModelWeightBytes)
		}
	}
	if file.Size > 0 && written != file.Size {
		_ = os.Remove(dest)
		return 0, fmt.Errorf("模型文件 %s 不完整：收到 %d 字节，期望 %d 字节", name, written, file.Size)
	}
	if want := strings.ToLower(strings.TrimSpace(file.SHA256)); want != "" {
		if got := hex.EncodeToString(hasher.Sum(nil)); got != want {
			_ = os.Remove(dest)
			return 0, fmt.Errorf("模型文件 %s 校验失败：SHA-256 不匹配", name)
		}
	}
	reader.flush(true)
	return written, nil
}

type asrDownloadProgressReader struct {
	reader         io.Reader
	report         func(ASRDownloadProgress)
	fileName       string
	totalBytes     int64
	offset         int64
	fileTotalBytes int64
	fallbackStart  float64
	fallbackEnd    float64
	read           int64
	lastReport     int64
	lastFraction   float64
}

func (r *asrDownloadProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.read += int64(n)
		if r.read-r.lastReport >= 256<<10 || err != nil {
			r.flush(false)
		}
	}
	return n, err
}

// flush reports the bytes read so far, so a short download that never reaches
// the report threshold still delivers its final progress instead of leaving the
// bar at the initial value.
func (r *asrDownloadProgressReader) flush(complete bool) {
	fraction := r.fraction(complete)
	if r.read == r.lastReport && fraction == r.lastFraction {
		return
	}
	r.lastReport = r.read
	r.lastFraction = fraction
	r.report(ASRDownloadProgress{
		Status:     ASRStatusDownloading,
		Fraction:   fraction,
		BytesDone:  r.offset + r.read,
		BytesTotal: r.totalBytes,
		FileName:   r.fileName,
	})
}

// fraction reports overall progress, preferring exact byte accounting and
// falling back to the file's slice of the manifest bar when no total is known.
func (r *asrDownloadProgressReader) fraction(complete bool) float64 {
	if r.totalBytes > 0 {
		return asrDownloadFraction(r.offset+r.read, r.totalBytes)
	}
	if complete {
		return r.fallbackEnd
	}
	// Without even a per-file length, report bytes during transfer and count
	// the file toward the fraction once it completes.
	fileFraction := asrDownloadFraction(r.read, r.fileTotalBytes)
	return min(r.fallbackStart+fileFraction*(r.fallbackEnd-r.fallbackStart), r.fallbackEnd)
}

func asrDownloadFraction(done, total int64) float64 {
	if total <= 0 {
		return 0
	}
	fraction := float64(done) / float64(total)
	return min(max(fraction, 0), 1)
}

// asrFileFallback places manifest file index out of count on the overall
// progress bar by returning the slice's endpoints, so a size-less
// manifest still yields a bar that advances one file at a time.
func asrFileFallback(index, count int) (start, end float64) {
	return asrDownloadFraction(int64(index), int64(count)), asrDownloadFraction(int64(index)+1, int64(count))
}

// cleanASRDownloadPath validates a slash-separated model-relative path so a
// manifest can never escape the staging directory.
func cleanASRDownloadPath(path string) (string, bool) {
	path, ok := asrArchivePath(path)
	if !ok {
		return "", false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return path, true
}

// asrArchivePath normalizes both separator styles and accepts TAR's optional "./" prefix and trailing slash.
// It rejects Windows stream syntax and components that Win32 may normalize.
func asrArchivePath(name string) (string, bool) {
	name = strings.ReplaceAll(name, `\`, "/")
	if !filepath.IsLocal(filepath.FromSlash(name)) || strings.ContainsAny(name, `:<>"|?*`) {
		return "", false
	}
	if strings.IndexFunc(name, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return "", false
	}
	for part := range strings.SplitSeq(name, "/") {
		if part == ".." || (part != "." && strings.TrimRight(part, ". ") != part) {
			return "", false
		}
	}
	return name, true
}

func (s *LiveASRSession) decodeAudio(ctx context.Context, cancelCapture context.CancelFunc, capture *audioCaptureReader, dir string, backend localASR, startOffset time.Duration, skipBytes int64) error {
	// Buffer one chunk. Finite media waits for the worker, while live media
	// replaces stale queued audio to keep captions close to live playback.
	type pcmChunk struct {
		data       []byte
		at         time.Time
		start, end time.Duration
	}
	chunks := make(chan pcmChunk, 1)
	workerErrCh := make(chan error, 1)
	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	var workerFailed atomic.Bool

	// Recycle PCM buffers instead of allocating a fresh 128-960 KiB slice for
	// every chunk. Two buffers cover the one queued chunk plus the chunk being
	// read; the worker returns a buffer as soon as the WAV file is written.
	chunkBytes := asrSampleRate * asrBytesPerSample * s.config.ChunkSeconds
	freeBuffers := make(chan []byte, 2)
	freeBuffers <- make([]byte, chunkBytes)
	freeBuffers <- make([]byte, chunkBytes)
	recycle := func(buf []byte) {
		if cap(buf) == 0 {
			return
		}
		select {
		case freeBuffers <- buf[:cap(buf)]:
		default:
		}
	}

	abortCapture := func() {
		if cancelCapture != nil {
			cancelCapture()
		}
		_ = capture.Close()
	}

	// Give translation its own cancellation lifetime so a clean audio EOF can
	// drain completed captions, while cancellation stops pending provider I/O.
	var translations chan captionTranslation
	var translationDone chan error
	translationCtx, cancelTranslations := context.WithCancel(ctx)
	defer cancelTranslations()
	if s.config.Translator != nil {
		translations = make(chan captionTranslation, 8)
		translationDone = make(chan error, 1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					cancelWorker()
					abortCapture()
					translationDone <- fmt.Errorf("translation worker panic: %v", r)
				} else {
					translationDone <- nil
				}
			}()
			s.translateCaptions(translationCtx, translations)
		}()
	}

	// failChunk records one skipped chunk and reports whether the session must
	// stop. A single bad chunk (a transient recognizer crash or a full disk
	// for one write) must not end a live session; only a run of them does.
	consecutiveFailures := 0
	failChunk := func(err error) bool {
		consecutiveFailures++
		if s.config.OnChunkError != nil {
			s.config.OnChunkError(err)
		}
		if consecutiveFailures < asrMaxConsecutiveChunkFailures {
			return false
		}
		workerFailed.Store(true)
		workerErrCh <- fmt.Errorf("ASR failed on %d consecutive audio chunks: %w", consecutiveFailures, err)
		abortCapture()
		return true
	}

	go func() {
		defer cancelWorker()
		defer func() {
			// A panic in the recognizer glue or a caller callback must end this
			// session with an error, not crash the whole application.
			if r := recover(); r != nil {
				workerFailed.Store(true)
				select {
				case workerErrCh <- fmt.Errorf("ASR worker panic: %v", r):
				default:
				}
				abortCapture()
			}
		}()
		wav := filepath.Join(dir, "chunk.wav")
		for {
			select {
			case <-workerCtx.Done():
				workerErrCh <- nil
				return
			case ch, ok := <-chunks:
				if !ok {
					workerErrCh <- nil
					return
				}
				if err := writeASRWAV(wav, ch.data); err != nil {
					recycle(ch.data)
					if failChunk(fmt.Errorf("write ASR audio chunk: %w", err)) {
						return
					}
					continue
				}
				// The WAV file owns the audio now; the read loop may reuse the
				// buffer while transcription runs.
				recycle(ch.data)
				text, err := backend.transcribe(workerCtx, wav)
				if err != nil {
					if workerCtx.Err() != nil {
						workerErrCh <- workerCtx.Err()
						return
					}
					if failChunk(err) {
						return
					}
					continue
				}
				consecutiveFailures = 0
				line := LiveSubtitleLine{Original: text, Final: true, Timestamp: ch.at, MediaStart: ch.start, MediaEnd: ch.end}
				if err := s.feedCaption(workerCtx, line, translations); err != nil {
					if workerCtx.Err() != nil {
						workerErrCh <- workerCtx.Err()
						return
					}
					if s.config.OnTranslationError != nil {
						s.config.OnTranslationError(err)
					}
				}
			}
		}
	}()

	finite := s.isFinite()
	mediaPos := max(0, startOffset)
	var readLoopErr error
capture:
	for {
		if workerFailed.Load() {
			break
		}
		if err := ctx.Err(); err != nil {
			readLoopErr = err
			break
		}
		var buf []byte
		select {
		case buf = <-freeBuffers:
		case <-workerCtx.Done():
			readLoopErr = workerCtx.Err()
			break capture
		}
		n, readErr := io.ReadFull(capture, buf)
		if workerFailed.Load() {
			break
		}
		if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
			readLoopErr = fmt.Errorf("read FFmpeg audio: %w", readErr)
			break
		}
		if n%asrBytesPerSample != 0 {
			readLoopErr = errors.New("FFmpeg returned a truncated PCM sample")
			break
		}
		if n > 0 && skipBytes > 0 {
			// Skip the leading samples before startOffset. The truncated seek
			// playlist starts FFmpeg on the enclosing segment, so these bytes
			// are exactly (startOffset - segment start) of decoded audio.
			if int64(n) <= skipBytes {
				skipBytes -= int64(n)
				recycle(buf)
				n = 0
			} else {
				drop := int(skipBytes)
				copy(buf, buf[drop:n])
				n -= drop
				skipBytes = 0
			}
		}
		if n > 0 {
			item := pcmChunk{data: buf[:n], at: time.Now()}
			if finite {
				item.start = mediaPos
				mediaPos += time.Duration(n/asrBytesPerSample) * time.Second / asrSampleRate
				item.end = mediaPos
				select {
				case chunks <- item:
					capture.delivered += int64(n)
				case <-workerCtx.Done():
					recycle(buf)
					readLoopErr = workerCtx.Err()
					break capture
				}
			} else {
				queued := false
				select {
				case chunks <- item:
					queued = true
				default:
					select {
					case dropped := <-chunks:
						recycle(dropped.data)
					default:
					}
					select {
					case chunks <- item:
						queued = true
					default:
						recycle(buf)
					}
				}
				if queued {
					capture.delivered += int64(n)
				}
			}
		}
		if readErr != nil {
			break
		}
	}
	if readLoopErr != nil && !workerFailed.Load() {
		cancelWorker()
	}
	close(chunks)
	workerErr := <-workerErrCh
	if translations != nil {
		if readLoopErr != nil || workerErr != nil {
			cancelTranslations()
		}
		close(translations)
		if err := <-translationDone; err != nil {
			return err
		}
	}
	if workerFailed.Load() && workerErr != nil {
		return workerErr
	}
	if readLoopErr != nil {
		return readLoopErr
	}
	return workerErr
}

func writeASRWAV(path string, pcm []byte) error {
	var header [44]byte
	copy(header[0:4], "RIFF")
	binary.LittleEndian.PutUint32(header[4:], uint32(len(pcm))+36)
	copy(header[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(header[16:], 16) // PCM format block length
	binary.LittleEndian.PutUint16(header[20:], 1)  // PCM format
	binary.LittleEndian.PutUint16(header[22:], 1)  // mono
	binary.LittleEndian.PutUint32(header[24:], asrSampleRate)
	binary.LittleEndian.PutUint32(header[28:], asrSampleRate*asrBytesPerSample)
	binary.LittleEndian.PutUint16(header[32:], asrBytesPerSample)
	binary.LittleEndian.PutUint16(header[34:], asrBytesPerSample*8)
	copy(header[36:40], "data")
	binary.LittleEndian.PutUint32(header[40:], uint32(len(pcm)))

	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(header[:])
	if err == nil {
		_, err = file.Write(pcm)
	}
	return errors.Join(err, file.Close())
}

func (b localASR) transcribe(ctx context.Context, wav string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	var args []string
	var outputFile string
	switch b.kind {
	case asrWhisperCLI:
		modelPath, err := narrowCLIPath(b.model)
		if err != nil {
			return "", fmt.Errorf("whisper-cli model path: %w", err)
		}
		wavPath, err := narrowCLIPath(wav)
		if err != nil {
			return "", fmt.Errorf("whisper-cli audio path: %w", err)
		}
		// The output file does not exist yet. Use the spelling of the WAV's
		// existing parent directory so an 8.3 alias works for the output too.
		outputFile = filepath.Join(filepath.Dir(wav), "transcript.txt")
		prefix := filepath.Join(filepath.Dir(wavPath), "transcript")
		args = []string{"-m", modelPath, "-l", b.language, "-f", wavPath, "-otxt", "-of", prefix, "-np"}
	case asrWhisper:
		outputFile = strings.TrimSuffix(wav, filepath.Ext(wav)) + ".txt"
		args = []string{wav, "--model", b.model, "--task", "transcribe", "--output_dir", filepath.Dir(wav), "--output_format", "txt", "--verbose", "False"}
		if b.language != "auto" {
			args = append(args, "--language", b.language)
		}
	case asrSherpa, asrSherpaOffline:
		wavPath, err := narrowCLIPath(wav)
		if err != nil {
			return "", fmt.Errorf("%s audio path: %w", b.kind, err)
		}
		args = append(slices.Clone(b.args), wavPath)
	default:
		args = append(slices.Clone(b.args), wav)
	}
	if outputFile != "" {
		if err := winproc.RetrySharingViolation(func() error { return os.Remove(outputFile) }); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("clear previous ASR transcript: %w", err)
		}
	}
	cmd, err := asrCommandContext(ctx, b.bin, args)
	if err != nil {
		return "", err
	}
	configureSubprocess(cmd)
	const maxOutput = 1 << 20
	stdout := limitedCommandOutput{limit: maxOutput}
	stderr := limitedCommandOutput{limit: maxOutput}
	if b.kind == asrSherpa || b.kind == asrSherpaOffline {
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
	}
	err = runSubprocess(cmd)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if stdout.overflow || stderr.overflow {
		return "", errors.New("ASR transcript exceeds the 1 MiB per-stream output limit")
	}
	if err != nil {
		return "", fmt.Errorf("%s failed to recognize audio; check the executable and model files: %w", b.kind, err)
	}
	if outputFile != "" {
		file, err := os.Open(outputFile)
		if err != nil {
			return "", fmt.Errorf("open ASR transcript: %w", err)
		}
		defer file.Close()
		data, err := readLimited(file, maxOutput)
		if err != nil {
			return "", fmt.Errorf("read ASR transcript: %w", err)
		}
		return oneLine(DecodeCaptionBytes(data)), nil
	}

	outputs := []*limitedCommandOutput{&stdout, &stderr}
	if b.kind == asrSherpa {
		outputs[0], outputs[1] = outputs[1], outputs[0]
	}
	for _, output := range outputs {
		for line := range strings.SplitSeq(output.String(), "\n") {
			// SHERPA_ONNX_LOGE prefixes the JSON with a source location.
			start := strings.IndexByte(line, '{')
			if start < 0 {
				continue
			}
			var result struct {
				Text *string `json:"text"`
			}
			if json.Unmarshal([]byte(line[start:]), &result) == nil && result.Text != nil {
				return oneLine(*result.Text), nil
			}
		}
	}
	return "", fmt.Errorf("%s did not return a recognizable ASR result", b.kind)
}
