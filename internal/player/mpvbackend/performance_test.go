package mpvbackend

import "testing"

func BenchmarkMPVHeaderFields(b *testing.B) {
	headers := map[string]string{
		"Accept": "*/*", "accept": "video/*", "X-Zeta": "last", "X-Test": "a,b",
		"X-Path": `C:\a,b`, "Host": "example.test", "Referer": "https://example.test/",
	}
	const want = `Accept: */*,accept: video/*,X-Path: C:\\a\,b,X-Test: a\,b,X-Zeta: last`
	b.ReportAllocs()
	for b.Loop() {
		if got := headerFields(headers); got != want {
			b.Fatalf("headerFields() = %q, want %q", got, want)
		}
	}
}

func BenchmarkMPVTrackList(b *testing.B) {
	const raw = `[
		{"id":1,"type":"video","codec":"h264","selected":true},
		{"id":3,"type":"audio","title":"Commentary","lang":"eng","codec":"ac3","demux-channel-count":6},
		{"id":2,"type":"audio","title":"English","lang":"eng","codec":"aac","demux-channel-count":2,"selected":true},
		{"id":5,"type":"sub","title":"English SDH","lang":"eng","codec":"subrip"},
		{"id":4,"type":"sub","title":"Forced","lang":"eng","codec":"ass","selected":true}
	]`
	b.ReportAllocs()
	for b.Loop() {
		audio, subs := parseTrackList(raw)
		if len(audio) != 2 || len(subs) != 2 || audio[0].ID != 2 || subs[0].ID != 4 {
			b.Fatal("incomplete track list")
		}
	}
}
