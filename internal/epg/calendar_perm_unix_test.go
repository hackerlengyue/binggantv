//go:build !windows

package epg

import (
	"io/fs"
	"os"
	"syscall"
	"testing"
)

type calendarOwnerInfo struct {
	fs.FileInfo
	uid uint32
}

func (info calendarOwnerInfo) Sys() any {
	return &syscall.Stat_t{Uid: info.uid}
}

func TestCalendarUnixDirectoryOwner(t *testing.T) {
	info, err := os.Lstat(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Geteuid())
	if !calendarDirIsPrivate(nil, calendarOwnerInfo{info, uid}) {
		t.Fatal("current user's private directory was refused")
	}
	if calendarDirIsPrivate(nil, calendarOwnerInfo{info, uid ^ 1}) {
		t.Fatal("another user's private directory was accepted")
	}
}
