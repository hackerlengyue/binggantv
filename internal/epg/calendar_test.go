//go:build windows

package epg

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func TestCalendarShellExecuteReceivesDocumentPath(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	const name = "fixture event & notes #100%.ics"
	if err := os.WriteFile(name, []byte(icsHeader), 0o600); err != nil {
		t.Fatal(err)
	}
	oldExecute := calendarShellExecute
	t.Cleanup(func() { calendarShellExecute = oldExecute })
	handlerErr := errors.New("calendar handler error")
	calls := 0
	calendarShellExecute = func(hwnd windows.Handle, verb, file, params, cwd *uint16, show int32) error {
		calls++
		if hwnd != 0 || verb != nil || params != nil || cwd != nil || show != windows.SW_SHOWNORMAL {
			t.Fatal("ShellExecute received unexpected document options")
		}
		if got, want := windows.UTF16PtrToString(file), filepath.Join(dir, name); got != want {
			t.Fatalf("document path = %q, want %q", got, want)
		}
		return handlerErr
	}
	if err := OpenICSFile(name); !errors.Is(err, handlerErr) || calls != 1 {
		t.Fatalf("OpenICSFile returned %v after %d ShellExecute calls", err, calls)
	}
}

func TestCalendarWindowsDirectoryACL(t *testing.T) {
	user, err := windows.StringToSid("S-1-5-21-1-2-3-1001")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, descriptor string
		want             bool
	}{
		{"private", "O:" + user.String() + "D:(A;;GA;;;SY)(A;;GA;;;" + user.String() + ")", true},
		{"foreign-owner", "O:SYD:(A;;GA;;;" + user.String() + ")", false},
		{"group-write", "O:" + user.String() + "D:(A;;GW;;;BU)", false},
		{"world-write", "O:" + user.String() + "D:(A;;GW;;;WD)", false},
		{"world-read", "O:" + user.String() + "D:(A;;GR;;;WD)", true},
		{"missing-dacl", "O:" + user.String(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sd, err := windows.SecurityDescriptorFromString(tc.descriptor)
			if err != nil {
				t.Fatal(err)
			}
			if got := calendarACLIsPrivate(sd, user); got != tc.want {
				t.Fatalf("calendarACLIsPrivate = %v, want %v", got, tc.want)
			}
		})
	}
}
