package store

import "testing"

func TestWave10BackupRejectsNumericFileHosts(t *testing.T) {
	for _, tc := range []struct {
		host    string
		allowed bool
	}{
		{host: "134744072"},
		{host: "0x08080808"},
		{host: "0X08080808"},
		{host: "01002004010"},
		{host: "nas", allowed: true},
		{host: "mediaserver", allowed: true},
		{host: "media02", allowed: true},
	} {
		t.Run(tc.host, func(t *testing.T) {
			unc := `\\` + tc.host + `\Media\fixture.mp4`
			fileURL := "file://" + tc.host + "/Media/fixture.mp4"
			if got := isBackupLocalPath(unc); got != tc.allowed {
				t.Errorf("isBackupLocalPath(%q) = %t, want %t", unc, got, tc.allowed)
			}
			for _, path := range []string{unc, fileURL} {
				if got := isBackupLocalMediaURL(path); got != tc.allowed {
					t.Errorf("isBackupLocalMediaURL(%q) = %t, want %t", path, got, tc.allowed)
				}
			}
		})
	}
}
