// Package winurlhandler implements the exact-ownership registry logic the
// Windows installer uses for shared URL schemes such as aptv://.
//
// Windows Installer removes the registry rows a package authored even when
// another application has since replaced them, so the MSI cannot decide by
// itself whether an uninstall still owns a handler. The installer captures the
// handler before its own rows are removed and restores the captured values
// afterwards unless the captured command is exactly the command this package
// installed.
//
// The capture is transaction-scoped: each custom action passes the Windows
// Installer property [ProductCode], resolved at install time rather than baked
// into the package, and the helper stores the state in a per-user private
// directory under %LOCALAPPDATA%\BingganTV\urlscheme-state. The file is only
// ever trusted for the registry values HandlerValues derives from the validated
// scheme. A capture for another scheme, one that names any other key or value
// name, or malformed data is an error, never a silent success.
package winurlhandler

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// Registry value types. The numbers are the winreg constants, kept here so the
// capture and restore logic compiles and is testable on every platform; the
// Windows backend preserves the exact type and raw bytes.
const (
	typeSZ       uint32 = 1  // REG_SZ
	typeExpandSZ uint32 = 2  // REG_EXPAND_SZ
	typeBinary   uint32 = 3  // REG_BINARY
	typeDWORD    uint32 = 4  // REG_DWORD
	typeMultiSZ  uint32 = 7  // REG_MULTI_SZ
	typeQWORD    uint32 = 11 // REG_QWORD
)

const (
	stateVersion = 1
	// maxStateBytes caps one captured registry value. Commands are a few
	// hundred bytes; this only stops a hostile value from ballooning memory.
	maxStateBytes = 1 << 20
	// maxCaptureStateBytes caps the complete marshaled capture, and restore
	// applies the same limit. Capture fails before writing anything when the
	// serialized JSON would exceed it, so it can never write a state file that
	// restore later rejects and leaves a foreign handler removed.
	maxCaptureStateBytes = 2 << 20
	stateFilePerms       = 0o600
	maxTransactionLength = 128
)

// ValueRef identifies one registry value Windows Installer removes on
// uninstall: the scheme key's default value, its URL Protocol flag, the
// DefaultIcon command and the shell open command.
type ValueRef struct {
	Key  string
	Name string
}

