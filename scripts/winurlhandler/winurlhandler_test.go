package winurlhandler

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
)

const testTransaction = "0123456789abcdef0123456789abcdef"

type mockStore struct {
	values  map[ValueRef]registryValue
	writes  []ValueRef
	removes []ValueRef
	readErr error
}

func newMockStore() *mockStore {
	return &mockStore{values: make(map[ValueRef]registryValue)}
}

func (m *mockStore) read(key, name string) (registryValue, bool, error) {
	if m.readErr != nil {
		return registryValue{}, false, m.readErr
	}
	value, ok := m.values[ValueRef{Key: key, Name: name}]
	return value, ok, nil
}

func (m *mockStore) write(key, name string, value registryValue) error {
	m.writes = append(m.writes, ValueRef{Key: key, Name: name})
	m.values[ValueRef{Key: key, Name: name}] = value
	return nil
}

func (m *mockStore) remove(key, name string) error {
	m.removes = append(m.removes, ValueRef{Key: key, Name: name})
	delete(m.values, ValueRef{Key: key, Name: name})
	return nil
}

// utf16Value encodes text the way the registry stores REG_SZ/REG_EXPAND_SZ:
// little-endian UTF-16 with a trailing NUL.
func utf16Value(text string) []byte {
	var data []byte
	for _, unit := range utf16.Encode([]rune(text + "\x00")) {
		data = binary.LittleEndian.AppendUint16(data, unit)
	}
	return data
}

func stateFile(t *testing.T, dir, scheme, nonce string) string {
	t.Helper()
	path, err := stateFilePath(dir, scheme, nonce)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func readCapturedState(t *testing.T, path string) state {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var captured state
	if err := json.Unmarshal(data, &captured); err != nil {
		t.Fatal(err)
	}
	return captured
}

func seedHandler(t *testing.T, store *mockStore, scheme, command string, commandType uint32, marker string) {
	t.Helper()
	refs := HandlerValues(scheme)
	store.values[refs[0]] = registryValue{Type: typeSZ, Data: utf16Value("URL:" + scheme + " Protocol")}
	store.values[refs[1]] = registryValue{Type: typeSZ, Data: utf16Value("")}
	store.values[refs[2]] = registryValue{Type: typeSZ, Data: utf16Value(`"C:\Apps\binggantv.exe",0`)}
	store.values[refs[3]] = registryValue{Type: commandType, Data: utf16Value(command)}
	if marker != "" {
		store.values[ValueRef{Key: MarkerKey(scheme), Name: ""}] = registryValue{
			Type: typeSZ, Data: utf16Value(marker),
		}
	}
}

func TestValidSchemeAndTransaction(t *testing.T) {
	for _, scheme := range []string{
		"a", "aptv", "a1", "a+b", "a-b", "a.b", strings.Repeat("a", 64),
	} {
		if !validScheme(scheme) {
			t.Errorf("validScheme(%q) = false, want true", scheme)
		}
	}
	for _, scheme := range []string{
		"", "1a", "A", "aptv_", "a b", "a/b", "aptv\n", strings.Repeat("a", 65),
	} {
		if validScheme(scheme) {
			t.Errorf("validScheme(%q) = true, want false", scheme)
		}
	}
	for _, transaction := range []string{
		testTransaction,
		"{7F1D3C2A-9B44-4E6B-8C1D-5A2F0E9D7B31}",
		"20261203-120000",
	} {
		if !validTransaction(transaction) {
			t.Errorf("validTransaction(%q) = false, want true", transaction)
		}
	}
	for _, transaction := range []string{
		"", "with space", "../../../../../../../../../../../../../../",
		"a/b", "a\\b", strings.Repeat("a", maxTransactionLength+1),
	} {
		if validTransaction(transaction) {
			t.Errorf("validTransaction(%q) = true, want false", transaction)
		}
	}
}

func TestStateFilePathIsHashedPerTransaction(t *testing.T) {
	dir := t.TempDir()
	first, err := stateFilePath(dir, "aptv", testTransaction)
	if err != nil {
		t.Fatal(err)
	}
	second, err := stateFilePath(dir, "aptv", "{7F1D3C2A-9B44-4E6B-8C1D-5A2F0E9D7B31}")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Errorf("different transactions must not share a state file: %q", first)
	}
	if strings.ContainsAny(filepath.Base(first), "/\\") || !strings.HasSuffix(first, "-aptv.json") {
		t.Errorf("state file name is not a safe per-scheme file: %q", first)
	}
	if _, err := stateFilePath("relative", "aptv", testTransaction); err == nil {
		t.Error("a relative state directory must be rejected")
	}
	full := strings.Repeat("a", maxTransactionLength)
	if _, err := stateFilePath(dir, "aptv", full); err != nil {
		t.Errorf("a maximal transaction identifier must still produce a path: %v", err)
	}
}

