package source

import (
	"strings"
	"testing"

	"binggantv/internal/model"
)

func applyTestSourceHeaders(t *testing.T, sourceHeaders map[string]string, ch model.Channel) model.Channel {
	t.Helper()
	prep := newMergeSourceHeaders(&model.Config{Headers: sourceHeaders})
	if prep == nil {
		t.Fatal("newMergeSourceHeaders returned nil")
	}
	applyMergeSourceHeaders(ch, prep)
	return ch
}

func TestMergeSourceClearDoesNotOverrideChannelHeaders(t *testing.T) {
	clearSource := map[string]string{"User-Agent": "", "Referer": ""}
	for _, tc := range []struct {
		name    string
		headers string
	}{
		{"no http-header", ""},
		{"unrelated http-header", "X-Token: abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := model.Channel{
				model.KeyHTTPUserAgent: "ChannelUA",
				model.KeyHTTPReferrer:  "https://channel.example/",
			}
			if tc.headers != "" {
				ch[model.KeyHTTPHeader] = tc.headers
			}
			got := applyTestSourceHeaders(t, clearSource, ch)
			if got[model.KeyHTTPUserAgent] != "ChannelUA" || got[model.KeyHTTPReferrer] != "https://channel.example/" {
				t.Fatalf("channel headers were overwritten: %+v", got)
			}
			if header := got[model.KeyHTTPHeader]; header != tc.headers {
				t.Fatalf("http-header = %q, want %q", header, tc.headers)
			}
			if strings.Contains(got[model.KeyHTTPHeader], "User-Agent:") || strings.Contains(got[model.KeyHTTPHeader], "Referer:") {
				t.Fatalf("source clear leaked into channel headers: %q", got[model.KeyHTTPHeader])
			}
		})
	}
}

func TestMergeSourceClearInheritedWithoutChannelHeaders(t *testing.T) {
	got := applyTestSourceHeaders(t, map[string]string{"User-Agent": "", "Referer": ""}, model.Channel{})
	if want := "Referer:\nUser-Agent:"; got[model.KeyHTTPHeader] != want {
		t.Fatalf("http-header = %q, want %q", got[model.KeyHTTPHeader], want)
	}
	if got[model.KeyHTTPUserAgent] != "" || got[model.KeyHTTPReferrer] != "" {
		t.Fatalf("source clear populated dedicated keys: %+v", got)
	}
}

func TestMergeSourceClearInheritedPerHeader(t *testing.T) {
	ch := model.Channel{model.KeyHTTPUserAgent: "ChannelUA"}
	got := applyTestSourceHeaders(t, map[string]string{"User-Agent": "", "Referer": ""}, ch)
	if got[model.KeyHTTPUserAgent] != "ChannelUA" {
		t.Fatalf("channel User-Agent = %q", got[model.KeyHTTPUserAgent])
	}
	if !strings.Contains(got[model.KeyHTTPHeader], "Referer:") || strings.Contains(got[model.KeyHTTPHeader], "User-Agent:") {
		t.Fatalf("http-header = %q, want only the Referer clear", got[model.KeyHTTPHeader])
	}
}

func TestMergeChannelClearBeatsSourceUserAgent(t *testing.T) {
	ch := model.Channel{model.KeyHTTPHeader: "User-Agent:"}
	got := applyTestSourceHeaders(t, map[string]string{"User-Agent": "SourceUA"}, ch)
	if got[model.KeyHTTPUserAgent] != "" {
		t.Fatalf("dedicated User-Agent = %q, want empty", got[model.KeyHTTPUserAgent])
	}
	if got[model.KeyHTTPHeader] != "User-Agent:" {
		t.Fatalf("http-header = %q, want the channel clear", got[model.KeyHTTPHeader])
	}
}

func TestMergeSourceHeadersStillApply(t *testing.T) {
	got := applyTestSourceHeaders(t, map[string]string{
		"User-Agent": "SourceUA",
		"Referer":    "https://source.example/",
		"X-Token":    "abc",
	}, model.Channel{})
	if got[model.KeyHTTPUserAgent] != "SourceUA" || got[model.KeyHTTPReferrer] != "https://source.example/" {
		t.Fatalf("dedicated keys = %+v", got)
	}
	if got[model.KeyHTTPHeader] != "X-Token: abc" {
		t.Fatalf("http-header = %q", got[model.KeyHTTPHeader])
	}
}
