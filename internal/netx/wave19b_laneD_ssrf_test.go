package netx

import (
	"net/url"
	"testing"
)

func TestWave19bProxyTargetAuthorityDelimiters(t *testing.T) {
	for _, delimiter := range `\/@?#` {
		for _, port := range []string{"", ":8080"} {
			target := &url.URL{Host: "media" + string(delimiter) + "example" + port}
			if validProxyTargetHost(target) {
				t.Errorf("malformed proxy authority %q was allowed", target.Host)
			}
		}
	}
	for _, host := range []string{"media.example", "media.example:8080", "[2001:db8::1]:443", "[fe80::1%eth0]:8080"} {
		if !validProxyTargetHost(&url.URL{Host: host}) {
			t.Errorf("valid proxy authority %q was rejected", host)
		}
	}
}
