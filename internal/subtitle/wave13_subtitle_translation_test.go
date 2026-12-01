package subtitle

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"binggantv/internal/source"
	"golang.org/x/net/dns/dnsmessage"
)

func TestWave13ProviderEndpointPolicy(t *testing.T) {
	for _, host := range []string{
		"metadata", "metadata.google.internal", "METADATA.GOOG.", "metadata.azure.internal",
		"instance-data", "instance-data.ec2.internal", "metadata。google。internal",
		"169.254.0.1", "169.254.169.254.", "0xa9fea9fe", "[fe80::1%25local]",
		"[fd00:ec2::254]", "[::ffff:169.254.169.254]", "[::169.254.169.254]",
		"[64:ff9b::169.254.169.254]", "[64:ff9b:1:a9fe:a9::]",
		"[2002:a9fe:a9fe::1]", "[2001:0:4136:e378:8000:63bf:5601:5601]",
	} {
		t.Run(host, func(t *testing.T) {
			if _, err := parseEndpoint("http://" + host + "/"); !errors.Is(err, errProviderMetadataEndpoint) {
				t.Fatalf("endpoint rejected with %v, want metadata/link-local error", err)
			}
		})
	}
	for _, raw := range []string{
		"http://example.test:", "http://example.test:0", "http://example.test:65536",
		"http://example.test:80:443", "http://[::1]:bad", "http://example.test/\x01",
		"http://example.test/\u0085", "http://user:pass@example.test/", "http://example.test/#",
	} {
		if _, err := parseEndpoint(raw); err == nil {
			t.Errorf("accepted malformed endpoint %q", raw)
		}
	}
	for _, raw := range []string{
		"http://localhost:11434/v1", "http://127.0.0.1:1", "http://[::1]:65535",
		"http://10.0.0.1", "http://172.16.0.1", "http://192.168.1.1", "https://example.com",
		"http://[fd00::1234]", "http://[64:ff9b::192.168.1.1]",
	} {
		if _, err := parseEndpoint(raw); err != nil {
			t.Errorf("rejected permitted endpoint %q: %v", raw, err)
		}
	}
}

func TestWave13ProviderDialGuard(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "local provider")
	}))
	defer server.Close()

	custom, err := newCustomProxyClient(TranslatorConfig{UseCustomProxy: true, CustomProxyAddr: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer custom.CloseIdleConnections()
	for _, client := range []*http.Client{translationHTTPClient, translationDirectHTTPClient, custom} {
		transport := source.BaseHTTPTransport(client.Transport)
		conn, err := transport.DialContext(t.Context(), "tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatalf("loopback dial: %v", err)
		}
		_ = conn.Close()
		conn, err = transport.DialContext(t.Context(), "tcp", "169.254.169.254:80")
		if conn != nil {
			_ = conn.Close()
		}
		if !errors.Is(err, errProviderMetadataEndpoint) {
			t.Fatalf("metadata dial: %v", err)
		}
	}
	body, err := providerHTTP(t.Context(), http.MethodGet, server.URL, nil, nil)
	if err != nil || string(body) != "local provider" {
		t.Fatalf("loopback HTTP = %q, %v", body, err)
	}

	dialer := translationDialer
	dialer.Resolver = &net.Resolver{PreferGo: true, Dial: wave13LinkLocalDNS}
	port := server.Listener.Addr().(*net.TCPAddr).Port
	conn, err := dialer.DialContext(t.Context(), "tcp4", fmt.Sprintf("provider-guard.invalid.:%d", port))
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.Is(err, errProviderMetadataEndpoint) {
		t.Fatalf("DNS-resolved link-local dial = %v; want metadata/link-local error", err)
	}
}

func wave13LinkLocalDNS(_ context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	go func() {
		defer server.Close()
		var size uint16
		if binary.Read(server, binary.BigEndian, &size) != nil {
			return
		}
		packet := make([]byte, size)
		var query dnsmessage.Message
		if _, err := io.ReadFull(server, packet); err != nil || query.Unpack(packet) != nil || len(query.Questions) != 1 {
			return
		}
		response := dnsmessage.Message{
			Header:    dnsmessage.Header{ID: query.ID, Response: true, RecursionAvailable: true},
			Questions: query.Questions,
		}
		if q := query.Questions[0]; q.Type == dnsmessage.TypeA {
			response.Answers = []dnsmessage.Resource{{
				Header: dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET},
				Body:   &dnsmessage.AResource{A: [4]byte{169, 254, 169, 254}},
			}}
		}
		answer, err := response.Pack()
		if err == nil {
			_, _ = server.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(answer))), answer...))
		}
	}()
	return client, nil
}

