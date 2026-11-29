// Package subtitle parses caption tracks and translates subtitles from live feeds
// and local speech recognition.
package subtitle

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"kankan/internal/source"
)

type Provider string

const (
	ProviderSystem      Provider = "system"
	ProviderMicrosoft   Provider = "microsoft"
	ProviderGoogle      Provider = "google"
	ProviderDeepL       Provider = "deepl"
	ProviderTencent     Provider = "tencent"
	ProviderMTranServer Provider = "mtranserver"
	ProviderLLM         Provider = "llm"
)

type TranslationMode string

const (
	ModeBilingual  TranslationMode = "bilingual"
	ModeTranslated TranslationMode = "translated"
)

type MediaContext struct {
	ChannelName  string
	Category     string
	ProgramTitle string
}

// TranslatorConfig configures a provider. An empty source uses auto-detection;
// an empty target defaults to Simplified Chinese.
type TranslatorConfig struct {
	Provider   Provider
	SourceLang string
	TargetLang string

	MicrosoftAPIKey    string
	MicrosoftRegion    string
	HasCustomMicrosoft bool
	GoogleAPIKey       string
	HasCustomGoogle    bool
	DeepLAuthKey       string
	DeepLEndpoint      string
	// DeepLCustom selects the user's own DeepL key/endpoint. When false (the
	// default) an empty DeepLAuthKey keeps using the keyless DeepL web
	// fallback; a configured key still takes the documented REST path.
	DeepLCustom        bool
	TencentSecretID    string
	TencentSecretKey   string
	TencentRegion      string
	MTranServerBaseURL string
	MTranServerAPIKey  string
	// MTranCustom selects a user-hosted MTranServer. When false (the default)
	// an empty MTranServerBaseURL uses the built-in https://mt.aptv.app.
	MTranCustom        bool
	LLMBaseURL         string
	LLMAPIKey          string
	LLMModel           string
	LLMDisableThinking bool
	LLMEnableContext   bool
	LLMMaxContextLines int

	// SystemFallback optionally selects free Microsoft or Google translation
	// when Apple Translation is unavailable.
	SystemFallback Provider

	// EndpointOverride replaces the full translation endpoint. For Edge free
	// translation it also uses /translate/auth on that host unless the auth
	// endpoint is set explicitly.
	EndpointOverride         string
	EdgeAuthEndpointOverride string

	// deeplWebEndpointOverride redirects the keyless DeepL web JSON-RPC
	// fallback used when no authentication key is configured. It is
	// unexported so that only tests and in-package callers can point it at a
	// local server.
	deeplWebEndpointOverride string

	// DisableSystemProxy disables ambient HTTP_PROXY/HTTPS_PROXY environment proxies.
	DisableSystemProxy bool

	// Optional explicit proxy configuration (mirrors global custom proxy settings).
	UseCustomProxy  bool
	CustomProxyType string
	CustomProxyAddr string
}

type translatorProxyCtxKey struct{}

// translatorProxySettings carries one request's proxy policy together with the
// Translator's cached custom-proxy client, so providerHTTP never rebuilds an
// http.Transport per translated subtitle line.
type translatorProxySettings struct {
	config source.ProxyConfig
	client *http.Client
	err    error
}

func withTranslatorProxy(ctx context.Context, settings translatorProxySettings) context.Context {
	return context.WithValue(ctx, translatorProxyCtxKey{}, settings)
}

func translatorProxyFromContext(ctx context.Context) (translatorProxySettings, bool) {
	v, ok := ctx.Value(translatorProxyCtxKey{}).(translatorProxySettings)
	return v, ok
}

var (
	ErrSystemTranslationUnavailable = errors.New("Apple Translation is unavailable in this build; configure Microsoft or Google as a fallback")
	ErrTranslationRecentlyFailed    = errors.New("translation recently failed; retry after the failure cache expires")
)

// TranslationErrorCode enumerates the SubtitleTranslator.TranslationRequestError
// branches APTV reports. Values are stable strings suitable for UI switches.
type TranslationErrorCode string

