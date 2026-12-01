package source

import (
	"net/http"
	"testing"
)

func TestNoProxyMatchesIPLiteralAndPort(t *testing.T) {
	const expanded = "2001:0DB8:0000:0000:0000:0000:0000:0001"
	for _, tc := range []struct {
		host, rule string
		bypass     bool
	}{
		{"[2001:db8::1]", expanded, true},
		{"[" + expanded + "]", "[2001:db8::1]", true},
		{"[2001:db8::1]", "[" + expanded + "]:443", true},
		{"[2001:db8::1]:8443", "[" + expanded + "]:443", false},
		{"[2001:db8::1]:8443", "[" + expanded + "]:8443", true},
		{"[2001:db8::2]", expanded, false},
		{"[2001:db8::1]", "2001:db8::/64", true},
		{"[fe80::1%25eth0]", "[fe80:0:0:0:0:0:0:1%eth0]", true},
		{"[fe80::1%25eth0]", "[fe80::1%ETH0]", false},
		{"[::ffff:192.0.2.7]", "192.0.2.7", true},
		{"tv.192.0.2.7", "192.0.2.7", false},
		{"Tv.Example", "EXAMPLE", true},
	} {
		req, err := http.NewRequest(http.MethodGet, "https://"+tc.host+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		proxy, err := proxyFromEnvironment(req, func(string) string { return "http://proxy.example:80" }, tc.rule)
		if err != nil || (proxy == nil) != tc.bypass {
			t.Errorf("%s with NO_PROXY=%q: proxy=%v,err=%v; want bypass %t", tc.host, tc.rule, proxy, err, tc.bypass)
		}
	}
}
