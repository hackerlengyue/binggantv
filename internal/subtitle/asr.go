package subtitle

import (
	"archive/tar"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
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
	asrDirMu           sync.RWMutex
	asrPinnedDirs      = map[string]int{}
	asrDeferredCleanup = map[string]bool{}
	asrActiveTempPaths = map[string]int{}

	// Package-level hooks for deterministic hygiene/cleanup tests.
	asrStaleStageMaxAge = 30 * time.Minute
	asrNowFn            = time.Now
	asrRemoveFn         = os.Remove
	asrRemoveAllFn      = os.RemoveAll
	asrRenameFn         = os.Rename
)

// asrReapPrefix names the private sibling directories a sweep renames model
// paths into before deleting them outside asrDirMu.
const asrReapPrefix = ".kankan-asr-reap-"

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
	p = strings.TrimSpace(p)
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
	base, suffix, ok := strings.Cut(name, ".active.tmp-")
	if !ok || base == "" || suffix == "" {
		return false
	}
	for i := 0; i < len(suffix); i++ {
		if suffix[i] < '0' || suffix[i] > '9' {
			return false
		}
	}
	if base == punctuationModelDirectory || base == punctuationModelID {
		return true
	}
	for _, m := range builtinASRModels {
		if base == m.directory || base == m.id {
			return true
		}
	}
	return false
}

func isPathPinnedLocked(target string) bool {
	cleanTarget := canonicalPath(target)
	if cleanTarget == "" {
		return false
	}
	for pinned, count := range asrPinnedDirs {
		if count <= 0 {
			continue
		}
		cleanPinned := canonicalPath(pinned)
		if cleanPinned == cleanTarget || isSafeChildPath(cleanTarget, cleanPinned) {
			return true
		}
	}
	return false
}

func markDeferredCleanupLocked(cand string) {
	clean := canonicalPath(cand)
	if clean == "" {
		return
	}
	asrDeferredCleanup[clean] = true
	info, err := os.Lstat(clean)
	if err != nil {
		return
	}
	if info.Mode()&os.ModeSymlink != 0 {
		// Never follow a symlinked model path into its external target;
		// write a sibling sidecar tombstone instead.
		_ = writeTombstoneFile(clean + asrDeletePendingMarker)
		return
	}
	if info.IsDir() {
		_ = writeTombstoneFile(filepath.Join(clean, asrDeletePendingMarker))
	} else if info.Mode().IsRegular() {
		_ = writeTombstoneFile(clean + asrDeletePendingMarker)
	}
}

func hasDeletePendingMarker(path string) bool {
	if path == "" {
		return false
	}
	clean := canonicalPath(path)
	info, err := os.Lstat(clean)
	if err != nil {
		return false
	}
	if info.IsDir() {
		return isRegularFileLstat(filepath.Join(clean, asrDeletePendingMarker))
	}
	if isRegularFileLstat(clean + asrDeletePendingMarker) {
		return true
	}
	parent := filepath.Dir(clean)
	if parent != "" && parent != clean {
		if isRegularFileLstat(filepath.Join(parent, asrDeletePendingMarker)) {
			return true
		}
		if isRegularFileLstat(parent + asrDeletePendingMarker) {
			return true
		}
	}
	return false
}

func removeDeferredPathLocked(target string) {
	clean := canonicalPath(target)
	if clean == "" {
		return
	}
	info, err := os.Lstat(clean)
	if errors.Is(err, os.ErrNotExist) {
		removeRegularFileIfPresent(clean + asrDeletePendingMarker)
		delete(asrDeferredCleanup, clean)
		return
	}
	if err != nil {
		asrDeferredCleanup[clean] = true
		return
	}
	if info.IsDir() {
		rmErr := removeTombstonedDir(clean)
		if (rmErr == nil || errors.Is(rmErr, os.ErrNotExist)) && !pathExistsLstat(clean) {
			removeRegularFileIfPresent(clean + asrDeletePendingMarker)
			delete(asrDeferredCleanup, clean)
			return
		}
		_ = writeTombstoneFile(filepath.Join(clean, asrDeletePendingMarker))
		asrDeferredCleanup[clean] = true
		return
	}
	if info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		rmErr := asrRemoveFn(clean)
		if (rmErr == nil || errors.Is(rmErr, os.ErrNotExist)) && !pathExistsLstat(clean) {
			removeRegularFileIfPresent(clean + asrDeletePendingMarker)
			delete(asrDeferredCleanup, clean)
			return
		}
		_ = writeTombstoneFile(clean + asrDeletePendingMarker)
		asrDeferredCleanup[clean] = true
	}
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

