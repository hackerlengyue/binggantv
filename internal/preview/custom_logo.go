package preview

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	moegopng "github.com/MoeForge/moego/png"
	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"binggantv/internal/winproc"
)

// ErrUnreadableLogoImage reports that a user-picked logo file could not be
// read, is not a supported image, or exceeds the import bounds. It mirrors
// APTV ChannelLogoImage.ImportError.unreadableImage (APTV Ch. 13.5).
var ErrUnreadableLogoImage = errors.New("无法读取所选台标图片")

// maxImportLogoEdge bounds the longest edge of a stored custom logo. Larger
// picks are scaled down preserving their aspect ratio.
const maxImportLogoEdge = 256

// DefaultCustomLogoDir returns the per-user directory for imported channel
// logos: <UserConfigDir>/kankan/logos.
func DefaultCustomLogoDir() (string, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(cfgDir) == "" {
		return "", errors.New("无法确定用户配置目录")
	}
	return filepath.Join(cfgDir, "kankan", "logos"), nil
}

// ImportChannelLogo validates and stores srcImagePath as the custom logo for
// channelName under destDir (DefaultCustomLogoDir when empty). PNG, JPEG, GIF
// and WebP inputs are accepted; oversized inputs are rejected, oversized
// dimensions are scaled down to maxImportLogoEdge preserving aspect ratio, and
// the sanitized PNG is committed atomically as <customLogoStem>.png (0600).
// Returns the saved path. Call LogoResolver.Reload afterwards to surface the
// new logo through an already-created resolver.
func ImportChannelLogo(channelName, srcImagePath, destDir string) (savedPath string, err error) {
	key := NormalizeLogoKey(channelName)
	if key == "" {
		return "", errors.New("导入台标失败：频道名称为空")
	}
	if strings.TrimSpace(destDir) == "" {
		dir, dirErr := DefaultCustomLogoDir()
		if dirErr != nil {
			return "", fmt.Errorf("导入台标失败：无法定位配置目录：%w", dirErr)
		}
		destDir = dir
	}
	img, err := decodeImportedLogoImage(srcImagePath)
	if err != nil {
		return "", err
	}
	scaled := fitLogoImage(img, maxImportLogoEdge)
	var buf bytes.Buffer
	if encErr := moegopng.Encode(&buf, scaled); encErr != nil {
		return "", fmt.Errorf("导入台标失败：编码 PNG 出错：%w", encErr)
	}
	base := customLogoStem(key) + ".png"
	return writeLogoFileAtomic(destDir, base, buf.Bytes())
}

// DeleteCustomChannelLogo removes the imported logo for channelName from
// destDir (DefaultCustomLogoDir when empty). Deleting a logo that does not
// exist is not an error, so callers can offer "remove" unconditionally.
func DeleteCustomChannelLogo(channelName, destDir string) error {
	key := NormalizeLogoKey(channelName)
	if key == "" {
		return errors.New("删除台标失败：频道名称为空")
	}
	if strings.TrimSpace(destDir) == "" {
		dir, err := DefaultCustomLogoDir()
		if err != nil {
			return fmt.Errorf("删除台标失败：无法定位配置目录：%w", err)
		}
		destDir = dir
	}
	p := filepath.Join(destDir, customLogoStem(key)+".png")
	if err := winproc.RetrySharingViolation(func() error { return os.Remove(p) }); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除台标失败：%w", err)
	}
	return nil
}

