package mpvbackend

import "testing"

func TestValidWindowsLibMPVPath(t *testing.T) {
	for path, want := range map[string]bool{
		`C:\Program Files\mpv\libmpv-2.dll`: true,
		`d:/播放器/mpv-2.dll`:                  true,
		`D:\`:                               true,
		`C:\mpv\version..2\libmpv-2.dll`:    true,
		`\\server\share\libmpv-2.dll`:       false,
		`//server/share/libmpv-2.dll`:       false,
		`\\?\C:\mpv\libmpv-2.dll`:           false,
		`\\.\C:\mpv\libmpv-2.dll`:           false,
		`\\?\UNC\server\share\libmpv-2.dll`: false,
		`C:\mpv\..\libmpv-2.dll`:            false,
		`C:/mpv/..\libmpv-2.dll`:            false,
		`C:\mpv\..`:                         false,
		`C:libmpv-2.dll`:                    false,
		`\mpv\libmpv-2.dll`:                 false,
		`/opt/libmpv-2.dll`:                 false,
	} {
		if got := validWindowsLibMPVPath(path); got != want {
			t.Errorf("validWindowsLibMPVPath(%q) = %t, want %t", path, got, want)
		}
	}
}

func TestHeaderFieldsFiltersNominationsAndDuplicateNames(t *testing.T) {
	headers := map[string]string{
		"Connection":         " x-first, ,\tX-SECOND\t, Upgrade",
		"cONNECTION":         "X-Third",
		"Expect":             "100-continue",
		"Proxy-Authenticate": "Basic realm=proxy",
		"X-First":            "drop",
		"X-Second":           "drop",
		"x-second":           "drop",
		"X-Third":            "drop",
		"X-Slash/":           "drop",
		`X-Back\Slash`:       "drop",
		`X-"Quote`:           "drop",
		"X-Semi;Colon":       "drop",
		"X-Equals=":          "drop",
		" X-Padded ":         "drop",
		"Authorization":      "Bearer first",
		"authorization":      "Bearer second",
		"X!#$%&'*+-.^_`|~":   "valid token characters",
	}
	const want = "Authorization: Bearer first,X!#$%&'*+-.^_`|~: valid token characters"
	for range 32 {
		if got := headerFields(headers); got != want {
			t.Fatalf("headerFields() = %q, want %q", got, want)
		}
	}
}
