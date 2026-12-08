package subtitle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"binggantv/internal/winproc"
)

// Punctuation restoration mirrors APTV Ch. 8.2: an optional
// sherpa-onnx-punct-ct-transformer model restores CJK/English punctuation, and
// a deterministic local fallback keeps captions readable when the model (or the
// sherpa-onnx-offline-punctuation CLI) is not installed.
var (
	// ErrPunctuationModelMissing reports that the punctuation model is not installed.
	ErrPunctuationModelMissing = errors.New("标点恢复模型未安装")
	// ErrPunctuationCreationFailed reports that the punctuation restorer could not be created.
	ErrPunctuationCreationFailed = errors.New("标点恢复初始化失败")
)

const (
	punctuationModelID        = "punctuation"
	punctuationModelName      = "Punctuation (ZH/EN)"
	punctuationModelLanguage  = "zh-en"
	punctuationModelRuntime   = "offline"
	punctuationModelDirectory = "sherpa-onnx-punct-ct-transformer-zh-en-vocab272727-2024-04-12-int8"
	punctuationCLIName        = "sherpa-onnx-offline-punctuation"

	// punctuationCLITimeout bounds a single external restoration so a hung
	// helper can never stall live caption delivery.
	punctuationCLITimeout      = 2 * time.Second
	punctuationCLIFailureLimit = 3
)

// Package-level hooks for deterministic resolution-cache tests.
var (
	// punctuationResolveTTL bounds how long a resolved helper binary and model
	// file pair is reused before the filesystem/PATH is consulted again.
	punctuationResolveTTL = 30 * time.Second
	punctuationNowFn      = time.Now
)

// PunctuationModelSpec describes the optional punctuation model. Download it
// with DownloadASRModel(ctx, client, PunctuationModelSpec(), modelDir) and
// remove it with DeletePunctuationModelIn.
func PunctuationModelSpec() ASRModelSpec {
	spec := ASRModelSpec{
		ID:          punctuationModelID,
		Name:        punctuationModelName,
		Language:    punctuationModelLanguage,
		Runtime:     punctuationModelRuntime,
		DownloadURL: asrModelCDN + punctuationModelDirectory + ".tar.bz2",
	}
	if dir, _, _, ok := NewPunctuationRestorer("", "").installation(); ok {
		spec.Installed = true
		spec.LocalPath = dir
	}
	return spec
}

// PunctuationRestorer restores terminal punctuation on finalized captions. It
// never fails hard: when neither the model nor the helper binary is available
// it applies a deterministic CJK/English fallback. The zero value is not
// usable; construct it with NewPunctuationRestorer.
type PunctuationRestorer struct {
	modelDir string
	binPath  string

	cliMu       sync.Mutex
	cache       punctuationCLIInvocation
	cliFailures int
}

// punctuationCLIInvocation is a cached (binary, model) lookup. Failures are
// cached as well so a missing helper or model costs one lookup per
// punctuationResolveTTL instead of one per finalized caption.
type punctuationCLIInvocation struct {
	bin, model, argModel string
	checked              time.Time
}

// NewPunctuationRestorer creates a restorer for modelDir (falling back to
// KANKAN_ASR_MODEL_DIR or the user's kankan/asr-models directory when empty)
// and an optional explicit sherpa-onnx-offline-punctuation binary.
func NewPunctuationRestorer(modelDir, binPath string) *PunctuationRestorer {
	return &PunctuationRestorer{
		modelDir: modelDir,
		binPath:  strings.TrimSpace(binPath),
	}
}

// ModelInstalled reports whether the punctuation model files exist under the
// configured model directory.
func (r *PunctuationRestorer) ModelInstalled() bool {
	_, _, _, ok := r.installation()
	return ok
}

// Validate checks that the installed model is accessible to the helper.
func (r *PunctuationRestorer) Validate() error {
	_, modelPath, _, ok := r.installation()
	if !ok {
		return ErrPunctuationModelMissing
	}
	if _, err := narrowCLIPath(modelPath); err != nil {
		return fmt.Errorf("%w: %w", ErrPunctuationCreationFailed, err)
	}
	return nil
}

