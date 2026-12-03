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
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatal(err)
	}
	uid := uint32(os.Geteuid())
	if !calendarUnixInfoIsPrivate(calendarOwnerInfo{info, uid}) {
		t.Fatal("current user's private directory was refused")
	}
	if calendarUnixInfoIsPrivate(calendarOwnerInfo{info, uid ^ 1}) {
		t.Fatal("another user's private directory was accepted")
	}
	if calendarDirIsPrivate(nil, calendarOwnerInfo{info, uid}) {
		t.Fatal("nil root was accepted instead of failing closed")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if !calendarDirIsPrivate(root, nil) {
		t.Fatal("current user's opened private directory root was refused")
	}
}