// TestStateDirectorySDDLInheritsOwnerOnlyDACL pins the exact SDDL applied to
// the capture directory. Every ACE must carry OICI: without the inheritance
// flags the capture file created inside would keep whatever access the parent
// grants, and another local user could read a captured foreign handler.
func TestStateDirectorySDDLInheritsOwnerOnlyDACL(t *testing.T) {
	const sid = "S-1-5-21-1004336348-1177238915-682003330-1001"
	want := "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;FA;;;" + sid + ")"
	got := stateDirectorySDDL(sid)
	if got != want {
		t.Fatalf("stateDirectorySDDL(%q) = %q, want %q", sid, got, want)
	}
	if n := strings.Count(got, "(A;OICI;"); n != 3 {
		t.Errorf("state directory DACL has %d inheritable ACEs, want 3: %q", n, got)
	}
	if strings.Contains(got, "(A;;") {
		t.Errorf("state directory DACL has an ACE without OICI flags: %q", got)
	}
	if !strings.Contains(got, "(A;OICI;FA;;;"+sid+")") {
		t.Errorf("state directory DACL must name the installing user: %q", got)
	}
	if !strings.HasPrefix(got, "D:P") {
		t.Errorf("state directory DACL must be protected from inherited ACEs: %q", got)
	}
}

func TestRunRejectsInvalidArguments(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"capture and restore", []string{"--capture", "--restore", "--scheme", "aptv", "--transaction", testTransaction}},
		{"neither mode", []string{"--scheme", "aptv", "--transaction", testTransaction}},
		{"trailing positional", []string{"--capture", "--scheme", "aptv", "--transaction", testTransaction, "extra"}},
		{"missing transaction", []string{"--capture", "--scheme", "aptv"}},
		{"bad transaction", []string{"--capture", "--scheme", "aptv", "--transaction", "not a transaction"}},
		{"path in transaction", []string{"--capture", "--scheme", "aptv", "--transaction", "../escape"}},
		{"missing scheme", []string{"--capture", "--transaction", testTransaction}},
		{"long scheme", []string{"--capture", "--scheme", strings.Repeat("a", 65), "--transaction", testTransaction}},
		{"invalid scheme", []string{"--capture", "--scheme", "1aptv", "--transaction", testTransaction}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMockStore()
			if code := run(tc.args, store, dir); code != 2 {
				t.Errorf("run(%q) = %d, want 2", tc.args, code)
			}
			if len(store.writes) != 0 {
				t.Errorf("invalid arguments must not touch the registry: %+v", store.writes)
			}
		})
	}
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, newMockStore(), "relative"); code != 1 {
		t.Errorf("a relative temp directory must fail, got %d", code)
	}
}

func TestCapturePreservesExactRegistryValueTypes(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	const command = `%LOCALAPPDATA%\Programs\binggantv\binggantv.exe "%1"`
	const marker = `"C:\Users\me\AppData\Local\Programs\binggantv\binggantv.exe" "%1"`
	seedHandler(t, store, "aptv", command, typeExpandSZ, marker)

	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture failed with %d", code)
	}
	path := stateFile(t, dir, "aptv", testTransaction)
	captured := readCapturedState(t, path)
	if captured.Version != stateVersion || captured.Scheme != "aptv" || captured.Marker != marker {
		t.Fatalf("unexpected capture header: %+v", captured)
	}
	refs := HandlerValues("aptv")
	if len(captured.Values) != len(refs) {
		t.Fatalf("capture has %d values, want %d", len(captured.Values), len(refs))
	}
	for i, ref := range refs {
		value := captured.Values[i]
		if value.Key != ref.Key || value.Name != ref.Name || !value.Exists {
			t.Errorf("captured value %d = %+v, want %s", i, value, refPath(ref))
			continue
		}
		want, _ := store.values[ref]
		if value.Value.Type != want.Type || string(value.Value.Data) != string(want.Data) {
			t.Errorf("captured value %s lost its type or bytes: got %+v, want %+v", refPath(ref), value.Value, want)
		}
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != stateFilePerms {
			t.Errorf("capture mode = %v, want %v", info.Mode().Perm(), os.FileMode(stateFilePerms))
		}
	}
}