// Restore cleans text and adds terminal punctuation to finalized captions.
// Partial updates (final == false) are only normalized: pressing a period onto
// a growing ASR partial would flicker. Finalized chunks first try the local
// sherpa-onnx-offline-punctuation helper (bounded to punctuationCLITimeout and
// cancellable through ctx) and otherwise use the deterministic fallback.
func (r *PunctuationRestorer) Restore(ctx context.Context, text string, final bool) string {
	clean := normalizeCaptionText(text)
	if clean == "" {
		return ""
	}
	if hasTerminalPunctuation(clean) {
		return clean
	}
	if !final {
		return clean
	}
	if restored, ok := r.restoreWithCLI(ctx, text, clean); ok {
		if restored = normalizeCaptionText(restored); restored != "" {
			clean = restored
			if hasTerminalPunctuation(clean) {
				return clean
			}
		}
	}
	out := punctuateFallback(clean)
	if out == "" {
		// A punctuation-only final (for example "，") trims to nothing in the
		// fallback. Return the recognized text instead of an empty caption:
		// callers rely on Restore to finalize the active partial and reset
		// their stabilizer, which never happens for a dropped line.
		return clean
	}
	return out
}

// restoreWithCLI invokes sherpa-onnx-offline-punctuation when both the model
// and the helper binary are present. The resolved paths are cached for
// punctuationResolveTTL so per-sentence restoration never re-walks the model
// directory or PATH. Every failure path returns ok == false so the caller
// falls back to the deterministic punctuator.
func (r *PunctuationRestorer) restoreWithCLI(ctx context.Context, raw, text string) (out string, ok bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return "", false
	}
	// sherpa-onnx-offline-punctuation parses "--name=value" options and takes
	// the text as its positional argument. A positional value that a CLI parser
	// reads as an option would otherwise be a free argument injection from
	// caption text. Check the raw input before normalization can hide control
	// characters, and check the argument the helper will actually receive.
	if r == nil || !punctuationCLITextSafe(raw) ||
		(raw != text && !punctuationCLITextSafe(text)) || !punctuationCLITextSupported(text) {
		return "", false
	}
	// Allow only one external restoration at a time. Concurrent captions can
	// use the local fallback immediately while the helper is busy.
	if !r.cliMu.TryLock() {
		return "", false
	}
	defer r.cliMu.Unlock()
	if r.cliFailures >= punctuationCLIFailureLimit {
		return "", false
	}
	inv := r.invocation()
	if inv.bin == "" {
		return "", false
	}
	// The cached model may have been deleted, replaced by an upgrade into a new
	// directory, or queued for deferred cleanup since the lookup. Invalidate the
	// cache and resolve once more so a freshly installed model is usable
	// immediately instead of after punctuationResolveTTL.
	asrDirMu.Lock()
	stale := isDeferredCleanupPathLocked(inv.model) || !regularModelFile(inv.model)
	if stale {
		asrDirMu.Unlock()
		r.cache = punctuationCLIInvocation{}
		inv = r.invocation()
		if inv.bin == "" {
			return "", false
		}
		asrDirMu.Lock()
		stale = isDeferredCleanupPathLocked(inv.model) || !regularModelFile(inv.model)
	}
	// Pin the file before starting the helper so deletion waits for this
	// invocation.
	if stale {
		asrDirMu.Unlock()
		return "", false
	}
	pinID := pinASRPathWithIDLocked(inv.model)
	asrDirMu.Unlock()
	defer unpinASRPathByID(pinID)
	defer func() {
		if ok {
			r.cliFailures = 0
		} else if ctx.Err() == nil {
			// A helper timeout counts. Cancelling playback does not.
			r.cliFailures++
		}
	}()

	runCtx, cancel := context.WithTimeout(ctx, punctuationCLITimeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, inv.bin, "--ct-transformer="+inv.argModel, text)
	configureSubprocess(cmd)
	// Keep helper output bounded: a runaway process cannot balloon caption
	// memory or starve live delivery.
	const maxOutput = 1 << 20
	var stdout limitedCommandOutput
	stdout.limit = maxOutput
	cmd.Stdout = &stdout
	cmd.Stderr = io.Discard
	if err := runSubprocess(cmd); err != nil {
		return "", false
	}
	if stdout.overflow {
		return "", false
	}
	out = normalizeCaptionText(lastMeaningfulLine(stdout.String()))
	if out == "" || !sameCaptionContent(out, text) {
		return "", false
	}
	return out, true
}