const (
	TransErrMissingAPIKey        TranslationErrorCode = "missingAPIKey"
	TransErrMissingCredentials   TranslationErrorCode = "missingCredentials"
	TransErrInvalidEndpoint      TranslationErrorCode = "invalidEndpoint"
	TransErrInvalidResponse      TranslationErrorCode = "invalidResponse"
	TransErrRateLimited          TranslationErrorCode = "rateLimited"
	TransErrGoogleWebRateLimited TranslationErrorCode = "googleWebRateLimited"
	TransErrTimeout              TranslationErrorCode = "timeout"
	TransErrNetworkError         TranslationErrorCode = "networkError"
	TransErrHTTPStatus           TranslationErrorCode = "httpStatus"
	TransErrAuthFailed           TranslationErrorCode = "authFailed"
	TransErrQuotaExceeded        TranslationErrorCode = "quotaExceeded"
	TransErrSystemUnavailable    TranslationErrorCode = "systemUnavailable"
)

// TranslationRequestError is the typed provider failure APTV surfaces instead
// of one generic message. Code names the branch, Message carries the
// user-facing guidance, and Err preserves the wrapped cause for errors.Is.
type TranslationRequestError struct {
	Code       TranslationErrorCode
	Provider   Provider
	StatusCode int
	Message    string
	Err        error
}

func (e *TranslationRequestError) Error() string {
	if e == nil {
		return ""
	}
	message := e.Message
	if message == "" {
		message = "translation request failed"
	}
	if e.Err != nil {
		return message + ": " + e.Err.Error()
	}
	return message
}

func (e *TranslationRequestError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// translationStatusErrorCode maps an HTTP status onto APTV's error branches so
// callers can react to auth, quota, and rate-limit failures separately.
func translationStatusErrorCode(status int) TranslationErrorCode {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return TransErrAuthFailed
	case http.StatusPaymentRequired:
		return TransErrQuotaExceeded
	case http.StatusTooManyRequests:
		return TransErrRateLimited
	default:
		return TransErrHTTPStatus
	}
}

const (
	failureCacheTTL     = 30 * time.Second
	maxCacheEntries     = 4096
	cacheEvictionRatio  = 4 // evict the oldest 25% instead of the whole cache
	maxContextLines     = 20
	defaultContextLines = 5
)

var translationHTTPClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = source.SystemProxyDynamic
	return &http.Client{
		Timeout:   15 * time.Second,
		Transport: tr,
		// Custom provider credentials must stay on the configured endpoint.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}()

var translationDirectHTTPClient = func() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	return &http.Client{
		Timeout:       15 * time.Second,
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}()

// Translator is safe for concurrent use. Construct one with NewTranslator and
// reuse it across subtitle requests.
type Translator struct {
	mu            sync.Mutex
	config        TranslatorConfig
	configVersion uint64
	cache         map[string]string
	cacheOrder    []string // insertion order of cache keys, for age-based eviction
	failureCache  map[string]time.Time
	inFlight      map[string]*inFlightCall
	edge          *edgeTokenCache

	// customProxyClient is built once per configuration and reused by every
	// request; UpdateConfig and Close release the previous client's idle
	// connections.
	customProxyClient *http.Client
	customProxyErr    error
}

type inFlightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int // protected by Translator.mu
	result  string
	err     error
}

func NewTranslator(config TranslatorConfig) *Translator {
	t := &Translator{}
	t.UpdateConfig(config)
	return t
}

// ConfigVersion returns a monotonically increasing generation bumped on every UpdateConfig.
func (t *Translator) ConfigVersion() uint64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.configVersion
}

// UpdateConfig invalidates cached translations, failures, and Edge credentials.
// Calls already in progress may complete against their original configuration.
// A custom proxy client is rebuilt here (never per request) and the previous
// client's idle connections are closed.
func (t *Translator) UpdateConfig(config TranslatorConfig) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.config = normalizeConfig(config)
	t.configVersion++
	t.cache = make(map[string]string)
	t.cacheOrder = nil
	t.failureCache = make(map[string]time.Time)
	t.inFlight = make(map[string]*inFlightCall)
	t.edge = &edgeTokenCache{gate: make(chan struct{}, 1)}
	previous := t.customProxyClient
	t.customProxyClient, t.customProxyErr = newCustomProxyClient(t.config)
	if previous != nil && previous != t.customProxyClient {
		previous.CloseIdleConnections()
	}
}

