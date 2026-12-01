//go:build !darwin && !windows

package i18n

import "testing"

func TestPosixLocaleConfigPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, config, want string
	}{
		{"all assignments", "LANG=en_US.UTF-8\nLC_MESSAGES=ja_JP.UTF-8\nLC_ALL=de_DE.UTF-8", "de_DE.UTF-8"},
		{"reversed assignments", "LC_ALL=de_DE.UTF-8\nLC_MESSAGES=ja_JP.UTF-8\nLANG=en_US.UTF-8", "de_DE.UTF-8"},
		{"message locale", "LANG=en_US.UTF-8\nLC_ALL=''\n LC_MESSAGES = \"ja_JP.UTF-8\" ", "ja_JP.UTF-8"},
		{"default locale", "# LC_ALL=de_DE\nLC_TIME=de_DE\nLANG=en_US\nLC_MESSAGES=", "en_US"},
		{"last assignment", "LC_ALL=de_DE\nLANG=en_US\nLC_ALL=", "en_US"},
		{"no message locale", "LC_TIME=de_DE\nmalformed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := posixLocaleFromConfig(tc.config); got != tc.want {
				t.Errorf("posixLocaleFromConfig returned %q, want %q", got, tc.want)
			}
		})
	}
}
