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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"

	"kankan/internal/source"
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
// in [0, 1] and only meaningful while BytesTotal > 0.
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

func defaultStandardBinaryDirs() []string {
	return standardBinaryDirsForOS(runtime.GOOS)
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
		if pf := strings.TrimSpace(os.Getenv("ProgramFiles")); pf != "" {
			add(filepath.Join(pf, "ffmpeg", "bin"))
			add(filepath.Join(pf, "whisper.cpp"))
			add(filepath.Join(pf, "sherpa-onnx"))
		}
		if localAppData := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); localAppData != "" {
			add(filepath.Join(localAppData, "Microsoft", "WinGet", "Links"))
		}
		if progData := strings.TrimSpace(os.Getenv("ProgramData")); progData != "" {
			add(filepath.Join(progData, "chocolatey", "bin"))
		}
		if home != "" {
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

func binaryCandidateNames(name, goos string) []string {
	if goos == "windows" {
		ext := filepath.Ext(name)
		if strings.EqualFold(ext, ".exe") {
			return []string{name}
		}
		if ext != "" {
			return nil
		}
		return []string{name + ".exe"}
	}
	return []string{name}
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
// checking exec.LookPath first and then falling back to standard OS binary
// directories (such as /opt/homebrew/bin and /usr/local/bin on macOS).
func findBinaryInStandardPaths(names ...string) string {
	return findBinaryInDirs(standardBinaryDirsFn(), runtime.GOOS, names...)
}

func findBinaryInDirs(dirs []string, goos string, names ...string) string {
	for _, raw := range names {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		candidates := binaryCandidateNames(name, goos)
		if len(candidates) == 0 {
			continue
		}
		if goos == runtime.GOOS {
			for _, candName := range candidates {
				if p, err := exec.LookPath(candName); err == nil && isExecutableFile(p, goos) {
					return p
				}
			}
		}
		if strings.ContainsAny(name, `/\`) {
			continue
		}
		for _, dir := range dirs {
			dir = strings.TrimSpace(dir)
			if dir == "" {
				continue
			}
			for _, candName := range candidates {
				cand := filepath.Join(dir, candName)
				if isExecutableFile(cand, goos) {
					return cand
				}
			}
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
	if strings.ContainsAny(name, `/\`) {
		if goos == "windows" {
			ext := filepath.Ext(name)
			if ext == "" {
				cand := name + ".exe"
				if isExecutableFile(cand, goos) {
					return cand, nil
				}
				return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
			}
			if !strings.EqualFold(ext, ".exe") {
				return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
			}
			if isExecutableFile(name, goos) {
				return name, nil
			}
			return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
		}
		if goos == runtime.GOOS {
			return exec.LookPath(name)
		}
		if isExecutableFile(name, goos) {
			return name, nil
		}
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	if p := findBinaryInDirs(dirs, goos, name); p != "" {
		return p, nil
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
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
	return reapPath, true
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

// CleanupStaleASRTempDirs sweeps leftover .tmp-asr-stage-* staging directories,
// *.active.tmp-* pointer temp files, and any unpinned model directories or
// files marked with a .kankan-delete-pending tombstone.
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
	if p == nil || len(p.marked) == 0 {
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
					plan.markLocked(reapPath)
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

// SupportsAutoDownload reports whether the model can be downloaded and extracted automatically
// as a .tar.bz2 archive (versus multi-file repositories that open in a browser).
func SupportsAutoDownload(spec ASRModelSpec) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(spec.DownloadURL)), ".tar.bz2")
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

	verPrefix := model.directory + ".v"
	ptrPath := filepath.Join(cleanBase, model.directory+".active")
	if b, err := os.ReadFile(ptrPath); err == nil {
		activeName := strings.TrimSpace(string(b))
		if activeName != "" && !strings.ContainsAny(activeName, `/\`+"\x00") &&
			(activeName == model.directory || strings.HasPrefix(activeName, verPrefix)) {
			addTarget(filepath.Join(cleanBase, activeName))
		}
	}
	if isSafeChildPath(cleanBase, ptrPath) {
		if err := os.Remove(ptrPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			asrDirMu.Unlock()
			return fmt.Errorf("remove ASR model pointer %q: %w", ptrPath, err)
		}
	}

	addTarget(filepath.Join(cleanBase, model.directory))
	addTarget(filepath.Join(cleanBase, model.id))
	if entries, err := os.ReadDir(cleanBase); err == nil {
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), verPrefix) {
				addTarget(filepath.Join(cleanBase, entry.Name()))
			}
		}
	}
	for _, name := range []string{model.id + ".bin", "ggml-" + model.id + ".bin", model.id + ".pt"} {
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
	CleanupStaleASRTempDirs(config.ModelDir)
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
	return s.feedCaption(ctx, LiveSubtitleLine{Original: text, Final: final, Timestamp: time.Now()})
}

func (s *LiveASRSession) feedCaption(ctx context.Context, line LiveSubtitleLine) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.gate == nil {
		return errors.New("construct the ASR session with NewLiveASRSession")
	}
	text := strings.TrimSpace(line.Original)
	if text == "" {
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
	if line.Final {
		if s.config.Translator != nil {
			beforeVer := s.config.Translator.ConfigVersion()
			translated, tErr := s.config.Translator.Translate(ctx, text, s.history, s.config.Media)
			afterVer := s.config.Translator.ConfigVersion()
			if afterVer != beforeVer && ctx.Err() == nil {
				// Provider or target language changed while translation was in flight:
				// discard the stale result and re-translate once against the new config.
				beforeVer = afterVer
				translated, tErr = s.config.Translator.Translate(ctx, text, s.history, s.config.Media)
				afterVer = s.config.Translator.ConfigVersion()
				if afterVer != beforeVer {
					translated = ""
					tErr = nil
				}
			}
			line.Translated = translated
			if line.Translated != "" {
				line.TranslationGen = afterVer
			}
			translationErr = tErr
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
	if s.onLine != nil {
		s.onLine(line)
	}
	return translationErr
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

func markerMatchesSize(sizes map[string]int64, fileName string, size int64) bool {
	return size > 0 && sizes[fileName] == size
}

func weightFileMatches(sizes map[string]int64, path string) bool {
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return false
	}
	if markerMatchesSize(sizes, filepath.Base(path), info.Size()) {
		return true
	}
	return info.Size() >= minVerifiedModelWeightBytes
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

func (m asrModel) sherpaFiles(dir string) (string, []string, error) {
	if dir == "" {
		return "", nil, fmt.Errorf("%w: set the ASR model directory", ErrASRModelDirMissing)
	}
	var path string
	var entries []os.DirEntry
	var err error
	if activeBytes, rErr := os.ReadFile(filepath.Join(dir, m.directory+".active")); rErr == nil {
		if activeName := strings.TrimSpace(string(activeBytes)); activeName != "" && !strings.ContainsAny(activeName, `/\`) && activeName != "." && activeName != ".." {
			cand := filepath.Join(dir, activeName)
			if e, eErr := os.ReadDir(cand); eErr == nil {
				path, entries = cand, e
			}
		}
	}
	if path == "" {
		path = filepath.Join(dir, m.directory)
		entries, err = os.ReadDir(path)
		if errors.Is(err, os.ErrNotExist) {
			path = filepath.Join(dir, m.id)
			entries, err = os.ReadDir(path)
		}
		if err != nil {
			return "", nil, fmt.Errorf("%w: cannot read model directory %q: %w", ErrASRModelDirMissing, path, err)
		}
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
	backend, unpinBackend, err := s.acquireBackend()
	if err != nil {
		return err
	}
	defer unpinBackend()
	args, err := s.audioCaptureArgs()
	if err != nil {
		return err
	}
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
	defer os.RemoveAll(dir)

	trimmedURL := strings.TrimSpace(s.config.StreamURL)
	isLocal := isLocalASRInput(s.config.StreamURL)
	isHTTP := false
	if !isLocal {
		if inputURL, parseErr := url.Parse(trimmedURL); parseErr == nil {
			isHTTP = strings.EqualFold(inputURL.Scheme, "http") || strings.EqualFold(inputURL.Scheme, "https")
		}
	}
	if p := strings.TrimSpace(s.config.ProxyURL); p != "" && !isHTTP && !isLocal {
		if _, pErr := source.ParseProxyURL("", p); pErr != nil {
			return fmt.Errorf("invalid ASR proxy: %w", pErr)
		}
		return errors.New("proxy routing is not supported for non-HTTP ASR streams")
	}
	useProxyUpstream := isHTTP && source.HasCredentialHeaders(s.config.Headers)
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
	capturePipe, err := startCapturedStdout(cmd)
	if err != nil {
		return false, fmt.Errorf("start FFmpeg audio capture: %w", err)
	}
	stopClosingAudio := context.AfterFunc(runCtx, func() { _ = capturePipe.read.Close() })
	defer stopClosingAudio()
	capture := &audioCaptureReader{ReadCloser: capturePipe.read, drainExpired: capturePipe.drainExpired}
	decodeErr := s.decodeAudio(runCtx, cancel, capture, dir, backend)
	if decodeErr != nil {
		cancel()
	}
	// The helper is reaped concurrently; finish returns as soon as it exited and
	// its leftover process group was terminated (see capturedStdout), so a
	// descendant holding stdout cannot stall capture until the context expires.
	waitErr := capturePipe.finish()
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if decodeErr != nil {
		return false, decodeErr
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		return !capture.receivedAudio && errors.As(waitErr, &exitErr), fmt.Errorf("FFmpeg audio capture: %w", waitErr)
	}
	return false, nil
}

type audioCaptureReader struct {
	io.ReadCloser
	receivedAudio bool
	// drainExpired reports a timed-out drain in capturedStdout: FFmpeg exited
	// but a descendant escaped the process-tree guard while still holding the
	// stdout handle.
	drainExpired func() bool
}

func (r *audioCaptureReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.receivedAudio = r.receivedAudio || n > 0
	if err != nil && n == 0 && errors.Is(err, os.ErrClosed) && r.drainExpired != nil && r.drainExpired() {
		// The bounded drain closed the pipe: the audio read so far is all of
		// the helper's output that can be recovered, so present it to the
		// decoder as a clean end of stream instead of an I/O failure.
		return 0, io.EOF
	}
	return n, err
}

func (s *LiveASRSession) audioCaptureArgs() ([]string, error) {
	config := s.config
	if strings.TrimSpace(config.StreamURL) == "" {
		return nil, errors.New("set StreamURL before starting local ASR")
	}
	args := []string{"-nostdin", "-v", "error"}
	if !isLocalASRInput(config.StreamURL) {
		input, _ := url.Parse(strings.TrimSpace(config.StreamURL))
		if input != nil && (strings.EqualFold(input.Scheme, "http") || strings.EqualFold(input.Scheme, "https")) {
			opts := source.SameOriginProxyOptions{UserAgent: config.UserAgent, Headers: config.Headers}
			if err := opts.ValidateHeaders(); err != nil {
				return nil, err
			}
			if config.UserAgent != "" {
				args = append(args, "-user_agent", config.UserAgent)
			}
			var headers strings.Builder
			for _, key := range slices.Sorted(maps.Keys(config.Headers)) {
				// FFmpeg sends -user_agent as its own header; forwarding a
				// second User-Agent line from Headers would duplicate it.
				if config.UserAgent != "" && strings.EqualFold(key, "user-agent") {
					continue
				}
				fmt.Fprintf(&headers, "%s: %s\r\n", key, config.Headers[key])
			}
			if headers.Len() > 0 {
				args = append(args, "-headers", headers.String())
			}
		}
	}
	return s.appendAudioCaptureInput(args, normalizeMediaInput(config.StreamURL)), nil
}

func (s *LiveASRSession) appendAudioCaptureInput(args []string, input string) []string {
	if s.isFinite() {
		args = append(args, "-re")
	}
	if s.config.StartOffset > 0 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", s.config.StartOffset.Seconds()))
	}
	audioMap := fmt.Sprintf("0:a:%d", max(0, s.config.AudioTrackIndex))
	return append(args, "-i", input, "-map", audioMap, "-ac", "1", "-ar", "16000",
		"-c:a", "pcm_s16le", "-f", "s16le", "pipe:1")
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
	if !strings.HasSuffix(strings.ToLower(spec.DownloadURL), ".tar.bz2") {
		return "", fmt.Errorf("模型 %s 为多文件目录，请手动下载至 %s", spec.Name, asrModelDir(modelDir))
	}
	return downloadASRModelArchive(ctx, client, spec, modelDir, report)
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
	if client == nil {
		// Honor system proxy settings for the download instead of dialing
		// directly with a bare client.
		systemClient, cErr := source.NewHTTPClient(5*time.Minute, source.ProxyConfig{UseSystemProxy: true})
		if cErr != nil {
			return "", fmt.Errorf("创建模型下载客户端失败：%w", cErr)
		}
		client = systemClient
	}
	report(ASRDownloadProgress{Status: ASRStatusDownloading, FileName: filepath.Base(spec.DownloadURL)})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, spec.DownloadURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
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
	limitedBody := io.LimitReader(resp.Body, maxArchiveBytes+1)
	bzr := bzip2.NewReader(limitedBody)
	// Enforce maxArchiveBytes across ALL decompressed bytes (including headers, regular files,
	// skipped TAR payloads, and post-TAR trailing blocks).
	countedBZR := &limitedDecompressReader{r: bzr, limit: maxArchiveBytes}
	tr := tar.NewReader(countedBZR)
	cleanRoot := filepath.Clean(stageDir) + string(filepath.Separator)
	var written int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("解压模型归档失败：%w", err)
		}
		dest := filepath.Clean(filepath.Join(stageDir, hdr.Name))
		if !strings.HasPrefix(dest, cleanRoot) && dest != filepath.Clean(stageDir) {
			return "", errors.New("模型归档包含非法路径")
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(dest, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return "", err
			}
			f, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				return "", err
			}
			n, cpErr := io.Copy(f, io.LimitReader(tr, maxArchiveBytes-written))
			closeErr := f.Close()
			written += n
			if cpErr != nil {
				return "", cpErr
			}
			if closeErr != nil {
				return "", closeErr
			}
			if n != hdr.Size {
				return "", errors.New("模型归档内容不完整或超出大小限制")
			}
		}
	}
	// Drain the underlying bzip2 stream through countedBZR past TAR's zero-block EOF marker
	// so truncated, CRC-corrupt, or oversized streams are always rejected before activation.
	if _, drainErr := io.Copy(io.Discard, countedBZR); drainErr != nil {
		return "", fmt.Errorf("模型归档完整性校验失败：%w", drainErr)
	}
	// Also verify the underlying HTTP response body reached true EOF.
	var extra [1]byte
	if n, bodyErr := resp.Body.Read(extra[:]); bodyErr != nil && !errors.Is(bodyErr, io.EOF) {
		return "", fmt.Errorf("下载模型归档未完整结束：%w", bodyErr)
	} else if n > 0 {
		return "", errors.New("模型归档尾部包含多余数据或超出大小限制")
	}

	report(ASRDownloadProgress{Status: ASRStatusExtracting, Fraction: 1})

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
	report(ASRDownloadProgress{Status: ASRStatusInstalled, Fraction: 1})
	return targetDir, nil
}

// finalizeASRStage nests flat punctuation archives, records verified file
// sizes, and validates that the staged model is complete. It returns the
// top-level entries that publishASRStage should move into the model root.
func finalizeASRStage(stageDir, specID string) ([]os.DirEntry, error) {
	// Punctuation archives ship their weights and tokens at the archive root.
	// Nest them under the canonical model directory so a flat archive never
	// scatters model files directly into the ASR model root, where deletion
	// cannot tell them apart from other models.
	if strings.EqualFold(strings.TrimSpace(specID), punctuationModelID) {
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
			validated = true
			break
		}
	}
	if !validated && strings.EqualFold(strings.TrimSpace(specID), punctuationModelID) {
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
		if mvErr := os.Rename(tmpPtr, ptrPath); mvErr != nil {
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
		verPrefix := entry.Name() + ".v"
		if siblings, rErr := os.ReadDir(targetDir); rErr == nil {
			for _, sib := range siblings {
				name := sib.Name()
				if name != entry.Name() && !strings.HasPrefix(name, verPrefix) {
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

// maxASRModelFileBytes bounds one multi-file model download.
const maxASRModelFileBytes = 512 << 20

// downloadASRModelFiles installs a multi-file model one file at a time. Each
// file lands in the staging directory, is optionally verified against its
// SHA-256 checksum, and the complete download is validated before publication.
func downloadASRModelFiles(ctx context.Context, client *http.Client, spec ASRModelSpec, modelDir string, report func(ASRDownloadProgress)) (string, error) {
	targetDir := asrModelDir(modelDir)
	if targetDir == "" {
		return "", errors.New("无法确定 ASR 模型目录")
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return "", err
	}
	CleanupStaleASRTempDirs(targetDir)
	if client == nil {
		// Honor system proxy settings for the download instead of dialing
		// directly with a bare client.
		systemClient, cErr := source.NewHTTPClient(5*time.Minute, source.ProxyConfig{UseSystemProxy: true})
		if cErr != nil {
			return "", fmt.Errorf("创建模型下载客户端失败：%w", cErr)
		}
		client = systemClient
	}

	files := make([]ASRDownloadFile, 0, len(spec.Files))
	modelDirectory := ""
	for _, m := range builtinASRModels {
		if strings.EqualFold(m.id, strings.TrimSpace(spec.ID)) {
			modelDirectory = m.directory
			break
		}
	}
	var totalBytes int64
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
		file.RelativePath = relative
		files = append(files, file)
		if file.Size > 0 {
			totalBytes += file.Size
		}
	}
	if len(files) == 0 {
		return "", errors.New("模型缺少下载文件清单")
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
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		written, err := downloadASRModelFile(ctx, client, stageDir, file, totalBytes, done, report)
		if err != nil {
			return "", err
		}
		done += written
	}

	report(ASRDownloadProgress{
		Status: ASRStatusExtracting, Fraction: asrDownloadFraction(done, totalBytes),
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

// downloadASRModelFile streams one manifest file into the staging directory and
// returns the number of bytes written.
func downloadASRModelFile(ctx context.Context, client *http.Client, stageDir string, file ASRDownloadFile, totalBytes, offset int64, report func(ASRDownloadProgress)) (int64, error) {
	dest := filepath.Join(stageDir, filepath.FromSlash(file.RelativePath))
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return 0, err
	}
	name := filepath.Base(dest)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, file.URL, nil)
	if err != nil {
		return 0, fmt.Errorf("下载模型文件 %s 失败：%w", name, err)
	}
	// Ask for raw bytes so Size (when provided) can be verified exactly.
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("下载模型文件 %s 失败：%w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, fmt.Errorf("下载模型文件 %s 失败：HTTP %d", name, resp.StatusCode)
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, err
	}
	hasher := sha256.New()
	reader := &asrDownloadProgressReader{
		reader: resp.Body, report: report, fileName: name,
		totalBytes: totalBytes, offset: offset,
	}
	written, copyErr := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(reader, maxASRModelFileBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		_ = os.Remove(dest)
		return 0, fmt.Errorf("下载模型文件 %s 失败：%w", name, copyErr)
	}
	if closeErr != nil {
		_ = os.Remove(dest)
		return 0, closeErr
	}
	if written > maxASRModelFileBytes {
		_ = os.Remove(dest)
		return 0, fmt.Errorf("模型文件 %s 超出大小限制", name)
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
	return written, nil
}

type asrDownloadProgressReader struct {
	reader     io.Reader
	report     func(ASRDownloadProgress)
	fileName   string
	totalBytes int64
	offset     int64
	read       int64
	lastReport int64
}

func (r *asrDownloadProgressReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if n > 0 {
		r.read += int64(n)
		if r.read-r.lastReport >= 256<<10 || err != nil {
			r.lastReport = r.read
			r.report(ASRDownloadProgress{
				Status:     ASRStatusDownloading,
				Fraction:   asrDownloadFraction(r.offset+r.read, r.totalBytes),
				BytesDone:  r.offset + r.read,
				BytesTotal: r.totalBytes,
				FileName:   r.fileName,
			})
		}
	}
	return n, err
}

func asrDownloadFraction(done, total int64) float64 {
	if total <= 0 {
		return 0
	}
	fraction := float64(done) / float64(total)
	return min(max(fraction, 0), 1)
}

// cleanASRDownloadPath validates a slash-separated model-relative path so a
// manifest can never escape the staging directory.
func cleanASRDownloadPath(path string) (string, bool) {
	path = strings.TrimSpace(filepath.ToSlash(path))
	if path == "" || strings.HasPrefix(path, "/") || strings.ContainsRune(path, '\x00') {
		return "", false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return path, true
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

	go func() {
		defer cancelWorker()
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
					workerFailed.Store(true)
					workerErrCh <- fmt.Errorf("write ASR audio chunk: %w", err)
					abortCapture()
					return
				}
				// The WAV file owns the audio now; the read loop may reuse the
				// buffer while transcription runs.
				recycle(ch.data)
				text, err := backend.transcribe(workerCtx, wav)
				if err != nil {
					if workerCtx.Err() == nil {
						workerFailed.Store(true)
						workerErrCh <- err
						abortCapture()
					} else {
						workerErrCh <- workerCtx.Err()
					}
					return
				}
				line := LiveSubtitleLine{Original: text, Final: true, Timestamp: ch.at, MediaStart: ch.start, MediaEnd: ch.end}
				if err := s.feedCaption(workerCtx, line); err != nil {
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
		prefix := filepath.Join(filepath.Dir(wav), "transcript")
		outputFile = prefix + ".txt"
		args = []string{"-m", b.model, "-l", b.language, "-f", wav, "-otxt", "-of", prefix, "-np"}
	case asrWhisper:
		outputFile = strings.TrimSuffix(wav, filepath.Ext(wav)) + ".txt"
		args = []string{wav, "--model", b.model, "--task", "transcribe", "--output_dir", filepath.Dir(wav), "--output_format", "txt", "--verbose", "False"}
		if b.language != "auto" {
			args = append(args, "--language", b.language)
		}
	default:
		args = append(slices.Clone(b.args), wav)
	}
	if outputFile != "" {
		if err := os.Remove(outputFile); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("clear previous ASR transcript: %w", err)
		}
	}
	cmd := exec.CommandContext(ctx, b.bin, args...)
	configureSubprocess(cmd)
	const maxOutput = 1 << 20
	var output limitedCommandOutput
	output.limit = maxOutput
	switch b.kind {
	case asrSherpa:
		cmd.Stderr = &output // the streaming CLI writes its result to stderr
	case asrSherpaOffline:
		cmd.Stdout = &output
	}
	err := runSubprocess(cmd)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if output.overflow {
		return "", errors.New("ASR transcript exceeds the 1 MiB output limit")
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
		return oneLine(string(data)), nil
	}

	// Match the single result record and ignore CLI progress and diagnostic lines.
	for _, line := range strings.Split(output.String(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var result struct {
			Text *string `json:"text"`
		}
		if json.Unmarshal([]byte(line), &result) == nil && result.Text != nil {
			return oneLine(*result.Text), nil
		}
	}
	return "", fmt.Errorf("%s did not return a recognizable ASR result", b.kind)
}