// newCustomProxyClient builds the pooled client for a custom proxy setting.
// A nil client with a nil error means no custom proxy is configured.
func newCustomProxyClient(config TranslatorConfig) (*http.Client, error) {
	if !config.UseCustomProxy {
		return nil, nil
	}
	client, err := source.NewHTTPClient(15*time.Second, source.ProxyConfig{
		UseCustomProxy:  true,
		CustomProxyType: config.CustomProxyType,
		CustomProxyAddr: config.CustomProxyAddr,
	})
	if err != nil {
		return nil, fmt.Errorf("invalid translation proxy: %w", err)
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client, nil
}

// Close releases idle connections held by the cached custom-proxy client while
// keeping the client itself reusable. The Translator can keep translating
// afterwards: the next request reuses the same pooled client (or the settings
// configured by the last UpdateConfig), so closing sockets never breaks a
// custom-proxy configuration.
func (t *Translator) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	client := t.customProxyClient
	t.mu.Unlock()
	if client != nil {
		client.CloseIdleConnections()
	}
}

func normalizeConfig(config TranslatorConfig) TranslatorConfig {
	if config.Provider == "" {
		config.Provider = ProviderSystem
	}
	config.SourceLang = strings.TrimSpace(config.SourceLang)
	if config.SourceLang == "" || strings.EqualFold(config.SourceLang, "auto") {
		config.SourceLang = "auto"
	} else {
		config.SourceLang = canonicalLanguage(config.SourceLang)
	}
	config.TargetLang = strings.TrimSpace(config.TargetLang)
	if config.TargetLang == "" || strings.EqualFold(config.TargetLang, "auto") {
		config.TargetLang = langSimplifiedChinese
	} else {
		config.TargetLang = canonicalLanguage(config.TargetLang)
	}
	if config.TencentRegion == "" {
		config.TencentRegion = "ap-guangzhou"
	}
	if config.LLMMaxContextLines == 0 {
		config.LLMMaxContextLines = defaultContextLines
	}
	config.LLMMaxContextLines = min(max(config.LLMMaxContextLines, 1), maxContextLines)
	return config
}

func (c TranslatorConfig) resolved() (TranslatorConfig, error) {
	if c.Provider != ProviderSystem {
		return c, nil
	}
	switch c.SystemFallback {
	case ProviderMicrosoft:
		c.Provider = ProviderMicrosoft
		c.HasCustomMicrosoft = false
	case ProviderGoogle:
		c.Provider = ProviderGoogle
		c.HasCustomGoogle = false
	default:
		return c, &TranslationRequestError{
			Code:     TransErrSystemUnavailable,
			Provider: ProviderSystem,
			Message:  "系统翻译不可用",
			Err:      ErrSystemTranslationUnavailable,
		}
	}
	return c, nil
}

// Translate translates one subtitle. For LLM requests, only the context sent
// with the request participates in the cache key.
func (t *Translator) Translate(ctx context.Context, text string, contextLines []string, media MediaContext) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", nil
	}

	t.mu.Lock()
	config, err := normalizeConfig(t.config).resolved()
	if err != nil {
		t.mu.Unlock()
		return "", err
	}
	key := text
	if config.Provider == ProviderLLM {
		key = llmUserMessage(config, text, contextLines, media)
	}
	if result, ok := t.cache[key]; ok {
		t.mu.Unlock()
		return result, nil
	}
	if failedAt, ok := t.failureCache[key]; ok {
		if time.Since(failedAt) < failureCacheTTL {
			t.mu.Unlock()
			return "", ErrTranslationRecentlyFailed
		}
		delete(t.failureCache, key)
	}

	version := t.configVersion
	proxyClient, proxyErr := t.customProxyClient, t.customProxyErr
	call := t.inFlight[key]
	if call == nil {
		// A subscriber cancellation only stops the request once all subscribers
		// have left. The HTTP client provides the request deadline.
		requestCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		call = &inFlightCall{done: make(chan struct{}), cancel: cancel}
		t.inFlight[key] = call
		go t.translateShared(requestCtx, call, version, config, t.edge, proxyClient, proxyErr, text, key)
	}
	call.waiters++
	t.mu.Unlock()

	select {
	case <-call.done:
		return call.result, call.err
	case <-ctx.Done():
		t.mu.Lock()
		call.waiters--
		if call.waiters == 0 && t.configVersion == version && t.inFlight[key] == call {
			delete(t.inFlight, key)
		}
		if call.waiters == 0 {
			call.cancel()
		}
		t.mu.Unlock()
		return "", ctx.Err()
	}
}

