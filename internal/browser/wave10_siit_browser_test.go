package browser

import "testing"

func TestWave10SIITBrowserSniffTargets(t *testing.T) {
	const publicPage = "https://video.example/watch"
	for _, host := range []string{
		"[::ffff:0:127.0.0.1]",
		"[::ffff:0:169.254.169.254]",
		"[::ffff:0:10.0.0.1]",
		"[fd00:ec2::254]",
	} {
		target := "http://" + host + "/live.m3u8"
		if SniffTargetAllowed(publicPage, target) {
			t.Errorf("public page accepted restricted target %q", target)
		}
	}
	const publicTarget = "http://[::ffff:0:8.8.8.8]/live.m3u8"
	if !SniffTargetAllowed(publicPage, publicTarget) {
		t.Errorf("public page rejected public target %q", publicTarget)
	}
}
