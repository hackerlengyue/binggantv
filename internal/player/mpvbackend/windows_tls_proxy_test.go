//go:build linux || windows

package mpvbackend

import (
	"crypto/x509"
	"errors"
	"os"
	"reflect"
	"runtime"
	"testing"
	"unsafe"

	"binggantv/internal/player"
)

func TestMPVLoopbackProxyOnWarmOpen(t *testing.T) {
	t.Setenv("http_proxy", "http://unreachable.invalid:3128")
	var changes [][]string
	b := Backend{handle: 1, lib: &mpvLib{setPropertyString: func(uintptr, *byte, *byte) int32 { return 0 }}}
	b.lib.command = func(_ uintptr, argv **byte) int32 {
		if goStringFromC(unsafe.Pointer(*argv)) != "change-list" {
			t.Fatal("unexpected mpv command")
		}
		var args []string
		for _, p := range unsafe.Slice(argv, 4) {
			args = append(args, goStringFromC(unsafe.Pointer(p)))
		}
		changes = append(changes, args)
		return 0
	}
	loads := 0
	b.loadFileWithEntryID = func(uintptr, string) (int64, int32) { loads++; return int64(loads), 0 }
	for _, url := range []string{"https://remote.example/live", "http://127.2.3.4/p", "https://LOCALHOST./x", "http://[::1]:8080/x", "http://localhost.example/live", "http://127.0.0.1/x", "rtsps://camera.example/live"} {
		if err := b.Open(player.BackendOpenRequest{URL: url}); err != nil {
			t.Fatal(err)
		}
	}
	add := []string{"change-list", "stream-lavf-o", "append", "http_proxy="}
	del := []string{"change-list", "stream-lavf-o", "remove", "http_proxy"}
	if !reflect.DeepEqual(changes, [][]string{add, del, add, del}) {
		t.Fatalf("unexpected proxy transitions: %q", changes)
	}
	b.lib.command = func(uintptr, **byte) int32 { return -1 }
	if err := b.Open(player.BackendOpenRequest{URL: "http://localhost/relay"}); err == nil || loads != 7 {
		t.Fatal("failed proxy override must stop loadfile")
	}
}

func TestMPVTLSStartupOptions(t *testing.T) {
	lib := wave6TestLib(new(fakeMPVEventQueue), nil)
	opts := map[string]string{}
	lib.setOptionString = func(_ uintptr, n, v *byte) int32 {
		opts[goStringFromC(unsafe.Pointer(n))] = goStringFromC(unsafe.Pointer(v))
		return 0
	}
	b, err := newBackend(lib)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if proxy, ok := opts["http-proxy"]; !ok || proxy != "" || opts["tls-verify"] != "yes" {
		t.Fatal("expected TLS verification with an empty mpv HTTP proxy")
	}
	path := opts["tls-ca-file"]
	if runtime.GOOS != "windows" {
		if path != "" {
			t.Fatal("unexpected Windows CA path")
		}
		return
	}
	data, err := os.ReadFile(path)
	if err != nil || !x509.NewCertPool().AppendCertsFromPEM(data) {
		t.Fatalf("invalid ROOT bundle: %v", err)
	}
	other, release := acquireTLSCAFile()
	if release == nil {
		t.Fatal("could not acquire shared bundle")
	}
	b.Close()
	_, err = os.Stat(path)
	release()
	if other != path || err != nil {
		t.Fatalf("bundle changed while another engine owned it: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("last engine close left bundle, stat returned %v", err)
	}
}
