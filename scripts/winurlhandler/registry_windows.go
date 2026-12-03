//go:build windows

package winurlhandler

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows/registry"
)

// systemStore is the real HKCU-backed valueStore.
type systemStore struct{}

func (systemStore) read(key, name string) (registryValue, bool, error) {
	opened, err := registry.OpenKey(registry.CURRENT_USER, key, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return registryValue{}, false, nil
		}
		return registryValue{}, false, err
	}
	defer opened.Close()
	size := 128
	for {
		data := make([]byte, size)
		written, valueType, err := opened.GetValue(name, data)
		if err == nil {
			return registryValue{Type: valueType, Data: append([]byte(nil), data[:written]...)}, true, nil
		}
		if errors.Is(err, registry.ErrNotExist) {
			return registryValue{}, false, nil
		}
		if errors.Is(err, registry.ErrShortBuffer) && written > size {
			if written > maxStateBytes {
				return registryValue{}, false, fmt.Errorf("registry value %s is larger than %d bytes", name, maxStateBytes)
			}
			size = written
			continue
		}
		return registryValue{}, false, err
	}
}

func (systemStore) write(key, name string, value registryValue) error {
	opened, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer opened.Close()
	return setValueEx(opened, name, value.Type, value.Data)
}

func (systemStore) remove(key, name string) error {
	opened, err := registry.OpenKey(registry.CURRENT_USER, key, registry.SET_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return nil
		}
		return err
	}
	defer opened.Close()
	if err := opened.DeleteValue(name); err != nil && !errors.Is(err, registry.ErrNotExist) {
		return err
	}
	return nil
}

var (
	advapi32           = syscall.NewLazyDLL("advapi32.dll")
	procRegSetValueExW = advapi32.NewProc("RegSetValueExW")
)

// setValueEx writes the captured raw bytes back with their original type.
// golang.org/x/sys/windows/registry only exposes typed setters, which cannot
// preserve an arbitrary REG_* type (for example REG_EXPAND_SZ), so call the
// registry API directly.
func setValueEx(key registry.Key, name string, valueType uint32, data []byte) error {
	namePtr, err := syscall.UTF16PtrFromString(name)
	if err != nil {
		return err
	}
	var dataPtr *byte
	if len(data) > 0 {
		dataPtr = &data[0]
	}
	status, _, _ := procRegSetValueExW.Call(
		uintptr(key),
		uintptr(unsafe.Pointer(namePtr)),
		0,
		uintptr(valueType),
		uintptr(unsafe.Pointer(dataPtr)),
		uintptr(len(data)))
	// The syscall package cannot see the Go pointers passed as uintptr
	// arguments; keep the backing arrays alive until the API call returns.
	runtime.KeepAlive(namePtr)
	runtime.KeepAlive(data)
	if status != 0 {
		return syscall.Errno(status)
	}
	return nil
}
