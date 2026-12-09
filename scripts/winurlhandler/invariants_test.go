package winurlhandler

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestProp_WinURLHandlerCaptureUpgradeUninstallRestoreOwnership (W2) runs
// randomized capture / upgrade / uninstall / restore ownership lifecycle trials
// against an in-memory registry store and real atomic state files in t.TempDir().
func TestProp_WinURLHandlerCaptureUpgradeUninstallRestoreOwnership(t *testing.T) {
	rng := rand.New(rand.NewPCG(0x0002, 0x0514))
	schemes := []string{"aptv", "binggan", "kankan-live", "stream+v2.0"}

	randBytes := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(rng.IntN(256))
		}
		return b
	}

	for trial := 0; trial < 150; trial++ {
		dir := t.TempDir()
		scheme := schemes[rng.IntN(len(schemes))]
		txn := fmt.Sprintf("{%08X-1234-5678-9ABC-%012X}", trial, rng.Uint64()&0xffffffffffff)
		if !validScheme(scheme) || !validTransaction(txn) {
			t.Fatalf("trial %d generated invalid scheme/txn: %q / %q", trial, scheme, txn)
		}
		path, err := stateFilePath(dir, scheme, txn)
		if err != nil {
			t.Fatalf("trial %d stateFilePath: %v", trial, err)
		}
		if filepath.Dir(path) != filepath.Clean(dir) {
			t.Fatalf("trial %d stateFilePath escaped stateDir: %q not under %q", trial, path, dir)
		}

		store := newMockStore()
		refs := HandlerValues(scheme)
		cmdRef := commandValueRef(scheme)
		markerRef := ValueRef{Key: MarkerKey(scheme), Name: ""}
		ourCmd := fmt.Sprintf(`"C:\Program Files\BingganTV\binggantv.exe" "%%1"`)

		// Populate random initial non-command values (default, URL Protocol, DefaultIcon)
		// with mixed presence and arbitrary registry value types/bytes.
		initialValues := make(map[ValueRef]registryValue)
		for _, ref := range refs[:len(refs)-1] {
			if rng.IntN(3) == 0 {
				continue // absent
			}
			var val registryValue
			switch rng.IntN(3) {
			case 0:
				val = registryValue{Type: typeSZ, Data: utf16Value(fmt.Sprintf("val-%d-%s", trial, ref.Name))}
			case 1:
				val = registryValue{Type: typeExpandSZ, Data: utf16Value(`%ProgramFiles%\App\icon.ico,0`)}
			default:
				val = registryValue{Type: typeDWORD, Data: randBytes(4)}
			}
			store.values[ref] = val
			initialValues[ref] = val
		}

		scenario := rng.IntN(5)
		// 0: Own handler uninstalled (case-insensitive exact match) -> stays removed
		// 1: Foreign string handler (including deceptive substring) -> restored byte-for-byte
		// 2: Foreign non-string/empty command value -> restored byte-for-byte
		// 3: Major upgrade (old captured, v2 installs new handler + live marker) -> v2 kept untouched
		// 4: Absent command at capture -> stays absent
		switch scenario {
		case 0:
			store.values[markerRef] = registryValue{Type: typeSZ, Data: utf16Value(ourCmd)}
			cmdVariant := ourCmd
			if rng.IntN(2) == 0 {
				cmdVariant = strings.ToUpper(ourCmd) // Windows paths are case-insensitive
			}
			store.values[cmdRef] = registryValue{Type: typeSZ, Data: utf16Value(cmdVariant)}
			initialValues[cmdRef] = store.values[cmdRef]
		case 1:
			if rng.IntN(2) == 0 {
				store.values[markerRef] = registryValue{Type: typeSZ, Data: utf16Value(ourCmd)}
			}
			foreignCmd := fmt.Sprintf(`"C:\OtherPlayer\player.exe" --import binggantv.exe "%%1"`)
			if rng.IntN(2) == 0 {
				foreignCmd = fmt.Sprintf(`"C:\Vendor%d\app.exe" "%%1"`, trial)
			}
			store.values[cmdRef] = registryValue{Type: typeExpandSZ, Data: utf16Value(foreignCmd)}
			initialValues[cmdRef] = store.values[cmdRef]
		case 2:
			store.values[markerRef] = registryValue{Type: typeSZ, Data: utf16Value(ourCmd)}
			if rng.IntN(2) == 0 {
				store.values[cmdRef] = registryValue{Type: typeDWORD, Data: []byte{1, 0, 0, 0}}
			} else {
				store.values[cmdRef] = registryValue{Type: typeSZ, Data: nil} // present but empty
			}
			initialValues[cmdRef] = store.values[cmdRef]
		case 3:
			// Legacy or foreign captured before upgrade; v2 will install its own handler + live marker.
			oldCmd := fmt.Sprintf(`"C:\Legacy\binggantv.exe" "%%1"`)
			store.values[cmdRef] = registryValue{Type: typeSZ, Data: utf16Value(oldCmd)}
			initialValues[cmdRef] = store.values[cmdRef]
		case 4:
			// Command absent; marker may or may not exist.
			if rng.IntN(2) == 0 {
				store.values[markerRef] = registryValue{Type: typeSZ, Data: utf16Value(ourCmd)}
			}
		}

		// Step 1: Capture pre-uninstall state.
		if err := capture(store, scheme, path); err != nil {
			t.Fatalf("trial %d scenario %d capture: %v", trial, scenario, err)
		}

		// Step 2: Simulate MSI removing all authored handler values + old marker.
		for _, ref := range refs {
			delete(store.values, ref)
		}
		delete(store.values, markerRef)

		// For scenario 3 (major upgrade), new v2 package installs fresh handler + marker before restore.
		v2Cmd := fmt.Sprintf(`"C:\Program Files\BingganTV-v2\binggantv.exe" "%%1"`)
		if scenario == 3 {
			store.values[markerRef] = registryValue{Type: typeSZ, Data: utf16Value(v2Cmd)}
			store.values[cmdRef] = registryValue{Type: typeSZ, Data: utf16Value(v2Cmd)}
		}

		// Step 3: Run restore.
		if err := restore(store, scheme, path); err != nil {
			t.Fatalf("trial %d scenario %d restore: %v", trial, scenario, err)
		}

		// Capture state file MUST be cleaned up after restore.
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("trial %d scenario %d state file not removed after restore (err=%v)", trial, scenario, err)
		}

		// Verify exact post-restore ownership invariants.
		switch scenario {
		case 0, 4: // Own handler uninstalled OR no handler existed -> all handler values remain absent.
			for _, ref := range refs {
				if val, exists := store.values[ref]; exists {
					t.Fatalf("trial %d scenario %d unexpectedly restored %v = %+v", trial, scenario, ref, val)
				}
			}
		case 1, 2: // Foreign handler -> ALL 4 handler values restored byte-for-byte (presence, type, data).
			for _, ref := range refs {
				wantVal, wantExists := initialValues[ref]
				gotVal, gotExists := store.values[ref]
				if gotExists != wantExists {
					t.Fatalf("trial %d scenario %d ref %v exists=%v, want %v", trial, scenario, ref, gotExists, wantExists)
				}
				if wantExists && (gotVal.Type != wantVal.Type || !bytes.Equal(gotVal.Data, wantVal.Data)) {
					t.Fatalf("trial %d scenario %d ref %v restored (%d,%x), want (%d,%x)",
						trial, scenario, ref, gotVal.Type, gotVal.Data, wantVal.Type, wantVal.Data)
				}
			}
		case 3: // Major upgrade -> freshly installed v2 handler MUST survive untouched.
			gotCmdVal, ok := store.values[cmdRef]
			if !ok {
				t.Fatalf("trial %d scenario 3 major upgrade lost v2 command", trial)
			}
			if gotCmd, ok := stringValue(gotCmdVal); !ok || gotCmd != v2Cmd {
				t.Fatalf("trial %d scenario 3 v2 command = (%q,%v), want %q", trial, gotCmd, ok, v2Cmd)
			}
		}

		// Second restore on already-cleaned state file is a safe no-op.
		if err := restore(store, scheme, path); err != nil {
			t.Fatalf("trial %d second restore failed: %v", trial, err)
		}
	}
}

