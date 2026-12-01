package browser

import (
	"os/exec"
	"testing"
)

func TestWave16SnifferChecksBothTeredoEndpoints(t *testing.T) {
	const publicPage = "https://video.example/watch"
	const lanPage = "http://192.168.1.50/watch"
	const linkLocalPage = "http://169.254.0.10/watch"
	for _, tc := range []struct {
		page, host string
		allowed    bool
	}{
		{publicPage, "2001:0:c0a8:102::39cc:9bfd", false},     // LAN server, public client.
		{lanPage, "2001:0:c0a8:102::39cc:9bfd", true},         // Same-tier LAN access.
		{lanPage, "2001:0:a9fe:a9fe::3f57:fefd", false},       // Link-local server, LAN client.
		{lanPage, "2001:0:c0a8:102::80ff:fffe", false},        // LAN server, loopback client.
		{linkLocalPage, "2001:0:a9fe:a9fe::80ff:fffe", false}, // Link-local server, loopback client.
		{publicPage, "2001:0:c000:201::39cc:9bfd", true},      // Two public endpoints.
	} {
		target := "http://[" + tc.host + "]/live.m3u8"
		if got := SniffTargetAllowed(tc.page, target); got != tc.allowed {
			t.Errorf("SniffTargetAllowed(%q, %q) = %v, want %v", tc.page, target, got, tc.allowed)
		}
	}
}

func TestWave16SnifferRejectsAWSIPv6MetadataFromLAN(t *testing.T) {
	const lanPage = "http://192.168.1.50/watch"
	for _, host := range []string{"[fd00:ec2::254]", "[FD00:EC2::254%25en0]"} {
		if SniffTargetAllowed(lanPage, "http://"+host+"/latest/meta-data/") {
			t.Errorf("LAN page was allowed to capture AWS metadata at %q", host)
		}
	}
	if !SniffTargetAllowed(lanPage, "http://[fd00:ec2::255]/live.m3u8") {
		t.Error("LAN page could not capture an ordinary ULA stream")
	}
}

func TestWave16CCTVManifestInPlayURLSuppressesChapters(t *testing.T) {
	b := NewSnifferBridge()
	node := mustNode(t)
	harness := writeTemp(t, "fixture.cjs", siteFixtureHarness)
	preload := writeTemp(t, "preload.js", b.PreloadScript())
	drain := writeTemp(t, "drain.js", b.DrainScript(false, "", ""))
	const exercise = `
		const apiURL="https://vdn.apps.cntv.cn/api/getHttpVideoInfo.do?pid=guid123";
		const first="https://a.cntv.cn/first.mp4";
		xhr(apiURL,{video:{chapters:[{url:first}]}});
		assert.deepEqual(capture().map(row=>[row.url,row.source]),[[first,"site.chapter"]]);
		const manifest="https://a.cntv.cn/full.M3U8?token=fixture";
		const chapters=[{url:"https://a.cntv.cn/second.mp4"},{url:"https://a.cntv.cn/third.mp4"}];
		xhr(apiURL,{video:{chapters,playUrl:manifest}});
		assert.deepEqual(capture().map(row=>row.url),[manifest]);
	`
	out, err := exec.Command(node, harness, preload, drain, "https://tv.cctv.com/2026/01/01/123", "", exercise, b.Secret(), b.PropertyName()).CombinedOutput()
	if err != nil {
		t.Fatalf("CCTV fixture: %v\n%s", err, out)
	}
}
