package source

import "testing"

func TestRestrictedMediaHostRecognizesMDNSNames(t *testing.T) {
	for _, host := range []string{"local", "nas.local", "printer。local", "TV.LoCaL."} {
		if !IsRestrictedMediaHost(host) {
			t.Errorf("IsRestrictedMediaHost(%q) = false, want true", host)
		}
		if !publicPlaylistURIDisallowed("http://" + host + "/stream") {
			t.Errorf("public playlist URI with host %q should be disallowed", host)
		}
	}
	for _, host := range []string{"local.example", "notlocal", "nas.local.example", "2001:db8::42%network.local"} {
		if IsRestrictedMediaHost(host) {
			t.Errorf("IsRestrictedMediaHost(%q) = true, want false", host)
		}
	}
}