// punctuationCLITextSupported reports whether the helper's narrow argv can carry
// text; it is provided per platform (see acp_windows.go / acp_other.go).

// windowsACPAllowsNoBestFit reports whether WideCharToMultiByte accepts
// WC_NO_BEST_FIT_CHARS for the code page. Keep the table platform-independent
// so it can be verified without calling Win32.
func windowsACPAllowsNoBestFit(codePage uint32) bool {
	switch codePage {
	case 42, 54936, 65000, 65001:
		return false
	}
	return (codePage < 50220 || codePage > 50229) && (codePage < 57002 || codePage > 57011)
}

// punctuationCLITextSafe reports whether text may be handed to the punctuation
// helper as its positional argument. The helper receives the text as argv, so a
// value that a CLI parser reads as an option ("--help", "/?", "-v"), that
// carries a control character, or that a Windows batch/shell layer could
// reinterpret ("a & b", "x | y", "100%") must never reach it: Restore falls back
// to the deterministic punctuator instead. Ordinary captions, including ones
// containing "?", "!", ":", "," or brackets, still qualify.
func punctuationCLITextSafe(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	for _, r := range text {
		if unicode.IsControl(r) {
			return false
		}
	}
	// Check the prefix after trimming so leading spaces cannot hide an option.
	if strings.HasPrefix(trimmed, "-") || strings.HasPrefix(trimmed, "/") {
		return false
	}
	// A leading "~", "=", "@" or "\" is parsed as a response-file or option
	// prefix by many command line parsers (notably MSVC-style helpers).
	switch trimmed[0] {
	case '~', '=', '@', '\\', '\'':
		return false
	}
	return !strings.ContainsAny(trimmed, "%^&|<>`$\x00")
}

// isBatchScriptPath reports whether path names a Windows batch shim. A .bat or
// .cmd file re-parses whatever text it is handed, so caption text must never be
// passed to one: the deterministic fallback punctuator runs instead.
func isBatchScriptPath(path string) bool {
	// Win32 path lookup can ignore trailing dots and spaces.
	path = strings.TrimRight(strings.TrimSpace(path), ". ")
	switch strings.ToLower(filepath.Ext(path)) {
	case ".bat", ".cmd":
		return true
	}
	return false
}

// invocation returns the helper binary together with the model weight path,
// reusing a previous resolution for punctuationResolveTTL. The caller holds
// cliMu, and the original model path stays available for model pinning.
func (r *PunctuationRestorer) invocation() punctuationCLIInvocation {
	now := punctuationNowFn()
	if !r.cache.checked.IsZero() && now.Sub(r.cache.checked) < punctuationResolveTTL {
		return r.cache
	}
	inv := punctuationCLIInvocation{checked: now}
	_, modelPath, _, ok := r.installation()
	if ok {
		if argModel, err := narrowCLIPath(modelPath); err == nil {
			bin, _ := lookPathOrStandardPaths(r.cliName())
			// A batch shim re-parses the caption text it is given, so a
			// resolved .bat/.cmd helper is treated as unavailable.
			if !isBatchScriptPath(bin) {
				inv.bin, inv.model, inv.argModel = bin, modelPath, argModel
			}
		}
	}
	r.cache = inv
	return inv
}

func (r *PunctuationRestorer) cliName() string {
	if r != nil && r.binPath != "" {
		return r.binPath
	}
	return punctuationCLIName
}

