package subtitle

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWave17BSubtitlesRejectMalformedDownloadURLs(t *testing.T) {
	client := &http.Client{Transport: providerTestTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("subtitle validator passed a malformed URL to the transport")
		return nil, nil
	})}
	for _, target := range []string{
		`https://127.0.0.1\.evil.example/download`,
		`https://media.example/download\archive`,
		"https://\ufffd.example/download",
	} {
		if cues, err := FetchSubtitleFromURL(t.Context(), client, target, nil); cues != nil || err == nil {
			t.Errorf("FetchSubtitleFromURL(%q) = %v, %v", target, cues, err)
		}
		if err := checkASRDownloadURL(target); err == nil {
			t.Errorf("checkASRDownloadURL accepted %q", target)
		}
	}
}

func TestWave17BSubtitleRedirectGuardsRejectMalformedHosts(t *testing.T) {
	base := &http.Client{}
	subtitles := subtitleURLGuardRedirects(base)
	asr, cleanup, err := asrDownloadClient(base)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	initial := &url.URL{Scheme: "https", Host: "media.example"}
	via := []*http.Request{{URL: initial}}
	for _, host := range []string{`127.0.0.1\.evil.example`, "\ufffd.example"} {
		req := &http.Request{URL: &url.URL{Scheme: "https", Host: host}}
		if err := subtitles.CheckRedirect(req, via); !errors.Is(err, errSubtitleRestrictedRedirect) {
			t.Errorf("caption redirect to %q = %v", host, err)
		}
		if err := asr(initial).CheckRedirect(req, via); !errors.Is(err, asrDownloadRestrictedError) {
			t.Errorf("ASR redirect to %q = %v", host, err)
		}
	}
}

func TestWave17BTranslatorGuardsActiveProxy(t *testing.T) {
	var forwarded atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		forwarded.Add(1)
		if !req.URL.IsAbs() {
			t.Errorf("proxy received non-absolute request URL %v", req.URL)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	custom, err := newCustomProxyClient(TranslatorConfig{UseCustomProxy: true, CustomProxyAddr: proxy.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer custom.CloseIdleConnections()

	for name, original := range map[string]*http.Client{"system": translationHTTPClient, "custom": custom} {
		t.Run(name, func(t *testing.T) {
			installed, ok := original.Transport.(*providerMetadataGuardTransport)
			if !ok {
				t.Fatal("translator client is missing its proxy metadata guard")
			}
			guard := *installed
			guard.lookupNetIP = func(_ context.Context, network, host string) ([]netip.Addr, error) {
				if network != "ip" {
					t.Errorf("DNS lookup family = %q, want ip", network)
				}
				switch host {
				case "edge-v4.example":
					return []netip.Addr{netip.MustParseAddr("8.8.8.8"), netip.MustParseAddr("169.254.169.254")}, nil
				case "edge-v6.example":
					return []netip.Addr{netip.MustParseAddr("fd00:ec2::254")}, nil
				case "local.example":
					return []netip.Addr{netip.MustParseAddr("192.168.1.20")}, nil
				case "xn--bcher-kva.example.":
					return []netip.Addr{netip.MustParseAddr("8.8.8.8")}, nil
				default:
					t.Fatalf("unexpected DNS lookup for %q", host)
					return nil, nil
				}
			}
			client := *original
			client.Transport = &guard
			start := forwarded.Load()
			for _, host := range []string{"", `127.0.0.1\.evil.example`, "\ufffd.example"} {
				body := &wave17BProviderBody{Reader: strings.NewReader("fixture")}
				req := &http.Request{URL: &url.URL{Scheme: "http", Host: host}, Body: body}
				if resp, err := guard.RoundTrip(req); resp != nil || !errors.Is(err, errProviderMetadataEndpoint) || !body.closed {
					t.Errorf("malformed provider %q = %v, %v, body closed = %v", host, resp, err, body.closed)
				}
			}
			for _, host := range []string{"edge-v4.example", "edge-v6.example", "metadata.google.internal", "169.254.169.254", "[fd00:ec2::254]"} {
				body := &wave17BProviderBody{Reader: strings.NewReader("fixture")}
				resp, err := client.Post("http://"+host+"/translate", "text/plain", body)
				if resp != nil || !errors.Is(err, errProviderMetadataEndpoint) || !body.closed {
					t.Errorf("provider %q = %v, %v, body closed = %v", host, resp, err, body.closed)
				}
			}
			if forwarded.Load() != start {
				t.Fatalf("proxy received %d restricted requests", forwarded.Load()-start)
			}
			for _, host := range []string{"bücher.example.", "local.example", "192.168.1.20"} {
				resp, err := client.Get("http://" + host + "/translate")
				if err != nil {
					t.Errorf("allowed provider %q: %v", host, err)
					continue
				}
				resp.Body.Close()
				if resp.StatusCode != http.StatusNoContent {
					t.Errorf("allowed provider %q returned %v", host, resp.StatusCode)
				}
			}
			if advanced := forwarded.Load() - start; advanced != 3 {
				t.Errorf("proxy received %d permitted requests, want 3", advanced)
			}
		})
	}
}

type wave17BProviderBody struct {
	io.Reader
	closed bool
}

func (b *wave17BProviderBody) Close() error {
	b.closed = true
	return nil
}
