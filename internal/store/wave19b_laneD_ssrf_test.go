package store

import "testing"

func TestWave19bBackupShareHostNormalization(t *testing.T) {
	for _, tc := range []struct {
		host    string
		allowed bool
	}{
		{host: "share。example"},
		{host: "１９２。０。２。１"},
		{host: "３２２１２２５９８５"},
		{host: "０３００００００１００１"},
		{host: "０ＸＣ００００２０１"},
		{host: "bad\ufffdhost"},
		{host: "\u00ad"},
		{host: "nas", allowed: true},
		{host: "mediaserver", allowed: true},
		{host: "ｍｅｄｉａｓｅｒｖｅｒ", allowed: true},
	} {
		t.Run(tc.host, func(t *testing.T) {
			unc := `\\` + tc.host + `\Media\fixture.mp4`
			if got := isBackupLocalPath(unc); got != tc.allowed {
				t.Errorf("isBackupLocalPath(%q) = %t, want %t", unc, got, tc.allowed)
			}
			fileURL := "file://" + tc.host + "/Media/fixture.mp4"
			if got := isBackupLocalMediaURL(fileURL); got != tc.allowed {
				t.Errorf("isBackupLocalMediaURL(%q) = %t, want %t", fileURL, got, tc.allowed)
			}
		})
	}
	for _, host := range []string{"nas\x7f01", "nas\x0001", `nas\other`} {
		if isBackupLocalFileHost(host) {
			t.Errorf("malformed backup share host %q was allowed", host)
		}
	}
}