// installation returns the directory holding the punctuation model together
// with its weight and optional sidecar vocabulary files.
func (r *PunctuationRestorer) installation() (string, string, string, bool) {
	if r == nil {
		return "", "", "", false
	}
	base := asrModelDir(r.modelDir)
	if base == "" {
		return "", "", "", false
	}
	asrDirMu.RLock()
	defer asrDirMu.RUnlock()
	for _, candidate := range punctuationModelDirs(base) {
		if isDeferredCleanupPathLocked(candidate) {
			continue
		}
		if dir, modelPath, vocabPath, ok := punctuationFilesIn(candidate); ok && !isDeferredCleanupPathLocked(modelPath) {
			return dir, modelPath, vocabPath, true
		}
	}
	return "", "", "", false
}

// punctuationModelDirs lists candidate model directories in lookup order,
// covering versioned installs (.active pointer and .vNNN siblings) used by
// DownloadASRModel as well as manually extracted archives.
func punctuationModelDirs(base string) []string {
	var dirs []string
	seen := map[string]struct{}{}
	add := func(path string) {
		path = canonicalPath(path)
		if path == "" || path == string(filepath.Separator) {
			return
		}
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		dirs = append(dirs, path)
	}
	if name := activePunctuationModelName(base); name != "" {
		add(filepath.Join(base, name))
	}
	add(filepath.Join(base, punctuationModelDirectory))
	add(filepath.Join(base, punctuationModelID))
	if entries, err := os.ReadDir(base); err == nil {
		for _, entry := range entries {
			if entry.IsDir() && asrVersionName(entry.Name(), punctuationModelDirectory) {
				add(filepath.Join(base, entry.Name()))
			}
		}
	}
	// Some users extract the archive contents directly into the model root.
	add(base)
	return dirs
}

func activePunctuationModelName(base string) string {
	const maxPointerBytes = 256
	path := filepath.Join(base, punctuationModelDirectory+".active")
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxPointerBytes {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPointerBytes+1))
	if err != nil || len(data) > maxPointerBytes {
		return ""
	}
	name := strings.TrimSpace(string(data))
	if name == punctuationModelDirectory || asrVersionName(name, punctuationModelDirectory) {
		return name
	}
	return ""
}

// punctuationFilesIn verifies that dir contains a usable CT-transformer model.
// The vocabulary advertised in the model directory name is embedded in the ONNX
// graph, so a sidecar vocabulary is optional: tokens.json, bpe.vocab, or
// vocab.txt are returned when present, and an empty vocabulary path is a valid
// installation (the real sherpa-onnx-punct-ct-transformer archive ships only
// model.int8.onnx and tokens.json).
func punctuationFilesIn(dir string) (string, string, string, bool) {
	modelPath, vocabPath, _, ok := punctuationModelFilesIn(dir)
	if !ok {
		return "", "", "", false
	}
	return dir, modelPath, vocabPath, true
}

