package mpvbackend

import (
	"bytes"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// CertOpenSystemStore opens the current user's logical ROOT store, which
// includes inherited machine and enterprise roots. Enumeration frees the
// previous context on every call, including the final call.
var windowsRootPEM = sync.OnceValue(func() []byte {
	name, _ := windows.UTF16PtrFromString("ROOT")
	store, err := windows.CertOpenSystemStore(0, name)
	if err != nil {
		return nil
	}
	defer windows.CertCloseStore(store, 0)
	var bundle bytes.Buffer
	var cert *windows.CertContext
	for {
		cert, err = windows.CertEnumCertificatesInStore(store, cert)
		if err != nil {
			if errors.Is(err, syscall.Errno(windows.CRYPT_E_NOT_FOUND)) {
				return bundle.Bytes()
			}
			return nil
		}
		if cert == nil || cert.EncodedCert == nil || cert.Length == 0 {
			continue
		}
		der := unsafe.Slice(cert.EncodedCert, cert.Length)
		_ = pem.Encode(&bundle, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	}
})

var warmRootCAsOnce sync.Once

func init() {
	WarmRootCAs()
}

// WarmRootCAs pre-populates the Windows ROOT certificate bundle on a background
// goroutine so the first mpvbackend.New call does not stall the UI thread
// enumerating the system certificate store.
func WarmRootCAs() {
	warmRootCAsOnce.Do(func() {
		go func() {
			_ = windowsRootPEM()
		}()
	})
}

var rootFile struct {
	sync.Mutex
	path  string
	users int
}

// Windows' CRT may open the bundle without FILE_SHARE_DELETE. Keep a regular
// file until the last engine has released it, including failed startup paths.
func acquireTLSCAFile() (string, func()) {
	rootFile.Lock()
	defer rootFile.Unlock()
	if rootFile.users == 0 {
		roots := windowsRootPEM()
		if len(roots) == 0 {
			return "", nil
		}
		path, err := writeRootFile(roots)
		if err != nil {
			return "", nil
		}
		rootFile.path = path
	}
	rootFile.users++
	return rootFile.path, sync.OnceFunc(releaseTLSCAFile)
}

func releaseTLSCAFile() {
	rootFile.Lock()
	defer rootFile.Unlock()
	if rootFile.users <= 0 {
		return
	}
	rootFile.users--
	if rootFile.users == 0 {
		_ = os.Remove(rootFile.path)
		rootFile.path = ""
	}
}

func writeRootFile(roots []byte) (string, error) {
	// Windows ignores Unix permission bits at creation. Apply an owner-only,
	// non-inheriting DACL atomically, even if TEMP points to a shared directory.
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")")
	if err != nil {
		return "", err
	}
	sa := windows.SecurityAttributes{SecurityDescriptor: sd}
	sa.Length = uint32(unsafe.Sizeof(sa))
	path := filepath.Join(os.TempDir(), "kankan-mpv-roots-"+rand.Text()+".pem")
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, &sa, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_TEMPORARY, 0)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(h), path)
	_, writeErr := f.Write(roots)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}
