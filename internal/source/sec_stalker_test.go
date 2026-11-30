package source

import "testing"

func TestSecStalkerResolveStalkerLinkRejectsRestrictedHosts(t *testing.T) {
	const endpoint = "http://portal.example:8080/portal.php"

	rejected := []struct {
		name string
		link string
	}{
		{"loopback", "//127.0.0.1/sample.ts"},
		{"private IP", "//192.168.1.1/sample.ts"},
		{"link local", "//169.254.0.1/sample.ts"},
		{"metadata service", "//169.254.169.254/sample.ts"},
		{"unspecified", "//0.0.0.0/sample.ts"},
		{"multicast", "//224.0.0.1/sample.ts"},
		{"ULA", "//[fd00::1]/sample.ts"},
		{"backslash-prefixed host", `/\cdn.example/sample.ts`},
		{"NAT64 of loopback", "//[64:ff9b::7f00:1]/x"},
		{"NAT64 of metadata", "//[64:ff9b::a9fe:a9fe]/x"},
		{"6to4 of loopback", "//[2002:7f00:1::]/x"},
		{"6to4 of metadata", "//[2002:a9fe:a9fe::]/x"},
		{"Teredo of loopback", "//[2001:0:0:0:0:0:80ff:fffe]/x"},
		{"local NAT64 with private suffix", "//[64:ff9b:1::a00:1]/x"},
		{"local NAT64 with public suffix", "//[64:ff9b:1::808:808]/x"},
		{"IPv4-compatible loopback", "//[::127.0.0.1]/x"},
		{"IPv4-compatible loopback with zone", "//[::127.0.0.1%25en0]/x"},
		{"cloud metadata hostname", "//metadata.google.internal/x"},
		{"cloud metadata hostname with root dot", "//metadata.google.internal./x"},
		{"instance data hostname", "//instance-data/x"},
	}
	for _, tc := range rejected {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveStalkerLink(tc.link, endpoint); got != "" {
				t.Fatalf("resolveStalkerLink(%q) = %q, want \"\"", tc.link, got)
			}
		})
	}
}

func TestSecStalkerResolveStalkerLinkKeepsPortalPaths(t *testing.T) {
	tests := []struct {
		name     string
		link     string
		endpoint string
		want     string
	}{
		{
			name:     "root-relative stream path",
			link:     "/live/1.ts",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://portal.example:8080/live/1.ts",
		},
		{
			name:     "root-relative stream path with query",
			link:     "/live/1.ts?token=abc",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://portal.example:8080/live/1.ts?token=abc",
		},
		{
			name:     "public scheme-relative CDN",
			link:     "//cdn.example/live/1.ts",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://cdn.example/live/1.ts",
		},
		{
			name:     "scheme-relative stream on private portal host",
			link:     "//192.168.1.1/live/1.ts",
			endpoint: "http://192.168.1.1:8080/portal.php",
			want:     "http://192.168.1.1/live/1.ts",
		},
		{
			name:     "absolute URL passes through untouched",
			link:     "http://cdn.example/live/1.ts",
			endpoint: "http://portal.example:8080/portal.php",
			want:     "http://cdn.example/live/1.ts",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveStalkerLink(tc.link, tc.endpoint); got != tc.want {
				t.Fatalf("resolveStalkerLink(%q) = %q, want %q", tc.link, got, tc.want)
			}
		})
	}
}

// TestSecStalkerResolveStalkerLinkStillRejectsSystemDirs guards the earlier rule
// the new origin checks sit next to: local file-system paths from MAG commands
// stay out of the portal's HTTP URL space.
func TestSecStalkerResolveStalkerLinkStillRejectsSystemDirs(t *testing.T) {
	const endpoint = "http://portal.example:8080/portal.php"
	for _, dir := range []string{"/dev", "/etc", "/proc", "/sys", "/tmp", "/var/tmp", "/private/tmp"} {
		for _, link := range []string{dir, dir + "/sample.ts", dir + "/sub/file.list"} {
			if got := resolveStalkerLink(link, endpoint); got != "" {
				t.Fatalf("resolveStalkerLink(%q) = %q, want \"\"", link, got)
			}
		}
	}
}