// punctuationModelFilesIn is the single flat-install classifier shared by
// discovery (punctuationFilesIn, used by installation/ModelInstalled) and
// deletion (DeletePunctuationModelIn). It reports the CT-transformer weight,
// the first sidecar vocabulary, and every model file (weight plus sidecars)
// that sits directly inside dir.
//
// A directory whose flat files match an ASR model layout is never a punctuation
// install: ASR archives ship tokens.txt with model.int8.onnx (CTC, SenseVoice,
// Paraformer), encoder/decoder/joiner ONNX weights (transducers), Whisper
// model.bin/model.pt/ggml-*.bin weights, or a name matching a built-in ASR
// spec. Treating any of those as punctuation would both misreport installation
// and make DeletePunctuationModelIn remove files that belong to an ASR model.
func punctuationModelFilesIn(dir string) (string, string, []string, bool) {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return "", "", nil, false
	}
	if isBuiltinASRDirectoryName(filepath.Base(dir)) {
		return "", "", nil, false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", "", nil, false
	}
	regular := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !regularModelFile(filepath.Join(dir, name)) {
			continue
		}
		regular[strings.ToLower(name)] = name
	}
	if flatASRFileLayout(regular) {
		return "", "", nil, false
	}
	modelPath := ""
	var files []string
	for _, name := range []string{"model.int8.onnx", "model.onnx"} {
		actual, ok := regular[name]
		if !ok {
			continue
		}
		path := filepath.Join(dir, actual)
		if modelPath == "" {
			modelPath = path
		}
		// Every recognized weight is part of the installation, so deleting the
		// install can never leave a second weight behind that discovery would
		// immediately report as installed again.
		files = append(files, path)
	}
	if modelPath == "" {
		return "", "", nil, false
	}
	vocabPath := ""
	for _, name := range []string{"tokens.json", "bpe.vocab", "vocab.txt"} {
		actual, ok := regular[name]
		if !ok {
			continue
		}
		path := filepath.Join(dir, actual)
		if vocabPath == "" {
			vocabPath = path
		}
		files = append(files, path)
	}
	return modelPath, vocabPath, files, true
}

// flatASRFileLayout reports whether the regular files directly inside a
// directory match a known ASR model layout. Punctuation CT-transformer installs
// ship model.int8.onnx plus an optional tokens.json/bpe.vocab/vocab.txt; ASR
// models add ASR token tables (tokens.txt, tiny.en-tokens.txt) and
// encoder/decoder/joiner or Whisper weights.
func flatASRFileLayout(files map[string]string) bool {
	for name := range files {
		switch name {
		case "am.mvn", "model.bin", "model.pt":
			return true
		}
		switch {
		case strings.HasSuffix(name, "tokens.txt"),
			strings.HasSuffix(name, ".pt"),
			strings.HasPrefix(name, "ggml-") && strings.HasSuffix(name, ".bin"):
			return true
		}
		if !strings.HasSuffix(name, ".onnx") {
			continue
		}
		for _, role := range []string{"encoder", "decoder", "joiner"} {
			if strings.Contains(name, role) {
				return true
			}
		}
	}
	return false
}

// isBuiltinASRDirectoryName reports whether name matches a built-in ASR model
// spec (its stable ID or its download directory). Such a directory is an ASR
// install no matter which files it currently holds.
func isBuiltinASRDirectoryName(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, model := range builtinASRModels {
		if strings.EqualFold(name, model.id) || strings.EqualFold(name, model.directory) {
			return true
		}
	}
	return false
}

// DeletePunctuationModel removes the punctuation model from the directory
// selected by KANKAN_ASR_MODEL_DIR or the user's kankan/asr-models
// configuration directory. It is idempotent when the model is not installed.
func DeletePunctuationModel() error {
	return DeletePunctuationModelIn("")
}

// punctuationRootModelFiles lists the files of a flat punctuation install that
// was extracted directly into the ASR model root. It reuses the discovery
// classifier (punctuationModelFilesIn), so every flat installation reported as
// installed is removable by DeletePunctuationModelIn, while a flat ASR model
// (tokens.txt plus ASR weights) is never listed and never touched.
func punctuationRootModelFiles(base string) []string {
	_, _, files, ok := punctuationModelFilesIn(base)
	if !ok {
		return nil
	}
	return files
}

