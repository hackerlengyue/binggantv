//go:build windows

package main

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// HKCR merges per-user and machine-wide registrations. Only claim a scheme
// when the command is missing or empty. An unreadable command may be in use.
func windowsURLSchemeClaimed(scheme string) bool {
	key, err := registry.OpenKey(registry.CLASSES_ROOT, scheme+`\shell\open\command`, registry.QUERY_VALUE)
	if err != nil {
		return !errors.Is(err, registry.ErrNotExist)
	}
	defer key.Close()
	command, _, err := key.GetStringValue("")
	if err != nil {
		return !errors.Is(err, registry.ErrNotExist)
	}
	return strings.TrimSpace(command) != ""
}