// FuzzWinURLHandlerState (W2) fuzzes capture state parsing/normalization,
// restore allowlist enforcement, and scheme/transaction path derivation.
func FuzzWinURLHandlerState(f *testing.F) {
	validState, _ := json.Marshal(state{
		Version: stateVersion,
		Scheme:  "aptv",
		Marker:  "",
		Values: []capturedValue{
			{Key: `Software\Classes\aptv`, Name: "", Exists: true, Value: registryValue{Type: typeSZ, Data: utf16Value("URL:aptv")}},
			{Key: `Software\Classes\aptv`, Name: "URL Protocol", Exists: true, Value: registryValue{Type: typeSZ, Data: utf16Value("")}},
			{Key: `Software\Classes\aptv\DefaultIcon`, Name: "", Exists: false},
			{Key: `Software\Classes\aptv\shell\open\command`, Name: "", Exists: true, Value: registryValue{Type: typeSZ, Data: utf16Value(`"C:\Other\app.exe" "%1"`)}},
		},
	})
	f.Add("aptv", "{12345678-1234-1234-1234-1234567890AB}", validState)
	f.Add("aptv", "../../escape", validState)
	f.Add("BAD_SCHEME", "txn-1", []byte(`{}`))
	f.Add("aptv", "txn-2", []byte(`{"version":1,"scheme":"aptv","values":[{"key":"Software\\Microsoft\\Windows\\CurrentVersion\\Run","name":"evil","exists":true,"value":{"type":1,"data":"QQ=="}}]}`))
	f.Add("aptv", "txn-3", []byte(`not json`))

	f.Fuzz(func(t *testing.T, scheme, txn string, payload []byte) {
		dir := t.TempDir()
		if validScheme(scheme) && validTransaction(txn) {
			p, err := stateFilePath(dir, scheme, txn)
			if err != nil {
				t.Fatalf("stateFilePath(%q, %q, %q) failed: %v", dir, scheme, txn, err)
			}
			if filepath.Dir(p) != filepath.Clean(dir) {
				t.Fatalf("stateFilePath escaped stateDir: %q not in %q", p, dir)
			}
		}

		// Use a validated scheme when testing restore allowlist enforcement.
		targetScheme := "aptv"
		if validScheme(scheme) {
			targetScheme = scheme
		}
		allowlist := make(map[ValueRef]bool, 4)
		for _, ref := range HandlerValues(targetScheme) {
			allowlist[ref] = true
		}

		statePath := filepath.Join(dir, "fuzz-state.json")
		if err := os.WriteFile(statePath, payload, stateFilePerms); err != nil {
			t.Fatal(err)
		}
		store := newMockStore()
		_ = restore(store, targetScheme, statePath)

		// Security invariant: restore MUST NEVER write or remove any registry
		// key/value outside HandlerValues(targetScheme)!
		for _, ref := range store.writes {
			if !allowlist[ref] {
				t.Fatalf("restore wrote outside allowlist for scheme %q: %+v", targetScheme, ref)
			}
		}
		for _, ref := range store.removes {
			if !allowlist[ref] {
				t.Fatalf("restore removed outside allowlist for scheme %q: %+v", targetScheme, ref)
			}
		}
	})
}