func TestRestoreForeignHandlerWithExpandStringType(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	const command = `%OTHERAPPDATA%\player.exe "%1"`
	const marker = `"C:\Users\me\AppData\Local\Programs\binggantv\binggantv.exe" "%1"`
	seedHandler(t, store, "aptv", command, typeExpandSZ, marker)
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture failed with %d", code)
	}

	// Simulate Windows Installer removing every row it authored.
	store.values = make(map[ValueRef]registryValue)
	store.writes = nil
	store.removes = nil

	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("restore failed with %d", code)
	}
	refs := HandlerValues("aptv")
	if len(store.writes) != len(refs) {
		t.Fatalf("restore wrote %d values, want %d: %+v", len(store.writes), len(refs), store.writes)
	}
	for i, ref := range refs {
		value, ok := store.values[ref]
		if !ok {
			t.Errorf("restore did not write %s", refPath(ref))
			continue
		}
		if i == len(refs)-1 {
			if value.Type != typeExpandSZ {
				t.Errorf("shell open command type = %d, want REG_EXPAND_SZ (%d)", value.Type, typeExpandSZ)
			}
			if text, _ := stringValue(value); text != command {
				t.Errorf("restored command = %q, want %q", text, command)
			}
		}
	}
	if _, err := os.Stat(stateFile(t, dir, "aptv", testTransaction)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("restore must remove the capture file, got %v", err)
	}
}

func TestRestoreOwnedHandlerIsLeftRemoved(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	const command = `"C:\Users\me\AppData\Local\Programs\binggantv\binggantv.exe" "%1"`
	seedHandler(t, store, "aptv", command, typeSZ, command)
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture failed with %d", code)
	}
	store.values = make(map[ValueRef]registryValue)

	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("restore failed with %d", code)
	}
	if len(store.writes) != 0 || len(store.removes) != 0 {
		t.Errorf("an owned handler must stay removed: writes=%+v removes=%+v", store.writes, store.removes)
	}
	if _, err := os.Stat(stateFile(t, dir, "aptv", testTransaction)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("restore must remove the capture file, got %v", err)
	}
}

func TestRestoreUpgradeKeepsNewlyInstalledHandler(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	const legacy = `"C:\Users\me\AppData\Local\Programs\binggantv\binggantv.exe" "%1"`
	// A release that predates the ownership marker installed this handler, so
	// the capture carries no marker and the restore cannot compare against it.
	seedHandler(t, store, "aptv", legacy, typeSZ, "")
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture failed with %d", code)
	}

	// RemoveExistingProducts deletes the old rows, then the new package
	// installs the same command and records its own marker.
	store.values = make(map[ValueRef]registryValue)
	seedHandler(t, store, "aptv", legacy, typeSZ, legacy)
	store.writes = nil
	store.removes = nil

	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("restore failed with %d", code)
	}
	if len(store.writes) != 0 || len(store.removes) != 0 {
		t.Errorf("an upgrade that installed the new handler must not be reverted: writes=%+v removes=%+v", store.writes, store.removes)
	}
	if _, err := os.Stat(stateFile(t, dir, "aptv", testTransaction)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("restore must remove the capture file, got %v", err)
	}
}

func TestRestoreNonStringCommandIsPreserved(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	refs := HandlerValues("aptv")
	store.values[refs[3]] = registryValue{Type: typeDWORD, Data: []byte{0x2a, 0, 0, 0}}
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture failed with %d", code)
	}
	store.values = make(map[ValueRef]registryValue)
	store.writes = nil
	store.removes = nil

	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("restore failed with %d", code)
	}
	value, ok := store.values[refs[3]]
	if !ok || value.Type != typeDWORD || string(value.Data) != string([]byte{0x2a, 0, 0, 0}) {
		t.Errorf("a non-string command value must be restored unchanged, got %+v (present=%v)", value, ok)
	}
	for _, ref := range refs[:3] {
		if !containsRef(store.removes, ref) {
			t.Errorf("a value that did not exist must be removed on restore: %s", refPath(ref))
		}
	}
}

