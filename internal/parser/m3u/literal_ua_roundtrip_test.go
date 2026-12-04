package m3u

import (
	"strings"
	"testing"

	"binggantv/internal/model"
)

func TestExportM3URoundTripLiteralUserAgent(t *testing.T) {
	subRoute := model.Channel{
		model.KeyName:                 "Captured Stream",
		model.KeyURL:                  "https://cdn.example.test/backup.m3u8",
		model.KeyHTTPUserAgent:        "SubFixture [0-9]",
		model.KeyHTTPUserAgentLiteral: "1",
	}
	primary := model.Channel{
		model.KeyName:                 "Captured Stream",
		model.KeyGroupTitle:           "Browser",
		model.KeyURL:                  "https://cdn.example.test/main.m3u8",
		model.KeyHTTPUserAgent:        "Fixture [A-Z]",
		model.KeyHTTPUserAgentLiteral: "1",
	}
	primary.SetSubChannels([]model.Channel{subRoute})

	templated := model.Channel{
		model.KeyName:          "Template Stream",
		model.KeyGroupTitle:    "Live",
		model.KeyURL:           "https://cdn.example.test/template.m3u8",
		model.KeyHTTPUserAgent: "Template [A-Z]",
	}

	exported := ExportM3U(&model.PlaylistResult{
		Channels: []model.Channel{primary, templated},
	})
	if !strings.Contains(exported, `http-user-agent-literal="1"`) {
		t.Fatalf("exported M3U omitted literal User-Agent attribute:\n%s", exported)
	}

	parsed, err := ParseString(exported)
	if err != nil {
		t.Fatalf("ParseString(exported): %v", err)
	}
	if len(parsed.Channels) != 2 {
		t.Fatalf("len(parsed.Channels) = %d, want 2", len(parsed.Channels))
	}

	gotPrimary := parsed.Channels[0]
	if gotPrimary[model.KeyHTTPUserAgent] != "Fixture [A-Z]" {
		t.Fatalf("primary UA = %q, want %q", gotPrimary[model.KeyHTTPUserAgent], "Fixture [A-Z]")
	}
	if gotPrimary[model.KeyHTTPUserAgentLiteral] != "1" {
		t.Fatalf("primary literal flag = %q, want \"1\"", gotPrimary[model.KeyHTTPUserAgentLiteral])
	}

	subs := gotPrimary.SubChannels()
	if len(subs) != 1 {
		t.Fatalf("len(SubChannels) = %d, want 1", len(subs))
	}
	if subs[0][model.KeyHTTPUserAgent] != "SubFixture [0-9]" {
		t.Fatalf("sub route UA = %q, want %q", subs[0][model.KeyHTTPUserAgent], "SubFixture [0-9]")
	}
	if subs[0][model.KeyHTTPUserAgentLiteral] != "1" {
		t.Fatalf("sub route literal flag = %q, want \"1\"", subs[0][model.KeyHTTPUserAgentLiteral])
	}

	gotTemplate := parsed.Channels[1]
	if gotTemplate[model.KeyHTTPUserAgent] != "Template [A-Z]" {
		t.Fatalf("template UA = %q, want %q", gotTemplate[model.KeyHTTPUserAgent], "Template [A-Z]")
	}
	if gotTemplate[model.KeyHTTPUserAgentLiteral] != "" {
		t.Fatalf("non-literal channel unexpectedly gained literal flag %q", gotTemplate[model.KeyHTTPUserAgentLiteral])
	}
}

func TestParseM3ULiteralUserAgentValidation(t *testing.T) {
	// 1. Non-"1" values must be ignored.
	// 2. Rejected/injected http-user-agent must not let http-user-agent-literal mark
	//    the global header User-Agent as literal.
	// 3. Per-route |User-Agent= override must clear the inherited literal flag.
	input := strings.Join([]string{
		`#EXTM3U http-user-agent="Global [A-Z]"`,
		`#EXTINF:-1 http-user-agent="Fixture [A-Z]" http-user-agent-literal="0",FalseFlag`,
		`https://cdn.example.test/false.m3u8`,
		`#EXTINF:-1 http-user-agent="Bad&#13;&#10;Injected" http-user-agent-literal="1",InjectedUA`,
		`https://cdn.example.test/injected.m3u8`,
		`#EXTINF:-1 http-user-agent="Literal [A-Z]" http-user-agent-literal="1",RouteOverride`,
		`https://cdn.example.test/a.m3u8#https://cdn.example.test/b.m3u8|User-Agent=RouteTpl [A-Z]`,
	}, "\n") + "\n"

	parsed, err := ParseString(input)
	if err != nil {
		t.Fatalf("ParseString: %v", err)
	}
	if len(parsed.Channels) != 3 {
		t.Fatalf("len(Channels) = %d, want 3", len(parsed.Channels))
	}

	if parsed.Channels[0][model.KeyHTTPUserAgentLiteral] != "" {
		t.Fatalf("http-user-agent-literal=\"0\" should not be retained: %q", parsed.Channels[0][model.KeyHTTPUserAgentLiteral])
	}
	if parsed.Channels[1][model.KeyHTTPUserAgent] != "Global [A-Z]" || parsed.Channels[1][model.KeyHTTPUserAgentLiteral] != "" {
		t.Fatalf("injected UA fallback got UA=%q literal=%q, want Global [A-Z] / empty",
			parsed.Channels[1][model.KeyHTTPUserAgent], parsed.Channels[1][model.KeyHTTPUserAgentLiteral])
	}
	if parsed.Channels[2][model.KeyHTTPUserAgentLiteral] != "1" {
		t.Fatalf("primary route should keep literal flag, got %q", parsed.Channels[2][model.KeyHTTPUserAgentLiteral])
	}
	subs := parsed.Channels[2].SubChannels()
	if len(subs) != 1 || subs[0][model.KeyHTTPUserAgent] != "RouteTpl [A-Z]" || subs[0][model.KeyHTTPUserAgentLiteral] != "" {
		t.Fatalf("route override sub = %+v, want RouteTpl [A-Z] with empty literal flag", subs)
	}

	// Export must not emit http-user-agent-literal when UA is empty or flag != "1".
	exported := ExportM3U(&model.PlaylistResult{
		Channels: []model.Channel{
			{model.KeyName: "NoUA", model.KeyURL: "https://cdn.example.test/noua.m3u8", model.KeyHTTPUserAgentLiteral: "1"},
			{model.KeyName: "ZeroFlag", model.KeyURL: "https://cdn.example.test/zero.m3u8", model.KeyHTTPUserAgent: "X [A-Z]", model.KeyHTTPUserAgentLiteral: "0"},
		},
	})
	if strings.Contains(exported, model.KeyHTTPUserAgentLiteral) {
		t.Fatalf("export should omit invalid/orphan literal flag:\n%s", exported)
	}
}