// decodeImportedLogoImage reads srcImagePath under the same hard bounds used
// for built-in logo assets, so a corrupt, unsupported, or dimension-bomb file
// is rejected before image.Decode can allocate its declared pixel buffer.
func decodeImportedLogoImage(srcImagePath string) (image.Image, error) {
	raw, _, err := readBoundedRegularFileWithInfo(srcImagePath, maxLogoFileBytes)
	if err != nil {
		return nil, fmt.Errorf("%w：%v", ErrUnreadableLogoImage, err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w：无法识别的图片数据", ErrUnreadableLogoImage)
	}
	switch format {
	case "png", "jpeg", "gif", "webp":
	default:
		return nil, fmt.Errorf("%w：不支持的图片格式 %q", ErrUnreadableLogoImage, format)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxLogoDimension || cfg.Height > maxLogoDimension ||
		int64(cfg.Width)*int64(cfg.Height) > maxLogoPixels {
		return nil, fmt.Errorf("%w：图片尺寸超出限制（%dx%d）", ErrUnreadableLogoImage, cfg.Width, cfg.Height)
	}
	img, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil || img == nil {
		return nil, fmt.Errorf("%w：图片解码失败", ErrUnreadableLogoImage)
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 ||
		b.Dx() > maxLogoDimension || b.Dy() > maxLogoDimension ||
		int64(b.Dx())*int64(b.Dy()) > maxLogoPixels {
		return nil, fmt.Errorf("%w：图片尺寸超出限制", ErrUnreadableLogoImage)
	}
	return img, nil
}

// fitLogoImage scales src down so its longest edge is at most maxEdge,
// preserving the aspect ratio. Smaller images are returned unchanged.
func fitLogoImage(src image.Image, maxEdge int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if maxEdge <= 0 || (w <= maxEdge && h <= maxEdge) {
		return src
	}
	scale := float64(maxEdge) / float64(max(w, h))
	nw := max(1, int(math.Round(float64(w)*scale)))
	nh := max(1, int(math.Round(float64(h)*scale)))
	dst := image.NewNRGBA(image.Rect(0, 0, nw, nh))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Src, nil)
	return dst
}

// customLogoHashPrefix marks collision-resistant custom-logo filenames whose
// stem is derived from the SHA-256 of the normalized channel key instead of
// embedding that key verbatim (see customLogoStem).
const customLogoHashPrefix = "h~"

// customLogoHashHexLen is the length of a lowercase hex SHA-256 digest.
const customLogoHashHexLen = sha256.Size * 2

// Legacy stems are kept short enough for every supported filesystem (so the
// ".png" suffix and temp prefixes still fit) and stay byte-for-byte identical
// to logos written by earlier versions, so existing imports keep resolving.
const (
	maxLegacyLogoStemBytes = 240
	maxLegacyLogoStemRunes = 64
)

// customLogoStem maps a normalized logo key (a NormalizeLogoKey result) to the
// on-disk file stem of that channel's imported logo, without the ".png"
// extension.
//
// Plain, filesystem-safe lowercase ASCII keys keep their legacy form for
// backward compatibility with logos imported by earlier versions. Every key
// that cannot round-trip through the directory scan unambiguously maps to "h~"
// + hex(SHA-256(key)): deterministic, unable to escape the logo directory, and
// effectively collision-free. Hashing covers dot-only names ("." and "..",
// which previously all collapsed onto the "channel" placeholder and could
// delete a real channel literally named "channel"), keys containing non-ASCII
// bytes (macOS HFS+/APFS compare filenames normalization-insensitively, so NFC
// "Café" (U+00E9) and NFD "Cafe" + U+0301 would overwrite one another),
// uppercase ASCII (folded by case-insensitive filesystems), path separators,
// reserved characters, trailing dots and over-long names. Import, delete and
// convention-backed resolver lookup all call this one helper, so a name such as
// "News/Local" is written and found under the same filename while remaining
// distinct from "News_Local".
func customLogoStem(key string) string {
	if legacyLogoStemOK(key) {
		return key
	}
	stem := hashedLogoStem(key)
	return string(stem[:])
}

func hashedLogoStem(key string) [len(customLogoHashPrefix) + customLogoHashHexLen]byte {
	sum := sha256.Sum256([]byte(key))
	var stem [len(customLogoHashPrefix) + customLogoHashHexLen]byte
	copy(stem[:], customLogoHashPrefix)
	hex.Encode(stem[len(customLogoHashPrefix):], sum[:])
	return stem
}

// isCustomLogoHashStem reports whether stem is exactly a hash-form custom-logo
// stem ("h~" followed by 64 lowercase hex digits). Any other "h~"-prefixed name
// falls through to the legacy scan path, so an older logo whose name merely
// starts with "h~" is still indexed normally.
func isCustomLogoHashStem(stem string) bool {
	if !strings.HasPrefix(stem, customLogoHashPrefix) ||
		len(stem) != len(customLogoHashPrefix)+customLogoHashHexLen {
		return false
	}
	for _, r := range stem[len(customLogoHashPrefix):] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// legacyLogoStemOK reports whether key may be used verbatim as a file stem and
// still be indexed back to exactly the same key by the directory scan, without
// aliasing any other key on a supported filesystem.
func legacyLogoStemOK(key string) bool {
	if key == "" || isCustomLogoHashStem(key) {
		return false
	}
	// Dot-only names cannot be file stems at all: "." and ".." address the
	// directory itself and longer runs are destroyed by the trailing-dot trim
	// below. They are hashed so they can never collide with a real channel
	// literally named "channel", which owns the plain "channel.png" filename
	// earlier versions used as the dot-only fallback (deleting one used to
	// delete the other).
	if strings.Trim(key, ".") == "" {
		return false
	}
	if len(key) > maxLegacyLogoStemBytes || utf8.RuneCountInString(key) > maxLegacyLogoStemRunes {
		return false
	}
	// Windows reserves device names in every directory, even with an extension
	// appended ("con.png" still addresses the console), so they can never be
	// written as ordinary files. The prefix before the first '.' is what Windows
	// checks, so "con.hd" must hash too.
	if windowsReservedDeviceStem(key) {
		return false
	}
	// sanitizeLogoFileKey historically trimmed trailing dots/spaces; a key that
	// does not survive that trim cannot be stored verbatim and found again.
	if strings.TrimRight(key, ". ") != key {
		return false
	}
	for _, r := range key {
		switch {
		case r > 0x7f:
			// macOS HFS+/APFS compare filenames normalization-insensitively, so
			// composed "Café" (U+00E9) and decomposed "Cafe" + U+0301 would be
			// the same file and one channel's import would silently overwrite
			// the other's. Hash every key containing non-ASCII bytes.
			return false
		case r >= 'A' && r <= 'Z':
			// Case-insensitive filesystems (macOS, Windows) would fold an
			// uppercase stem onto a different channel's lowercase one.
			// NormalizeLogoKey already lowercases, so this only guards direct
			// callers that bypass normalization.
			return false
		case r == '/' || r == '\\' || r == ':' || r == '*' ||
			r == '?' || r == '"' || r == '<' || r == '>' || r == '|' ||
			r < 0x20 || r == 0x7f:
			return false
		}
	}
	// The scan normalizes the on-disk stem before indexing it; a key that is
	// not a fixed point of NormalizeLogoKey would otherwise be stored under a
	// different lookup key than the one ResolvePath computes.
	return NormalizeLogoKey(key) == key
}

// windowsReservedDeviceStem reports whether key's first dot-separated component
// is a Windows reserved device name: CON, PRN, AUX, NUL, COM1-COM9 or
// LPT1-LPT9, case-insensitively. Windows resolves these names to devices in
// every directory with or without an extension, so they must hash instead of
// being used verbatim ("h~<sha256>.png" is a normal file).
func windowsReservedDeviceStem(key string) bool {
	base := key
	if idx := strings.IndexByte(base, '.'); idx >= 0 {
		base = base[:idx]
	}
	switch strings.ToLower(base) {
	case "con", "prn", "aux", "nul":
		return true
	}
	if len(base) == 4 {
		switch strings.ToLower(base[:3]) {
		case "com", "lpt":
			return base[3] >= '1' && base[3] <= '9'
		}
	}
	return false
}

// writeLogoFileAtomic commits data to destDir/base through a temporary file in
// the same directory followed by os.Rename, so a crash mid-write never leaves a
// truncated logo that the resolver would index. The file is created 0600.
func writeLogoFileAtomic(destDir, base string, data []byte) (string, error) {
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return "", fmt.Errorf("导入台标失败：创建目录出错：%w", err)
	}
	tmp, err := os.CreateTemp(destDir, "tmp-logo-*")
	if err != nil {
		return "", fmt.Errorf("导入台标失败：创建临时文件出错：%w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("导入台标失败：写入临时文件出错：%w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("导入台标失败：设置权限出错：%w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", fmt.Errorf("导入台标失败：同步文件出错：%w", err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("导入台标失败：关闭临时文件出错：%w", err)
	}
	dest := filepath.Join(destDir, base)
	if err := winproc.RetrySharingViolation(func() error { return os.Rename(tmpName, dest) }); err != nil {
		return "", fmt.Errorf("导入台标失败：保存台标出错：%w", err)
	}
	committed = true
	return dest, nil
}