func containsRef(refs []ValueRef, want ValueRef) bool {
	for _, ref := range refs {
		if ref == want {
			return true
		}
	}
	return false
}

func TestRestoreMissingCaptureIsNoOp(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("restore without a capture = %d, want 0", code)
	}
	if len(store.writes) != 0 || len(store.removes) != 0 {
		t.Errorf("restore without a capture must not touch the registry")
	}
}

func TestRestoreCorruptCaptureFails(t *testing.T) {
	dir := t.TempDir()
	path := stateFile(t, dir, "aptv", testTransaction)
	if err := os.WriteFile(path, []byte("{not json"), stateFilePerms); err != nil {
		t.Fatal(err)
	}
	store := newMockStore()
	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 1 {
		t.Fatalf("corrupt capture = %d, want 1", code)
	}
	if len(store.writes) != 0 || len(store.removes) != 0 {
		t.Errorf("a corrupt capture must not touch the registry")
	}
}

func TestRestoreRejectsTaintedCaptures(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	seedHandler(t, store, "aptv", `"C:\Other\player.exe" "%1"`, typeSZ, "")
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture failed with %d", code)
	}
	path := stateFile(t, dir, "aptv", testTransaction)
	valid := readCapturedState(t, path)

	clone := func() state {
		copied := valid
		copied.Values = append([]capturedValue(nil), valid.Values...)
		return copied
	}
	for _, tc := range []struct {
		name   string
		mutate func(*state)
	}{
		{"unexpected-value", func(s *state) {
			s.Values[2] = capturedValue{Key: `Software\Microsoft\Windows\CurrentVersion\Run`, Name: "BingganTV", Exists: true,
				Value: registryValue{Type: typeSZ, Data: utf16Value("evil.exe")}}
		}},
		{"wrong-scheme", func(s *state) { s.Scheme = "kankan" }},
		{"duplicate-value", func(s *state) { s.Values[3] = s.Values[0] }},
		{"format-version", func(s *state) { s.Version = 99 }},
		{"absent-with-data", func(s *state) { s.Values[0].Exists = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := clone()
			tc.mutate(&captured)
			data, err := json.Marshal(captured)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, stateFilePerms); err != nil {
				t.Fatal(err)
			}
			fresh := newMockStore()
			if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, fresh, dir); code != 1 {
				t.Fatalf("%s capture = %d, want 1", tc.name, code)
			}
			if len(fresh.writes) != 0 || len(fresh.removes) != 0 {
				t.Errorf("a rejected capture must not touch the registry: writes=%+v removes=%+v", fresh.writes, fresh.removes)
			}
		})
	}
}

func TestCaptureReplacesStaleStateFile(t *testing.T) {
	dir := t.TempDir()
	path := stateFile(t, dir, "aptv", testTransaction)
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	store := newMockStore()
	seedHandler(t, store, "aptv", `"C:\Other\player.exe" "%1"`, typeSZ, "")
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture over a stale file failed with %d", code)
	}
	captured := readCapturedState(t, path)
	if captured.Version != stateVersion || captured.Scheme != "aptv" {
		t.Errorf("stale capture was not replaced: %+v", captured)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != stateFilePerms {
			t.Errorf("capture mode = %v, want %v", info.Mode().Perm(), os.FileMode(stateFilePerms))
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".binggantv-capture-") {
			t.Errorf("capture left a temporary file behind: %s", entry.Name())
		}
	}
}

func TestRestoreRejectsSymlinkCapture(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks requires extra privileges on Windows")
	}
	dir := t.TempDir()
	store := newMockStore()
	seedHandler(t, store, "aptv", `"C:\Other\player.exe" "%1"`, typeSZ, "")
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 0 {
		t.Fatalf("capture failed with %d", code)
	}
	real := stateFile(t, dir, "aptv", testTransaction)
	otherTransaction := strings.Repeat("f", 32)
	link := stateFile(t, dir, "aptv", otherTransaction)
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	fresh := newMockStore()
	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", otherTransaction}, fresh, dir); code != 1 {
		t.Fatalf("symlink capture = %d, want 1", code)
	}
	if len(fresh.writes) != 0 || len(fresh.removes) != 0 {
		t.Errorf("a symlink capture must not touch the registry")
	}
}