// DeletePunctuationModelIn removes the punctuation model (including versioned
// installs, the active pointer, and legacy flat files in the ASR root) from
// modelDir. It never deletes the model root itself, never touches other ASR
// model directories, and refuses unsafe paths.
func DeletePunctuationModelIn(modelDir string) error {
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
	// The model-root OS lock spans the pointer removal, generation enumeration
	// and every removal or tombstoning, so a concurrent publisher can never
	// install a generation between enumeration and deletion.
	lockErr := withASRFlatLock(cleanBase, func() error {
		ptrPath := filepath.Join(cleanBase, punctuationModelDirectory+".active")
		if isSafeChildPath(cleanBase, ptrPath) {
			if asrSameFileIdentity(ptrPath, filepath.Join(cleanBase, asrFlatLockName)) {
				return fmt.Errorf("refusing to unlink ASR control lock via pointer %q", ptrPath)
			}
			if err := winproc.RetrySharingViolation(func() error { return os.Remove(ptrPath) }); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove punctuation model pointer %q: %w", ptrPath, err)
			}
			asrDeleteCriticalSectionFn("pointer-removed")
		}

		seen := map[string]struct{}{}
		var targets []string
		addTarget := func(path string) {
			path = canonicalPath(path)
			if !isSafeChildPath(cleanBase, path) {
				return
			}
			if _, ok := seen[path]; ok {
				return
			}
			seen[path] = struct{}{}
			targets = append(targets, path)
		}

		addTarget(filepath.Join(cleanBase, punctuationModelDirectory))
		addTarget(filepath.Join(cleanBase, punctuationModelID))
		if entries, err := os.ReadDir(cleanBase); err == nil {
			for _, entry := range entries {
				if entry.IsDir() && asrVersionName(entry.Name(), punctuationModelDirectory) {
					addTarget(filepath.Join(cleanBase, entry.Name()))
				}
			}
		}
		// Legacy installs extracted the archive flat into the ASR root. Remove the
		// named model files only; the root itself and sibling model directories
		// stay untouched.
		for _, path := range punctuationRootModelFiles(cleanBase) {
			addTarget(path)
		}
		asrDeleteCriticalSectionFn("targets-enumerated")

		for _, candidate := range targets {
			info, err := os.Lstat(candidate)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				if firstErr == nil {
					firstErr = fmt.Errorf("stat punctuation model path %q: %w", candidate, err)
				}
				continue
			}
			if isPathPinnedLocked(candidate) {
				if deferErr := markDeferredCleanupRootLocked(candidate); deferErr != nil && firstErr == nil {
					firstErr = deferErr
				}
				asrDeleteCriticalSectionFn("target-deferred")
				continue
			}
			if info.IsDir() {
				// Rename the live path away under the lock so a concurrent
				// reinstall can never be deleted by the removal below.
				if reapPath, ok := vacateASRPathLocked(candidate); ok {
					reaps = append(reaps, reapPath)
					delete(asrDeferredCleanup, candidate)
					asrDeleteCriticalSectionFn("target-removed")
					continue
				}
			}
			var rmErr error
			if info.IsDir() {
				rmErr = removeTombstonedDir(candidate)
			} else {
				// Flat punctuation files share the ASR model root, so their
				// deletion goes through the same cross-process flat lock as ASR
				// weights and their sidecars. The lock is already held for the
				// whole deletion, so the under-lock variant is required.
				rmErr = deleteFlatASRWeightUnderLock(candidate)
			}
			if rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				if pathExistsLstat(candidate) && info.IsDir() {
					if deferErr := markDeferredCleanupRootLocked(candidate); deferErr != nil && firstErr == nil {
						firstErr = deferErr
					}
				}
				if firstErr == nil {
					firstErr = fmt.Errorf("remove punctuation model path %q: %w", candidate, rmErr)
				}
			} else if !pathExistsLstat(candidate) && info.IsDir() {
				delete(asrDeferredCleanup, candidate)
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

// normalizeCaptionText trims and collapses whitespace and tidies spacing
// around CJK punctuation and between CJK characters.
func normalizeCaptionText(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(text))
	pendingSpace := false
	for _, r := range text {
		if unicode.IsSpace(r) {
			pendingSpace = b.Len() > 0
			continue
		}
		if pendingSpace {
			b.WriteByte(' ')
			pendingSpace = false
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(tidyCJKPunctuation(b.String()))
}

// tidyCJKPunctuation removes spaces that would look wrong in CJK text:
// between two CJK characters, before CJK punctuation, and after CJK
// punctuation. Latin word spacing is preserved.
func tidyCJKPunctuation(text string) string {
	if !strings.Contains(text, " ") {
		return text
	}
	runes := []rune(text)
	out := runes[:0]
	for i, r := range runes {
		if r != ' ' {
			out = append(out, r)
			continue
		}
		if len(out) == 0 {
			continue
		}
		var next rune
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		prev := out[len(out)-1]
		if out[len(out)-1] == ' ' {
			continue
		}
		if isCJKPunctuation(prev) || isCJKPunctuation(next) || (isNoSpaceCJK(prev) && isNoSpaceCJK(next)) {
			continue
		}
		out = append(out, r)
	}
	return string(out)
}

// isNoSpaceCJK reports whether r belongs to a script that does not separate
// words with spaces. Hangul is intentionally excluded because Korean does.
func isNoSpaceCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r)
}

// isCJKPunctuation covers CJK and full-width punctuation plus curly quotes.
func isCJKPunctuation(r rune) bool {
	switch r {
	case '，', '。', '、', '；', '：', '？', '！', '（', '）', '【', '】', '《', '》',
		'「', '」', '『', '』', '“', '”', '‘', '’', '…', '—', '～', '·':
		return true
	}
	if r >= 0xFF00 && r <= 0xFFEF { // full-width forms
		return unicode.IsPunct(r)
	}
	return false
}

// terminalPunctuation is the set that ends a complete caption.
func isTerminalPunctuation(r rune) bool {
	switch r {
	case '。', '？', '！', '?', '!', '.', '…':
		return true
	}
	return false
}

// closingPunctuation may follow a terminal mark and still end the sentence.
func isClosingMark(r rune) bool {
	switch r {
	case '”', '’', '"', '\'', ')', '）', ']', '】', '》', '」', '』':
		return true
	}
	return false
}

// hasTerminalPunctuation reports whether text already ends a sentence,
// ignoring trailing closing quotes/brackets.
func hasTerminalPunctuation(text string) bool {
	runes := []rune(strings.TrimSpace(text))
	for i := len(runes) - 1; i >= 0; i-- {
		if isClosingMark(runes[i]) {
			continue
		}
		return isTerminalPunctuation(runes[i])
	}
	return false
}

// punctuateFallback adds a natural terminal mark to a finalized caption.
func punctuateFallback(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || hasTerminalPunctuation(text) {
		return text
	}
	text = strings.TrimRight(text, "，、；：,;:—-– ")
	if text == "" {
		return ""
	}
	cjk := containsNoSpaceCJK(text)
	question := isInterrogativeCaption(text, cjk)
	if !cjk {
		text = capitalizeFirstLatin(text)
	}
	switch {
	case question && cjk:
		return text + "？"
	case question:
		return text + "?"
	case cjk:
		return text + "。"
	default:
		return text + "."
	}
}

func containsNoSpaceCJK(text string) bool {
	for _, r := range text {
		if isNoSpaceCJK(r) {
			return true
		}
	}
	return false
}

// isInterrogativeCaption applies lightweight cue detection so finalized
// captions receive a question mark instead of a period.
func isInterrogativeCaption(text string, cjk bool) bool {
	if cjk {
		trimmed := strings.TrimRight(text, "，、；：,;:—-– ？！?!.…")
		for _, suffix := range []string{"吗", "呢"} {
			if strings.HasSuffix(trimmed, suffix) {
				return true
			}
		}
		for _, cue := range []string{
			"什么", "为什么", "怎么", "怎样", "如何", "哪里", "哪儿", "谁",
			"多少", "多久", "多大", "是否", "是不是", "有没有", "能不能",
			"可不可以", "对不对", "好不好", "行不行", "要不要", "会不会",
			"几时", "何时", "为何", "哪一", "哪天", "哪些",
		} {
			if strings.Contains(trimmed, cue) {
				return true
			}
		}
		return false
	}

	lower := strings.ToLower(strings.TrimSpace(text))
	words := strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	})
	if len(words) == 0 {
		return false
	}
	if len(words) >= 2 {
		switch words[0] + " " + words[1] {
		case "is it", "are you", "are there", "do you", "does it", "did you",
			"can you", "could you", "would you", "will you", "have you",
			"has it", "how many", "how much", "how long", "how old",
			"what is", "where is", "who is", "why is":
			return true
		}
	}
	switch words[0] {
	case "what", "what's", "why", "who", "whom", "whose", "where", "where's",
		"when", "when's", "how", "how's", "which",
		"is", "are", "am", "was", "were", "do", "does", "did",
		"can", "could", "should", "would", "will", "shall", "may", "might", "must":
		return true
	}
	return false
}