func TestWave13ProviderErrorRedaction(t *testing.T) {
	const queryValue = "abc+def"
	const proxyUser, proxyPass, nestedPass = "probe-user", "proxy-sentinel", "nested-sentinel"
	canonicalEncoded := url.QueryEscape(queryValue)
	rawEncoded := strings.ToLower(canonicalEncoded)
	endpoint := "http://provider.example/?key=" + rawEncoded + "&q=private%20caption"
	echoed := fmt.Sprintf("transport detail: http://%s:%s@proxy.example:8080 encoded %s %s private%%20caption private+caption decoded %s key=unknown-value",
		proxyUser, proxyPass, rawEncoded, canonicalEncoded, queryValue)
	for _, tc := range []struct {
		name  string
		reply providerTestTransport
		code  TranslationErrorCode
	}{
		{"nested transport errors", func(*http.Request) (*http.Response, error) {
			return nil, fmt.Errorf("outer layer: %w", &url.Error{Op: "Dial", URL: endpoint,
				Err: &url.Error{Op: "Proxy", URL: "https://user:" + nestedPass + "@proxy.example",
					Err: errors.New(echoed)}})
		}, TransErrNetworkError},
		{"HTTP error body", func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(echoed))}, nil
		}, TransErrHTTPStatus},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := withTranslatorProxy(t.Context(), translatorProxySettings{
				config: source.ProxyConfig{UseCustomProxy: true},
				client: &http.Client{Transport: tc.reply},
			})
			_, err := providerHTTP(ctx, http.MethodGet, endpoint, nil, nil)
			var reqErr *TranslationRequestError
			if !errors.As(err, &reqErr) || reqErr.Code != tc.code {
				t.Fatalf("got %v, want %s", err, tc.code)
			}
			msg := err.Error()
			for _, secret := range []string{nestedPass, proxyUser, proxyPass, rawEncoded, canonicalEncoded,
				"private%20caption", "private+caption", queryValue, "unknown-value"} {
				if strings.Contains(msg, secret) {
					t.Errorf("diagnostic leaked %q: %s", secret, msg)
				}
			}
			if !strings.Contains(msg, "transport detail") || !strings.Contains(msg, "proxy.example:8080") {
				t.Errorf("diagnostic lost safe content: %s", msg)
			}
		})
	}
}

func TestWave13TencentMissingCredentials(t *testing.T) {
	for _, config := range []TranslatorConfig{
		{}, {TencentSecretID: "id"}, {TencentSecretID: " ", TencentSecretKey: "key"},
	} {
		_, err := requestTencent(t.Context(), config, "hello")
		var requestErr *TranslationRequestError
		if !errors.As(err, &requestErr) || requestErr.Provider != ProviderTencent || requestErr.Code != TransErrMissingCredentials {
			t.Fatalf("missing Tencent credentials returned %v", err)
		}
	}
}

func TestWave13TranslationSharesTruncatedText(t *testing.T) {
	prefix := strings.Repeat("字", maxTranslateTextRunes)
	started := make(chan struct{}, 2)
	finish := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Text string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Text != prefix {
			t.Errorf("provider got %d bytes of text, want %d: %v", len(payload.Text), len(prefix), err)
		}
		started <- struct{}{}
		select {
		case <-finish:
			_, _ = io.WriteString(w, `{"result":"translated"}`)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer func() {
		select {
		case <-finish:
		default:
			close(finish)
		}
	}()
	tr := NewTranslator(TranslatorConfig{Provider: ProviderMTranServer, MTranCustom: true, MTranServerBaseURL: server.URL})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	result := make(chan error, 2)
	translate := func(suffix string) {
		got, err := tr.Translate(ctx, prefix+suffix, nil, MediaContext{})
		if err == nil && got != "translated" {
			err = fmt.Errorf("translation = %q", got)
		}
		result <- err
	}
	go translate("第一句")
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go translate("第二句")
	wave13WaitTranslator(t, ctx, tr, func() bool {
		call := tr.inFlight[prefix]
		return call != nil && call.waiters == 2
	})
	close(finish)
	for range 2 {
		if err := <-result; err != nil {
			t.Fatal(err)
		}
	}
	if got, err := tr.Translate(ctx, prefix+"第三句", nil, MediaContext{}); err != nil || got != "translated" {
		t.Fatalf("cached translation = %q, %v", got, err)
	}
	if len(started) != 0 {
		t.Fatal("text suffix outside the provider limit caused an extra request")
	}
}

func TestWave13TranslationPendingLimit(t *testing.T) {
	finish := make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(finish) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-finish:
			_, _ = io.WriteString(w, `{"result":"translated"}`)
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	config := TranslatorConfig{Provider: ProviderMTranServer, MTranCustom: true, MTranServerBaseURL: server.URL}
	tr := NewTranslator(config)
	ctx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()
	var workers sync.WaitGroup
	defer func() {
		cancelWork()
		unblock()
		workers.Wait()
	}()
	for i := range maxPendingTranslations {
		workers.Go(func() {
			_, _ = tr.Translate(workCtx, fmt.Sprintf("line %d", i), nil, MediaContext{})
		})
	}
	wave13WaitTranslator(t, ctx, tr, func() bool { return len(tr.inFlight) == maxPendingTranslations })

	rejected := func() {
		t.Helper()
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if _, err := tr.Translate(short, "overflow", nil, MediaContext{}); !errors.Is(err, ErrTranslationBusy) {
			t.Fatalf("overflow returned %v, want busy", err)
		}
	}
	rejected()
	workers.Go(func() {
		_, _ = tr.Translate(workCtx, "line 0", nil, MediaContext{})
	})
	wave13WaitTranslator(t, ctx, tr, func() bool {
		call := tr.inFlight["line 0"]
		return call != nil && call.waiters == 2
	})

	tr.UpdateConfig(config)
	rejected()
	cancelWork()
	workers.Wait()
	wave13WaitTranslator(t, ctx, tr, func() bool { return tr.activeCalls == 0 })
	unblock()
	if got, err := tr.Translate(ctx, "overflow", nil, MediaContext{}); err != nil || got != "translated" {
		t.Fatalf("translation after the queue drained = %q, %v", got, err)
	}
}

func wave13WaitTranslator(t *testing.T, ctx context.Context, tr *Translator, state func() bool) {
	t.Helper()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		tr.mu.Lock()
		ok := state()
		tr.mu.Unlock()
		if ok {
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("translator did not reach expected state: %v", ctx.Err())
		}
	}
}