func TestCaptureReadErrorFails(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	store.readErr = errors.New("registry unavailable")
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 1 {
		t.Fatalf("capture with a broken registry = %d, want 1", code)
	}
}

func TestNeedsRestoreCommand(t *testing.T) {
	const ours = `"C:\Users\me\AppData\Local\Programs\binggantv\binggantv.exe" "%1"`
	for _, tc := range []struct {
		name    string
		present bool
		command string
		marker  string
		restore bool
	}{
		{"absent", false, "", "", false},
		{"foreign", true, `"C:\Other\player.exe" "%1"`, ours, true},
		{"foreign-no-marker", true, `"C:\Other\player.exe" "%1"`, "", true},
		{"ours", true, ours, ours, false},
		{"ours-different-case", true, ours, strings.ToUpper(ours), false},
		{"present-but-not-a-string", true, "", ours, true},
	} {
		if got := NeedsRestoreCommand(tc.present, tc.command, tc.marker); got != tc.restore {
			t.Errorf("%s: NeedsRestoreCommand(%v, %q, %q) = %v, want %v",
				tc.name, tc.present, tc.command, tc.marker, got, tc.restore)
		}
	}
}

func TestStringValue(t *testing.T) {
	if text, ok := stringValue(registryValue{Type: typeSZ, Data: utf16Value("hello")}); !ok || text != "hello" {
		t.Errorf("REG_SZ decode = %q, %v", text, ok)
	}
	if text, ok := stringValue(registryValue{Type: typeExpandSZ, Data: utf16Value(`%TEMP%\x`)}); !ok || text != `%TEMP%\x` {
		t.Errorf("REG_EXPAND_SZ decode = %q, %v", text, ok)
	}
	if _, ok := stringValue(registryValue{Type: typeDWORD, Data: []byte{1, 0, 0, 0}}); ok {
		t.Error("a non-string type must not decode as a command")
	}
	if _, ok := stringValue(registryValue{Type: typeSZ, Data: []byte{0x41}}); ok {
		t.Error("an odd-length UTF-16 payload must not decode")
	}
}

// Capture and restore must agree on the serialized size limit. Four captured
// values each within the per-value cap expand past it once base64-encoded, so
// capture has to fail before writing anything: an uninstall that captured such
// a state file would later remove the handler rows and then refuse to restore
// them.
func TestCaptureRejectsSerializedStateRestoreWouldReject(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	for _, ref := range HandlerValues("aptv") {
		store.values[ref] = registryValue{Type: typeSZ, Data: make([]byte, maxStateBytes)}
	}
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 1 {
		t.Fatalf("oversized capture = %d, want 1", code)
	}
	if _, err := os.Stat(stateFile(t, dir, "aptv", testTransaction)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a rejected capture must not leave a state file, got %v", err)
	}
	if len(store.writes) != 0 || len(store.removes) != 0 {
		t.Errorf("a rejected capture must not touch the registry: writes=%+v removes=%+v", store.writes, store.removes)
	}
}

func TestCaptureCapsTheOwnershipMarker(t *testing.T) {
	dir := t.TempDir()
	store := newMockStore()
	store.values[ValueRef{Key: MarkerKey("aptv"), Name: ""}] = registryValue{
		Type: typeSZ, Data: make([]byte, maxStateBytes+2),
	}
	if code := run([]string{"--capture", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 1 {
		t.Fatalf("oversized marker capture = %d, want 1", code)
	}
	if _, err := os.Stat(stateFile(t, dir, "aptv", testTransaction)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a rejected capture must not leave a state file, got %v", err)
	}
}

func TestRestoreRejectsOversizedStateFile(t *testing.T) {
	dir := t.TempDir()
	path := stateFile(t, dir, "aptv", testTransaction)
	if err := os.WriteFile(path, make([]byte, maxCaptureStateBytes+1), stateFilePerms); err != nil {
		t.Fatal(err)
	}
	store := newMockStore()
	if code := run([]string{"--restore", "--scheme", "aptv", "--transaction", testTransaction}, store, dir); code != 1 {
		t.Fatalf("oversized capture = %d, want 1", code)
	}
	if len(store.writes) != 0 || len(store.removes) != 0 {
		t.Errorf("an oversized capture must not touch the registry")
	}
}
