package model

import (
	"net/url"
	"testing"
)

func TestDeepLinkSubscriptionURLRequiresHTTP(t *testing.T) {
	const invalidURL = "无效深链地址：目标地址格式错误"
	for _, tt := range []struct {
		action string
		param  string
		want   string
	}{
		{"add", "url", "remote"},
		{"remote", "remoteUrl", "remote"},
		{"subscribe", "url", "remote"},
		{"xtream", "server", "xtream"},
		{"stalker", "portal", "stalker"},
		{"blank", "url", "blank"},
	} {
		t.Run(tt.action, func(t *testing.T) {
			for _, invalid := range []string{
				"file:///fixtures/list.m3u",
				"file://media.example.test/share/list.m3u",
				`smb://media.example.test/share/list.m3u`,
				`\\media.example.test\share\list.m3u`,
				"about:blank",
				"javascript:void(0)",
				"https:///list.m3u",
				"http://:80/list.m3u",
				"//media.example.test/list.m3u",
				"https://sample:placeholder@media.example.test/%zz",
			} {
				q := url.Values{tt.param: {invalid}}
				got, err := ParseDeepLink("aptv://" + tt.action + "?" + q.Encode())
				if got != nil || err == nil || err.Error() != invalidURL {
					t.Errorf("URL %q: expected only the fixed error %q", invalid, invalidURL)
				}
			}
			for _, valid := range []string{"http://media.example.test/list.m3u", "HTTPS://[2001:db8::1]:443/list.m3u?a=%2B"} {
				q := url.Values{tt.param: {valid}}
				got, err := ParseDeepLink("kankan://" + tt.action + "?" + q.Encode())
				if err != nil || got == nil || got.URL != valid || got.Action != tt.want {
					t.Errorf("valid URL %q: got %+v, %v", valid, got, err)
				}
			}
		})
	}
	blank, err := ParseDeepLink("aptv://blank?title=New")
	if err != nil || blank == nil || blank.Action != "blank" || blank.URL != "" {
		t.Errorf("blank link with no URL: got %+v, %v", blank, err)
	}
	play, err := ParseDeepLink("aptv://subscribe?type=play&url=rtsp://media.example.test/live")
	if err != nil || play == nil || play.Action != "play" || play.URL != "rtsp://media.example.test/live" {
		t.Errorf("play override with RTSP: got %+v, %v", play, err)
	}
}

func TestDeepLinkOptionalEndpointAllowlist(t *testing.T) {
	const stream = "https://media.example.test/list.m3u"
	for _, tt := range []struct {
		name  string
		epg   string
		proxy string
	}{
		{"HTTP EPG and HTTPS proxy", "http://guide.example.test/epg.xml", "https://proxy.example.test:8080"},
		{"HTTPS EPG and HTTP proxy", "HTTPS://guide.example.test:443/epg.xml", "http://proxy.example.test"},
		{"SOCKS5 proxy", "", "socks5://proxy.example.test:1080"},
		{"SOCKS5H proxy", "", "SOCKS5H://[2001:db8::1]:1080"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := url.Values{"url": {stream}, "epgUrl": {tt.epg}, "socks5Proxy": {tt.proxy}}
			dl, err := ParseDeepLink("aptv://add?" + q.Encode())
			if err != nil || dl == nil || dl.EPGURL != tt.epg || dl.Proxy != tt.proxy {
				t.Fatalf("valid optional endpoints: got %+v, %v", dl, err)
			}
		})
	}

	for _, tt := range []struct {
		name  string
		key   string
		value string
	}{
		{"EPG file URL", "epg", "file://guide.example.test/share/epg.xml"},
		{"EPG relative URL", "epgUrl", "epg.xml"},
		{"EPG wrong scheme", "epg_url", "socks5://guide.example.test:1080"},
		{"EPG missing host", "epg", "https:///epg.xml"},
		{"EPG malformed query", "epg", "https://guide.example.test/epg.xml?t=%zz"},
		{"proxy wrong scheme", "proxy", "ftp://proxy.example.test:21"},
		{"proxy missing scheme", "httpProxy", "proxy.example.test:8080"},
		{"proxy missing host", "socks5", "socks5://:1080"},
		{"proxy malformed host", "socks5_proxy", "https://sample:placeholder@[missing-bracket"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			q := url.Values{"url": {stream}, tt.key: {tt.value}}
			dl, err := ParseDeepLink("aptv://add?" + q.Encode())
			if err != nil || dl == nil || dl.URL != stream || dl.EPGURL != "" || dl.Proxy != "" {
				t.Fatalf("expected valid source with unsafe optional endpoint cleared, got %+v, %v", dl, err)
			}
		})
	}
}