// HandlerValues returns the registry values the installer authors for a shared
// URL scheme, in the order the MSI writes them.
func HandlerValues(scheme string) []ValueRef {
	base := `Software\Classes\` + scheme
	return []ValueRef{
		{Key: base, Name: ""},
		{Key: base, Name: "URL Protocol"},
		{Key: base + `\DefaultIcon`, Name: ""},
		{Key: base + `\shell\open\command`, Name: ""},
	}
}

// MarkerKey is where the installer records the exact command it wrote, so a
// later install or uninstall can compare against it instead of matching a
// substring.
func MarkerKey(scheme string) string { return `Software\binggantv\UrlProtocols\` + scheme }

// Owned reports whether existing is exactly the command this package writes.
// The comparison is case-insensitive because Windows paths are, but it is not
// a substring match: a foreign command that merely mentions binggantv.exe, such
// as `"C:\Other\player.exe" --import binggantv.exe "%1"`, is not ours.
func Owned(existing, expected string) bool {
	return existing != "" && expected != "" && strings.EqualFold(existing, expected)
}

// NeedsRestoreCommand reports whether captured handler values must be put back
// after Windows Installer removed the values it authored. present reports
// whether shell\open\command existed at capture time, even when its value has a
// non-string type, and command is its decoded string when the type is a string.
// A live command that is not exactly ours is a foreign handler and must survive
// our uninstall; a scheme without an open command has no live handler to
// preserve.
func NeedsRestoreCommand(present bool, command, marker string) bool {
	if !present {
		return false
	}
	if command == "" {
		// The value exists but is empty or not a string. It is not a command
		// this package could have written, so keep the registry as it was.
		return true
	}
	return !Owned(command, marker)
}

// registryValue is one captured registry value: its exact type and the raw
// bytes the registry stored, so restore can write back REG_EXPAND_SZ,
// REG_DWORD, REG_MULTI_SZ, REG_BINARY and anything else unchanged.
type registryValue struct {
	Type uint32 `json:"type"`
	Data []byte `json:"data,omitempty"`
}

// valueStore is the registry surface the helper needs. Tests use an in-memory
// implementation; the real one lives in registry_windows.go.
type valueStore interface {
	read(key, name string) (registryValue, bool, error)
	write(key, name string, value registryValue) error
	remove(key, name string) error
}

type capturedValue struct {
	Key    string        `json:"key"`
	Name   string        `json:"name"`
	Exists bool          `json:"exists"`
	Value  registryValue `json:"value"`
}

type state struct {
	Version int             `json:"version"`
	Scheme  string          `json:"scheme"`
	Marker  string          `json:"marker"`
	Values  []capturedValue `json:"values"`
}

func refPath(ref ValueRef) string {
	if ref.Name == "" {
		return ref.Key + `\(default)`
	}
	return ref.Key + `\` + ref.Name
}

func validScheme(scheme string) bool {
	if scheme == "" || len(scheme) > 64 {
		return false
	}
	for i := 0; i < len(scheme); i++ {
		c := scheme[i]
		valid := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '+' || c == '.' || c == '-'
		if !valid || (i == 0 && (c < 'a' || c > 'z')) {
			return false
		}
	}
	return true
}

// validTransaction accepts the identifier the MSI passes at install time. The
// packager passes [ProductCode], which Windows Installer expands to a braced
// GUID; a test may pass any short token. The identifier is hashed into the
// state file name, so it can never contain a path separator or escape the
// private state directory.
func validTransaction(transaction string) bool {
	if transaction == "" || len(transaction) > maxTransactionLength {
		return false
	}
	for i := 0; i < len(transaction); i++ {
		c := transaction[i]
		valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '{' || c == '}' || c == '-' || c == '_' || c == '.'
		if !valid {
			return false
		}
	}
	return true
}

// stateFilePath derives the capture file name from the transaction identifier
// with SHA-256, so a runtime identifier such as {ProductCode} becomes a fixed
// lowercase hex component and the scheme stays the only other name part.
func stateFilePath(stateDir, scheme, transaction string) (string, error) {
	if !filepath.IsAbs(stateDir) {
		return "", fmt.Errorf("state directory %q is not absolute", stateDir)
	}
	sum := sha256.Sum256([]byte(transaction))
	return filepath.Join(stateDir, "binggantv-urlscheme-"+hex.EncodeToString(sum[:])+"-"+scheme+".json"), nil
}

// stateDirectorySDDL is the protected DACL applied to the private capture
// directory on Windows: no inherited ACEs, and only the installing user,
// SYSTEM and Administrators may read or write it. Every ACE carries both
// OBJECT_INHERIT_ACE and CONTAINER_INHERIT_ACE (OICI), so files created in the
// directory and directories created below it inherit the same owner-only DACL,
// which os.Chmod(0600) alone cannot do on Windows.
func stateDirectorySDDL(sid string) string {
	return "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid + ")"
}

// stateDirectoryComponents are the app-owned directory names below the trusted
// base directory (%LOCALAPPDATA%). The Windows backend validates each one, in
// this order, for reparse points before it creates anything beneath it.
func stateDirectoryComponents() []string {
	return []string{"BingganTV", "urlscheme-state"}
}

// stateDirectoryPath returns the private capture directory under base.
func stateDirectoryPath(base string) string {
	parts := append([]string{base}, stateDirectoryComponents()...)
	return filepath.Join(parts...)
}

// walkStateDirectoryComponents visits the app-owned components below base in
// parent-before-child order. A visit error stops the walk, so a rejected
// parent (for example a junction) is never followed into a child directory.
func walkStateDirectoryComponents(base string, visit func(string) error) (string, error) {
	current := base
	for _, component := range stateDirectoryComponents() {
		current = filepath.Join(current, component)
		if err := visit(current); err != nil {
			return current, err
		}
	}
	return current, nil
}

func commandValueRef(scheme string) ValueRef {
	values := HandlerValues(scheme)
	return values[len(values)-1]
}

// stringValue decodes a REG_SZ or REG_EXPAND_SZ value. It reports false for
// any other type or a byte length that cannot be UTF-16, so a malformed value
// is never mistaken for the command this package wrote.
func stringValue(value registryValue) (string, bool) {
	switch value.Type {
	case typeSZ, typeExpandSZ:
	default:
		return "", false
	}
	if len(value.Data) == 0 {
		return "", true
	}
	if len(value.Data)%2 != 0 {
		return "", false
	}
	units := make([]uint16, len(value.Data)/2)
	for i := range units {
		units[i] = binary.LittleEndian.Uint16(value.Data[2*i:])
	}
	return strings.TrimRight(string(utf16.Decode(units)), "\x00"), true
}

func readStateFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("capture %s is not a regular file", path)
	}
	if info.Size() > maxCaptureStateBytes {
		return nil, fmt.Errorf("capture %s is larger than %d bytes", path, maxCaptureStateBytes)
	}
	opened, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer opened.Close()
	// Read through the same cap capture enforces, so a file that grows after
	// the Lstat check cannot be read without bound.
	data, err := io.ReadAll(io.LimitReader(opened, maxCaptureStateBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxCaptureStateBytes {
		return nil, fmt.Errorf("capture %s is larger than %d bytes", path, maxCaptureStateBytes)
	}
	return data, nil
}

func writeStateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("capture %s is not a regular file", path)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Write a fresh private file and rename it over the target. Renaming
	// replaces any link that appeared after the Lstat check instead of
	// following it, so a planted symlink can never redirect the capture.
	tmp, err := os.CreateTemp(dir, ".binggantv-capture-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(stateFilePerms); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// capture records the current handler and the marker this package installed
// before Windows Installer removes the values it authored.
func capture(store valueStore, scheme, stateFile string) error {
	captured := state{Version: stateVersion, Scheme: scheme}
	marker, markerExists, err := store.read(MarkerKey(scheme), "")
	if err != nil {
		return err
	}
	if markerExists {
		if len(marker.Data) > maxStateBytes {
			return fmt.Errorf("registry marker %s is too large to capture", MarkerKey(scheme))
		}
		if text, ok := stringValue(marker); ok {
			captured.Marker = text
		}
	}
	for _, ref := range HandlerValues(scheme) {
		value, exists, err := store.read(ref.Key, ref.Name)
		if err != nil {
			return err
		}
		if exists && len(value.Data) > maxStateBytes {
			return fmt.Errorf("registry value %s is too large to capture", refPath(ref))
		}
		captured.Values = append(captured.Values, capturedValue{
			Key: ref.Key, Name: ref.Name, Exists: exists, Value: value,
		})
	}
	data, err := json.Marshal(captured)
	if err != nil {
		return err
	}
	// Restore enforces the same limit on the file it reads. Checking the
	// marshaled JSON here, before anything is written, keeps the uninstall
	// transaction from removing registry rows it could then not restore.
	if len(data) > maxCaptureStateBytes {
		return fmt.Errorf("capture state for scheme %q is %d bytes, larger than the %d-byte limit", scheme, len(data), maxCaptureStateBytes)
	}
	return writeStateFile(stateFile, data)
}

// normalizeCaptured validates the capture against the strict allowlist derived
// from scheme and returns its values in HandlerValues order. Registry keys are
// case-insensitive, so the comparison is too, but every key and value name is
// replaced with the canonical one before it is used for a write.
func normalizeCaptured(captured *state, scheme string) ([]capturedValue, error) {
	if captured.Version != stateVersion {
		return nil, fmt.Errorf("unsupported capture version %d", captured.Version)
	}
	if captured.Scheme != scheme {
		return nil, fmt.Errorf("capture is for scheme %q, not %q", captured.Scheme, scheme)
	}
	expected := HandlerValues(scheme)
	if len(captured.Values) != len(expected) {
		return nil, fmt.Errorf("capture holds %d registry values, want %d", len(captured.Values), len(expected))
	}
	normalized := make([]capturedValue, len(expected))
	seen := make([]bool, len(expected))
	for _, value := range captured.Values {
		index := -1
		for i, ref := range expected {
			if strings.EqualFold(value.Key, ref.Key) && strings.EqualFold(value.Name, ref.Name) {
				index = i
				break
			}
		}
		if index < 0 {
			return nil, fmt.Errorf("capture names unexpected registry value %s",
				refPath(ValueRef{Key: value.Key, Name: value.Name}))
		}
		if seen[index] {
			return nil, fmt.Errorf("capture repeats registry value %s", refPath(expected[index]))
		}
		seen[index] = true
		if len(value.Value.Data) > maxStateBytes {
			return nil, fmt.Errorf("capture value %s is too large", refPath(expected[index]))
		}
		if !value.Exists && (value.Value.Type != 0 || len(value.Value.Data) != 0) {
			return nil, fmt.Errorf("capture marks %s absent but carries data", refPath(expected[index]))
		}
		value.Key = expected[index].Key
		value.Name = expected[index].Name
		normalized[index] = value
	}
	for i, ok := range seen {
		if !ok {
			return nil, fmt.Errorf("capture is missing registry value %s", refPath(expected[i]))
		}
	}
	return normalized, nil
}

// restore puts a foreign handler back after Windows Installer removed the
// values it authored. When the captured command is exactly the marker command
// the handler is ours and is left removed. A live marker that names the live
// command means a major upgrade installed the new handler after the capture,
// so that handler is kept instead of the captured one. Malformed or unreadable
// captures are an error: treating them as success would silently drop a
// foreign handler.
func restore(store valueStore, scheme, stateFile string) error {
	data, err := readStateFile(stateFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var captured state
	if err := json.Unmarshal(data, &captured); err != nil {
		return fmt.Errorf("capture %s is corrupt: %w", stateFile, err)
	}
	values, err := normalizeCaptured(&captured, scheme)
	if err != nil {
		return fmt.Errorf("capture %s is not usable: %w", stateFile, err)
	}
	commandRef := commandValueRef(scheme)

	// During a major upgrade the capture runs before the old product is
	// removed, so a legacy (pre-marker) handler is captured without a marker.
	// The new package then installs its own handler and marker. When the live
	// command is exactly what the live marker names, this restore must not put
	// the captured legacy value back over the freshly installed one. A
	// foreign handler, or the uninstall case where Windows Installer removed
	// the marker, falls through to the captured decision below.
	if markerValue, ok, err := store.read(MarkerKey(scheme), ""); err != nil {
		return err
	} else if ok {
		if marker, ok := stringValue(markerValue); ok && marker != "" {
			if liveValue, ok, err := store.read(commandRef.Key, commandRef.Name); err != nil {
				return err
			} else if ok {
				if live, ok := stringValue(liveValue); ok && Owned(live, marker) {
					if err := os.Remove(stateFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
						return err
					}
					return nil
				}
			}
		}
	}

	command := ""
	present := false
	for i, ref := range HandlerValues(scheme) {
		if ref != commandRef {
			continue
		}
		present = values[i].Exists
		if present {
			if text, ok := stringValue(values[i].Value); ok {
				command = text
			}
		}
		break
	}
	if NeedsRestoreCommand(present, command, captured.Marker) {
		for i, ref := range HandlerValues(scheme) {
			value := values[i]
			if value.Exists {
				if err := store.write(ref.Key, ref.Name, value.Value); err != nil {
					return err
				}
				continue
			}
			if err := store.remove(ref.Key, ref.Name); err != nil {
				return err
			}
		}
	}
	if err := os.Remove(stateFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func run(args []string, store valueStore, stateDir string) int {
	flags := flag.NewFlagSet("winurlhandler", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	scheme := flags.String("scheme", "", "URL scheme to manage")
	transaction := flags.String("transaction", "", "install transaction identifier")
	captureMode := flags.Bool("capture", false, "capture the current handler before uninstall")
	restoreMode := flags.Bool("restore", false, "restore a foreign handler after uninstall")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || !validScheme(*scheme) || !validTransaction(*transaction) || *captureMode == *restoreMode {
		fmt.Fprintln(os.Stderr, "usage: winurlhandler --capture|--restore --scheme <scheme> --transaction <identifier>")
		return 2
	}
	stateFile, err := stateFilePath(stateDir, *scheme, *transaction)
	if err != nil {
		fmt.Fprintf(os.Stderr, "winurlhandler: %v\n", err)
		return 1
	}
	if *captureMode {
		err = capture(store, *scheme, stateFile)
	} else {
		err = restore(store, *scheme, stateFile)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "winurlhandler: %v\n", err)
		return 1
	}
	return 0
}

// Main runs the helper and returns a process exit code.
func Main(args []string) int {
	stateDir, err := stateDirectory()
	if err != nil {
		fmt.Fprintf(os.Stderr, "winurlhandler: %v\n", err)
		return 1
	}
	return run(args, systemStore{}, stateDir)
}