func TestWave13LLMSystemPromptCacheLimit(t *testing.T) {
	var workers sync.WaitGroup
	for i := range 4 * maxLLMSystemPrompts {
		workers.Go(func() {
			tag := fmt.Sprintf("en-v%04x", i)
			got := llmSystemPromptFor(TranslatorConfig{SourceLang: tag, TargetLang: "fr"})
			if !strings.Contains(got, "from "+tag+" into fr.") {
				t.Errorf("wrong prompt for %s: %s", tag, got)
			}
			llmSystemPromptCache.Lock()
			size := len(llmSystemPromptCache.prompts)
			llmSystemPromptCache.Unlock()
			if size > maxLLMSystemPrompts {
				t.Errorf("cache grew to %d entries", size)
			}
		})
	}
	workers.Wait()
}

func TestWave13WindowsACPNoBestFitPolicy(t *testing.T) {
	for _, cp := range []uint32{42, 54936, 65000, 65001, 50220, 50223, 50229, 57002, 57011} {
		if windowsACPAllowsNoBestFit(cp) {
			t.Errorf("code page %d must use zero flags and no default-char pointer", cp)
		}
	}
	for _, cp := range []uint32{1252, 936, 950, 50219, 50230, 57001, 57012} {
		if !windowsACPAllowsNoBestFit(cp) {
			t.Errorf("code page %d should use WC_NO_BEST_FIT_CHARS", cp)
		}
	}
}

func TestWave13PunctuationActivePointer(t *testing.T) {
	const version = punctuationModelDirectory + ".v2"
	for _, kind := range []string{"valid", "oversized", "symlink", "directory", "unrelated"} {
		t.Run(kind, func(t *testing.T) {
			base := t.TempDir()
			for _, dir := range []string{version, "other-model"} {
				if err := os.Mkdir(filepath.Join(base, dir), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			pointer := filepath.Join(base, punctuationModelDirectory+".active")
			write := func(path, value string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "valid":
				write(pointer, version+strings.Repeat(" ", 256-len(version)))
			case "oversized":
				write(pointer, version+strings.Repeat(" ", 257-len(version)))
			case "symlink":
				target := filepath.Join(base, "pointer-target")
				write(target, version)
				if err := os.Symlink(target, pointer); err != nil {
					if runtime.GOOS == "windows" {
						t.Skipf("cannot create test symlink: %v", err)
					}
					t.Fatal(err)
				}
			case "directory":
				if err := os.Mkdir(pointer, 0o700); err != nil {
					t.Fatal(err)
				}
			case "unrelated":
				write(pointer, "other-model")
			}
			dirs := punctuationModelDirs(base)
			first := punctuationModelDirectory
			if kind == "valid" {
				first = version
			}
			if dirs[0] != canonicalPath(filepath.Join(base, first)) || slices.Contains(dirs, canonicalPath(filepath.Join(base, "other-model"))) {
				t.Fatalf("unexpected model directory order: %v", dirs)
			}
		})
	}
}