// asrCleanupPlan collects removal work found while holding asrDirMu. Tombstoned
// model directories are atomically renamed to private reap paths under the
// lock, so the recursive filesystem operations (WalkDir and RemoveAll) can run
// afterwards, outside the lock, without ever racing a concurrent reinstall.
type asrCleanupPlan struct {
	stages     []string
	reap       []string
	tombstoned []string
	marked     []string
}

func (p *asrCleanupPlan) markLocked(path string) {
	asrActiveTempPaths[path]++
	p.marked = append(p.marked, path)
}

func (p *asrCleanupPlan) run() {
	if p == nil || len(p.marked)+len(p.reap) == 0 {
		return
	}
	for _, cand := range p.stages {
		// Stage directories get unique MkdirTemp names, so a reinstall can
		// never race into one. They also must stay in place until the staleness
		// check below: another process may still be writing its fresh stage.
		if isStaleASRStageDir(cand) {
			_ = asrRemoveAllFn(cand)
		}
	}
	for _, cand := range p.reap {
		reapASRDir(cand)
	}
	for _, cand := range p.tombstoned {
		rmErr := removeTombstonedDir(cand)
		asrDirMu.Lock()
		if (rmErr == nil || errors.Is(rmErr, os.ErrNotExist)) && !pathExistsLstat(cand) {
			delete(asrDeferredCleanup, cand)
		} else {
			asrDeferredCleanup[cand] = true
		}
		asrDirMu.Unlock()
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
	asrDirMu.Lock()
	plan := collectStaleASRTempDirsLocked(modelsDir, sweepStages)
	asrDirMu.Unlock()
	plan.run()
}

func collectStaleASRTempDirsLocked(modelsDir string, sweepStages bool) *asrCleanupPlan {
	plan := &asrCleanupPlan{}
	rawBase := strings.TrimSpace(asrModelDir(modelsDir))
	if rawBase == "" {
		return plan
	}
	rawClean := filepath.Clean(rawBase)
	if rawClean == "." || rawClean == string(filepath.Separator) || filepath.Dir(rawClean) == rawClean {
		return plan
	}
	cleanBase := canonicalPath(rawClean)
	if cleanBase == "" || cleanBase == string(filepath.Separator) || filepath.Dir(cleanBase) == cleanBase {
		return plan
	}
	entries, err := os.ReadDir(cleanBase)
	if err != nil {
		return plan
	}
	for _, entry := range entries {
		name := entry.Name()
		cand := canonicalPath(filepath.Join(cleanBase, name))
		if !isSafeChildPath(cleanBase, cand) {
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
				_ = asrRemoveFn(cand)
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
			tInfo, tErr := os.Lstat(target)
			if errors.Is(tErr, os.ErrNotExist) {
				_ = asrRemoveFn(cand)
				delete(asrDeferredCleanup, target)
				continue
			}
			if tErr != nil || tInfo.IsDir() {
				continue
			}
			if tInfo.Mode().IsRegular() || tInfo.Mode()&os.ModeSymlink != 0 {
				rmErr := asrRemoveFn(target)
				if (rmErr == nil || errors.Is(rmErr, os.ErrNotExist)) && !pathExistsLstat(target) {
					_ = asrRemoveFn(cand)
					delete(asrDeferredCleanup, target)
				} else {
					asrDeferredCleanup[target] = true
				}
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
				if reapPath, ok := vacateASRPathLocked(cand); ok {
					plan.reap = append(plan.reap, reapPath)
					delete(asrDeferredCleanup, cand)
					continue
				}
				// The rename failed (for example a busy file on Windows), so
				// fall back to the original in-place removal outside the lock;
				// removeTombstonedDir preserves the tombstone on failure so the
				// next sweep retries.
				plan.markLocked(cand)
				plan.tombstoned = append(plan.tombstoned, cand)
			}
		}
	}
	return plan
}

func unpinASRModelDir(dir string) {
	if dir == "" {
		return
	}
	cleanDir := canonicalPath(dir)
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	if n := asrPinnedDirs[cleanDir]; n > 1 {
		asrPinnedDirs[cleanDir] = n - 1
		return
	}
	delete(asrPinnedDirs, cleanDir)
	var toRemove []string
	for deferred := range asrDeferredCleanup {
		cleanDeferred := canonicalPath(deferred)
		if (cleanDeferred == cleanDir || isSafeChildPath(cleanDeferred, cleanDir)) && !isPathPinnedLocked(cleanDeferred) {
			toRemove = append(toRemove, deferred)
		}
	}
	for _, deferred := range toRemove {
		removeDeferredPathLocked(deferred)
	}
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

func isDeferredCleanupPathLocked(path string) bool {
	if path == "" {
		return false
	}
	clean := canonicalPath(path)
	if asrDeferredCleanup[clean] {
		return true
	}
	for deferred := range asrDeferredCleanup {
		if isSafeChildPath(canonicalPath(deferred), clean) {
			return true
		}
	}
	return hasDeletePendingMarker(clean)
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
	return true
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

	rawBase := strings.TrimSpace(asrModelDir(modelDir))
	if rawBase == "" {
		return errors.New("cannot determine ASR model directory")
	}
	rawClean := filepath.Clean(rawBase)
	if rawClean == "." || rawClean == string(filepath.Separator) || filepath.Dir(rawClean) == rawClean {
		return fmt.Errorf("invalid ASR model directory: %q", rawBase)
	}
	cleanBase := canonicalPath(rawClean)
	if cleanBase == "" || cleanBase == string(filepath.Separator) || filepath.Dir(cleanBase) == cleanBase {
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

	ptrPath := filepath.Join(cleanBase, model.directory+".active")
	if isSafeChildPath(cleanBase, ptrPath) {
		if err := winproc.RetrySharingViolation(func() error { return os.Remove(ptrPath) }); err != nil && !errors.Is(err, os.ErrNotExist) {
			asrDirMu.Unlock()
			return fmt.Errorf("remove ASR model pointer %q: %w", ptrPath, err)
		}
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

	var firstErr error
	var reaps []string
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
			markDeferredCleanupLocked(cand)
			continue
		}
		if info.IsDir() {
			// Vacate the live path under the lock and delete the private path
			// afterwards: a concurrent download may reinstall to the same
			// directory name the instant the lock is released.
			if reapPath, ok := vacateASRPathLocked(cand); ok {
				reaps = append(reaps, reapPath)
				delete(asrDeferredCleanup, cand)
				continue
			}
		}
		var rmErr error
		if info.IsDir() {
			rmErr = removeTombstonedDir(cand)
		} else {
			rmErr = asrRemoveFn(cand)
		}
		if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			if pathExistsLstat(cand) {
				markDeferredCleanupLocked(cand)
			}
			if firstErr == nil {
				firstErr = fmt.Errorf("remove ASR model path %q: %w", cand, rmErr)
			}
		} else if !pathExistsLstat(cand) {
			removeRegularFileIfPresent(cand + asrDeletePendingMarker)
			delete(asrDeferredCleanup, cand)
		}
	}
	asrDirMu.Unlock()
	for _, reapPath := range reaps {
		reapASRDir(reapPath)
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
		path, _, err := model.sherpaFiles(modelDir)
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
	if modelDir != "" {
		return modelDir
	}
	if dir := os.Getenv("KANKAN_ASR_MODEL_DIR"); dir != "" {
		return dir
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "kankan", "asr-models")
	}
	return ""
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
	ModelDir           string
	ModelID            string // a built-in ID, a local model name, or a Whisper model file
	StreamURL          string
	IsFinite           bool          // pace audio capture and preserve every chunk for finite media
	StartOffset        time.Duration // seek to this position before capturing audio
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
	if b.modelDir != "" {
		dir := canonicalPath(b.modelDir)
		asrPinnedDirs[dir]++
		return b, func() { unpinASRModelDir(dir) }, nil
	}
	return b, func() {}, nil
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
		modelPath, flags, err := model.sherpaFiles(dir)
		if err == nil && isDeferredCleanupPathLocked(modelPath) {
			modelPath, flags, err = "", nil, fmt.Errorf("model %s is scheduled for deletion", model.id)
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
				return localASR{kind: kind, bin: bin, args: flags, modelDir: modelPath}, nil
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

func regularWeightFile(dir, path string) bool {
	return weightFileMatches(readASRCompleteSizes(dir), path)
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

func (m asrModel) sherpaFiles(dir string) (string, []string, error) {
	if dir == "" {
		return "", nil, fmt.Errorf("%w: set the ASR model directory", ErrASRModelDirMissing)
	}
	path, entries, err := m.readInstallDir(dir, m.directory)
	if errors.Is(err, os.ErrNotExist) {
		path, entries, err = m.readInstallDir(dir, m.id)
	}
	if err != nil {
		return "", nil, fmt.Errorf("%w: cannot read model directory %q: %w", ErrASRModelDirMissing, path, err)
	}
	tokens := filepath.Join(path, "tokens.txt")
	if !regularModelFile(tokens) {
		return "", nil, fmt.Errorf("%w: missing tokens.txt in %q", ErrASRTokensMissing, path)
	}
	sizes := readASRCompleteSizes(path)
	args := []string{"--tokens=" + tokens, "--num-threads=2"}
	if m.ctcFlag != "" {
		for _, name := range []string{"model.int8.onnx", "model.onnx"} {
			if file := filepath.Join(path, name); weightFileMatches(sizes, file) {
				return path, append(args, "--"+m.ctcFlag+"="+file), nil
			}
		}
		return "", nil, fmt.Errorf("%w: missing or incomplete CTC ONNX model in %q", ErrASRMissingModelFiles, path)
	}
	for _, role := range []string{"encoder", "decoder", "joiner"} {
		var candidates []string
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasSuffix(name, ".onnx") && (strings.HasPrefix(name, role+"-") || strings.HasPrefix(name, role+".")) &&
				weightFileMatches(sizes, filepath.Join(path, name)) {
				candidates = append(candidates, name)
			}
		}
		if len(candidates) == 0 {
			return "", nil, fmt.Errorf("%w: missing or incomplete %s ONNX model in %q", ErrASRMissingModelFiles, role, path)
		}
		chosen := candidates[0]
		if i := slices.IndexFunc(candidates, func(name string) bool { return strings.HasSuffix(name, ".int8.onnx") }); i >= 0 {
			chosen = candidates[i]
		}
		args = append(args, "--"+role+"="+filepath.Join(path, chosen))
	}
	return path, args, nil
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
	isLocal := isLocalASRInput(s.config.StreamURL)
	isHTTP := isHTTPMediaInput(trimmedURL)
	if p := strings.TrimSpace(s.config.ProxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return fmt.Errorf("invalid ASR proxy: %w", pErr)
		}
		return errors.New("proxy routing is not supported for non-HTTP ASR streams")
	}
	useProxyUpstream := isHTTP && subtitleHTTPInputNeedsProxy(trimmedURL, s.config.Headers)
	retryable, err := s.runAudioCapture(ctx, bin, trimmedURL, dir, args, backend, isHTTP, useProxyUpstream)
	if retryable && isHTTP && !useProxyUpstream && ctx.Err() == nil {
		_, err = s.runAudioCapture(ctx, bin, trimmedURL, dir, args, backend, true, true)
	}
	return err
}

// runAudioCapture reports whether FFmpeg exited before supplying any PCM.
func (s *LiveASRSession) runAudioCapture(ctx context.Context, bin, streamURL, dir string, args []string, backend localASR, isHTTP, useProxyUpstream bool) (bool, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if useProxyUpstream {
		localURL, stopProxy, sErr := source.StartSameOriginHTTPProxyWithOptions(runCtx, streamURL, source.SameOriginProxyOptions{
			UserAgent: s.config.UserAgent, Headers: s.config.Headers,
			ProxyURL: s.config.ProxyURL, DisableSystemProxy: s.config.DisableSystemProxy,
		})
		if sErr != nil {
			return false, fmt.Errorf("start same-origin ASR proxy: %w", sErr)
		}
		defer stopProxy()
		args = s.appendAudioCaptureInput([]string{"-nostdin", "-v", "error"}, localURL)
	}
	cmd := exec.CommandContext(runCtx, bin, args...)
	configureSubprocess(cmd)
	env, cleanupProxy, pErr := source.MediaSubprocessProxyEnv(os.Environ(), streamURL, s.config.ProxyURL, isHTTP, s.config.DisableSystemProxy, useProxyUpstream)
	if pErr != nil {
		return false, fmt.Errorf("invalid ASR proxy: %w", pErr)
	}
	defer cleanupProxy()
	cmd.Env = env
	stderrTail, stderrPipe, err := newStderrTail(cmd)
	if err != nil {
		return false, fmt.Errorf("start FFmpeg audio capture: %w", err)
	}
	capturePipe, err := startCapturedStdout(cmd)
	stderrPipe.started()
	if err != nil {
		stderrPipe.finish()
		return false, fmt.Errorf("start FFmpeg audio capture: %w", err)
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
	decodeErr := s.decodeAudio(runCtx, cancel, capture, dir, backend)
	if decodeErr != nil {
		cancel()
	}
	// The helper is reaped concurrently; finish returns as soon as it exited and
	// its leftover process group was terminated (see capturedStdout), so a
	// descendant holding stdout cannot stall capture until the context expires.
	waitErr := capturePipe.finish()
	stderrPipe.finish() // flush what FFmpeg wrote before it exited
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if stalled.Load() {
		// Retry through the proxy path only if the stream never produced audio,
		// matching the exit-before-PCM rule below.
		return !capture.receivedAudio, withFFmpegStderr(
			fmt.Errorf("%w: no PCM data for %s", ErrASRCaptureStalled, asrCaptureStallTimeout),
			stderrTail, streamURL, s.config.Headers)
	}
	if decodeErr != nil {
		return false, decodeErr
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		return !capture.receivedAudio && errors.As(waitErr, &exitErr), withFFmpegStderr(
			fmt.Errorf("FFmpeg audio capture: %w", waitErr), stderrTail, streamURL, s.config.Headers)
	}
	return false, nil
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
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	tail := &tailBuffer{limit: asrFFmpegStderrTail}
	p := &stderrTailPipe{read: pr, write: pw, done: make(chan struct{})}
	cmd.Stderr = pw
	go func() {
		defer close(p.done)
		_, _ = io.Copy(tail, pr)
	}()
	return tail, p, nil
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
	if err == nil || tail == nil {
		return err
	}
	if detail := ffmpegFailureDetail(tail.String(), streamURL, headers); detail != "" {
		return fmt.Errorf("%w: %s", err, detail)
	}
	return err
}

func (s *LiveASRSession) audioCaptureArgs() ([]string, error) {
	config := s.config
	input, err := validatedFFmpegMediaInput(config.StreamURL)
	if err != nil {
		return nil, fmt.Errorf("invalid ASR media input: %w", err)
	}
	args := []string{"-nostdin", "-v", "error"}
	if isHTTPMediaInput(config.StreamURL) {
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
	return s.appendAudioCaptureInput(args, input), nil
}

func (s *LiveASRSession) appendAudioCaptureInput(args []string, input string) []string {
	tail := make([]string, 0, len(args)+16)
	if s.isFinite() {
		tail = append(tail, "-re")
	}
	if s.config.StartOffset > 0 {
		tail = append(tail, "-ss", fmt.Sprintf("%.3f", s.config.StartOffset.Seconds()))
	}
	if !s.isFinite() && isHTTPMediaInput(input) {
		// A live HTTP(S) feed drops sockets routinely. Let FFmpeg reconnect
		// and bound a hung read instead of blocking the session forever.
		tail = append(tail, "-reconnect", "1", "-reconnect_streamed", "1",
			"-reconnect_delay_max", "5", "-rw_timeout", asrCaptureRWTimeoutMicros)
	}
	audioMap := fmt.Sprintf("0:a:%d", max(0, s.config.AudioTrackIndex))
	tail = append(tail, "-i", input, "-map", audioMap, "-ac", "1", "-ar", "16000",
		"-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
	// The demuxer guard is inserted directly before -i: it applies to the input
	// that follows and cannot reach the pipe:1 output arguments.
	return append(args, ffmpegInputOptionsAfterPacing(ffmpegInputOptionsFor(input), tail)...)
}

func (s *LiveASRSession) isFinite() bool {
	return s.config.IsFinite || isLocalASRInput(s.config.StreamURL)
}

func isLocalASRInput(streamURL string) bool {
	return isLocalMediaInput(streamURL)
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
		if req.URL == nil || source.NormalizeMediaHost(req.URL.Hostname()) == "" {
			return asrDownloadRestrictedError
		}
		if client.CheckRedirect != nil {
			if err := client.CheckRedirect(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if req.URL == nil || source.NormalizeMediaHost(req.URL.Hostname()) == "" {
			return asrDownloadRestrictedError
		}
		if len(via) > 0 {
			initialHost, nextHost := via[0].URL.Hostname(), req.URL.Hostname()
			if asrDownloadLoopbackHost(initialHost) && !asrDownloadLoopbackHost(nextHost) {
				return asrDownloadLoopbackRedirectError
			}
			if !source.IsRestrictedMediaHost(initialHost) && source.IsRestrictedMediaHost(nextHost) {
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
	guarded := source.WithRestrictedDialGuard(&cp)
	closeGuarded := guarded != &cp && !source.IsRestrictedDialGuarded(&cp)
	return func(initial *url.URL) *http.Client {
			if asrDownloadLoopbackHost(initial.Hostname()) {
				return &cp
			}
			return guarded
		}, func() {
			if closeGuarded {
				guarded.CloseIdleConnections()
			}
			cleanup()
		}, nil
}

func asrDownloadLoopbackHost(host string) bool {
	addr, err := netip.ParseAddr(host)
	return strings.EqualFold(host, "localhost") || (err == nil && addr.Unmap().IsLoopback())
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
		if source.IsRestrictedMediaHost(host) && !asrDownloadLoopbackHost(host) {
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

// publishASRStage atomically moves validated staging entries into targetDir.
// A zero-gap replacement publishes into a sibling versioned directory and then
// flips the .active pointer in a single rename, so no observer ever sees a
// missing model.
func publishASRStage(targetDir, stageDir string, entries []os.DirEntry) error {
	asrDirMu.Lock()
	defer asrDirMu.Unlock()
	for _, entry := range entries {
		src := filepath.Join(stageDir, entry.Name())
		dst := filepath.Join(targetDir, entry.Name())
		if !entry.IsDir() {
			// Whisper resolves its weight by filename and never reads an .active pointer.
			if err := winproc.RetrySharingViolation(func() error { return os.Rename(src, dst) }); err != nil {
				return fmt.Errorf("安装模型失败：%w", err)
			}
			continue
		}
		ptrPath := dst + ".active"

		var prevActiveDir string
		if b, rErr := os.ReadFile(ptrPath); rErr == nil {
			if name := strings.TrimSpace(string(b)); name != "" && !strings.ContainsAny(name, `/\`) {
				prevActiveDir = filepath.Join(targetDir, name)
			}
		}

		// If no live installation exists at dst or ptrPath yet, move directly into dst.
		_, dstErr := os.Stat(dst)
		if prevActiveDir == "" && errors.Is(dstErr, os.ErrNotExist) {
			if mvErr := os.Rename(src, dst); mvErr != nil {
				return fmt.Errorf("安装模型失败：%w", mvErr)
			}
			continue
		}

		verName := fmt.Sprintf("%s.v%d", entry.Name(), time.Now().UnixNano())
		verPath := filepath.Join(targetDir, verName)
		if mvErr := os.Rename(src, verPath); mvErr != nil {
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
				if !sib.IsDir() || (name != entry.Name() && !asrVersionName(name, entry.Name())) {
					continue
				}
				cand := canonicalPath(filepath.Join(targetDir, name))
				if cand == cleanVerPath || cand == cleanKeepPrev {
					continue
				}
				if isPathPinnedLocked(cand) {
					markDeferredCleanupLocked(cand)
				} else {
					removeDeferredPathLocked(cand)
				}
			}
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
		if !ok || strings.TrimSpace(file.URL) == "" {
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

func (s *LiveASRSession) decodeAudio(ctx context.Context, cancelCapture context.CancelFunc, audio io.Reader, dir string, backend localASR) error {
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
		if closer, ok := audio.(io.Closer); ok {
			_ = closer.Close()
		}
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
	mediaPos := max(0, s.config.StartOffset)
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
		n, readErr := io.ReadFull(audio, buf)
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
		if n > 0 {
			item := pcmChunk{data: buf[:n], at: time.Now()}
			if finite {
				item.start = mediaPos
				mediaPos += time.Duration(n/asrBytesPerSample) * time.Second / asrSampleRate
				item.end = mediaPos
				select {
				case chunks <- item:
				case <-workerCtx.Done():
					recycle(buf)
					readLoopErr = workerCtx.Err()
					break capture
				}
			} else {
				select {
				case chunks <- item:
				default:
					select {
					case dropped := <-chunks:
						recycle(dropped.data)
					default:
					}
					select {
					case chunks <- item:
					default:
						recycle(buf)
					}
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