func (t *Translator) translateShared(ctx context.Context, call *inFlightCall, version uint64, config TranslatorConfig, edge *edgeTokenCache, proxyClient *http.Client, proxyErr error, text, key string) {
	defer call.cancel()
	call.result, call.err = requestTranslation(ctx, config, edge, proxyClient, proxyErr, text, key)

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.configVersion == version && t.inFlight[key] == call {
		delete(t.inFlight, key)
		if call.err == nil {
			t.cacheTranslationLocked(key, call.result)
		} else if ctx.Err() == nil {
			now := time.Now()
			if len(t.failureCache) >= maxCacheEntries {
				for key, failedAt := range t.failureCache {
					if now.Sub(failedAt) >= failureCacheTTL {
						delete(t.failureCache, key)
					}
				}
			}
			if len(t.failureCache) < maxCacheEntries {
				t.failureCache[key] = now
			}
		}
	}
	close(call.done)
}

// cacheTranslationLocked stores a translation and evicts the oldest quarter of
// the cache when it is full. A full clear would reprocess every visible
// subtitle at once; age-based eviction keeps the popular recent tail.
func (t *Translator) cacheTranslationLocked(key, value string) {
	if len(t.cache) >= maxCacheEntries {
		t.evictOldestCacheLocked(len(t.cache) / cacheEvictionRatio)
	}
	if _, exists := t.cache[key]; !exists {
		t.cacheOrder = append(t.cacheOrder, key)
	}
	t.cache[key] = value
}

func (t *Translator) evictOldestCacheLocked(count int) {
	if count < 1 {
		count = 1
	}
	if count > len(t.cacheOrder) {
		count = len(t.cacheOrder)
	}
	for _, key := range t.cacheOrder[:count] {
		delete(t.cache, key)
	}
	remaining := copy(t.cacheOrder, t.cacheOrder[count:])
	t.cacheOrder = t.cacheOrder[:remaining]
}

// TestConnection sends an uncached English sample to the configured provider.
func (t *Translator) TestConnection(ctx context.Context) (latency time.Duration, sample string, err error) {
	start := time.Now()
	t.mu.Lock()
	config, edge := normalizeConfig(t.config), t.edge
	proxyClient, proxyErr := t.customProxyClient, t.customProxyErr
	t.mu.Unlock()
	config, err = config.resolved()
	if err != nil {
		return time.Since(start), "", err
	}

	const text = "Hello world"
	config.SourceLang = "en"
	sample, err = requestTranslation(ctx, config, edge, proxyClient, proxyErr, text, llmUserMessage(config, text, nil, MediaContext{}))
	return time.Since(start), sample, err
}

func requestTranslation(ctx context.Context, config TranslatorConfig, edge *edgeTokenCache, proxyClient *http.Client, proxyErr error, text, llmMessage string) (string, error) {
	ctx = withTranslatorProxy(ctx, translatorProxySettings{
		config: source.ProxyConfig{
			UseSystemProxy:  !config.DisableSystemProxy,
			UseCustomProxy:  config.UseCustomProxy,
			CustomProxyType: config.CustomProxyType,
			CustomProxyAddr: config.CustomProxyAddr,
		},
		client: proxyClient,
		err:    proxyErr,
	})
	var result string
	var err error
	switch config.Provider {
	case ProviderLLM:
		result, err = requestLLM(ctx, config, llmMessage)
	case ProviderMicrosoft:
		result, err = requestMicrosoft(ctx, config, edge, text)
	case ProviderGoogle:
		result, err = requestGoogle(ctx, config, text)
	case ProviderDeepL:
		result, err = requestDeepL(ctx, config, text)
	case ProviderTencent:
		result, err = requestTencent(ctx, config, text)
	case ProviderMTranServer:
		result, err = requestMTranServer(ctx, config, text)
	default:
		return "", fmt.Errorf("unknown translation provider %q", config.Provider)
	}
	if err != nil {
		return "", fmt.Errorf("%s translation: %w", config.Provider, err)
	}
	result = strings.TrimSpace(result)
	if result == "" {
		return "", fmt.Errorf("%s translation: empty translation response", config.Provider)
	}
	return result, nil
}