// capitalizeFirstLatin uppercases the first letter of a Latin sentence. Text
// that starts with a digit or symbol is left untouched.
func capitalizeFirstLatin(text string) string {
	runes := []rune(text)
	for i, r := range runes {
		switch {
		case r == ' ' || r == '"' || r == '\'' || r == '“' || r == '‘' || r == '(' || r == '[':
			continue
		case unicode.IsLetter(r):
			upper := unicode.ToUpper(r)
			if upper != r {
				runes[i] = upper
			}
			return string(runes)
		default:
			return text
		}
	}
	return text
}

// lastMeaningfulLine returns the last non-empty line of CLI output.
func lastMeaningfulLine(out string) string {
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// isRestorablePunctuation reports whether r is a mark the punctuation model may
// legitimately add, remove, or normalize. Meaning-bearing symbols (%, $, +, -,
// /, =, @, #, &, *, currency signs, ...) are deliberately excluded so the
// output guard can reject content edits such as "50%" -> "50".
func isRestorablePunctuation(r rune) bool {
	switch r {
	case ',', '.', '?', '!', ':', ';',
		'"', '\'', '(', ')', '[', ']':
		// ASCII punctuation that only groups or ends sentences.
	case '，', '。', '、', '；', '：', '？', '！',
		'“', '”', '‘', '’', '（', '）', '【', '】', '《', '》',
		'「', '」', '『', '』', '…', '—', '–', '～', '·':
		// CJK/full-width sentence punctuation and quotes.
	default:
		return false
	}
	return true
}

// captionContentKey reduces caption text to its meaning-bearing content:
// letters, digits, and meaning-bearing symbols survive; restorable sentence
// punctuation is dropped; and spaces between content runs are preserved. That
// makes "a part" different from "apart" (word boundary) and "50%" different
// from "50" (symbol), while a genuine punctuation insertion such as
// "你好，世界。" vs "你好世界" or "hello, world" vs "hello world" still matches.
// A decimal point or thousands separator immediately flanked by ASCII digits
// survives too, so "3.14" and "314" (or "1,000" and "1000") never compare equal.
func captionContentKey(text string) (string, bool) {
	runes := []rune(text)
	var b strings.Builder
	b.Grow(len(text))
	space := false
	for i, r := range runes {
		if unicode.IsSpace(r) {
			if b.Len() > 0 {
				space = true
			}
			continue
		}
		if isRestorablePunctuation(r) && !isNumericSeparatorAt(runes, i) {
			continue
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String(), b.Len() > 0
}

// isNumericSeparatorAt reports whether runes[i] is a '.' or ',' that sits
// directly between two ASCII digits and therefore belongs to a numeric token
// (3.14, 1,000). Dropping such a mark would change the recognized value.
func isNumericSeparatorAt(runes []rune, i int) bool {
	if i <= 0 || i+1 >= len(runes) {
		return false
	}
	switch runes[i] {
	case '.', ',':
	default:
		return false
	}
	return isASCIIDigit(runes[i-1]) && isASCIIDigit(runes[i+1])
}

func isASCIIDigit(r rune) bool {
	return r >= '0' && r <= '9'
}

// sameCaptionContent guards against helper output that changed the recognized
// words or symbols instead of only adding punctuation.
func sameCaptionContent(candidate, original string) bool {
	a, aOK := captionContentKey(candidate)
	b, bOK := captionContentKey(original)
	return aOK && bOK && a == b
}
