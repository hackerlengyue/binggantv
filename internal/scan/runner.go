package scan

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"binggantv/internal/model"
	"binggantv/internal/netx"
	"binggantv/internal/source"
)

// Config defines the candidates, worker limits, and connection options for a scan.
type Config struct {
	Template           string
	Mode               Mode
	Concurrency        int
	Timeout            time.Duration
	MaxCandidates      int
	UserAgent          string
	Headers            map[string]string
	ProxyURL           string
	DisableSystemProxy bool
	RTSPOverTCP        bool
	FFprobePath        string
	Client             *http.Client
}

// Phase is the current or terminal state of a scan.
type Phase string

const (
	PhaseIdle      Phase = "idle"
	PhaseRunning   Phase = "running"
	PhaseCompleted Phase = "completed"
	PhaseCancelled Phase = "cancelled"
)

// Result records the outcome of probing a candidate.
type Result struct {
	Candidate Candidate
	Reachable bool
	Meta      ProbeMetadata
	UserAgent string
	Error     string
}

// Progress is a snapshot of the scan. Latest is set for each completed probe.
type Progress struct {
	Phase     Phase
	Total     int
	Completed int
	Found     int
	Latest    *Result
}

var errProbeTimeout = fmt.Errorf("scan probe: %w", context.DeadlineExceeded)

// progressSink serializes scan state updates and progress delivery. The state mutex is
// never held while onProgress runs, so a callback may inspect the scan without deadlocking.
type progressSink struct {
	onProgress func(Progress)
	// emitMu orders state updates with callback delivery: callbacks never overlap and
	// Completed/Founds counters never go backwards, even with many workers.
	emitMu   sync.Mutex
	mu       sync.Mutex
	progress Progress
	results  []Result
}

func newProgressSink(onProgress func(Progress)) *progressSink {
	return &progressSink{onProgress: onProgress}
}

func (s *progressSink) deliver(snapshot Progress) {
	if s.onProgress != nil {
		s.onProgress(snapshot)
	}
}

// setPhase updates the phase and delivers the resulting snapshot.
func (s *progressSink) setPhase(phase Phase) {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.mu.Lock()
	s.progress.Phase = phase
	snapshot := s.progress
	s.mu.Unlock()
	s.deliver(snapshot)
}

// record appends a completed probe and delivers its snapshot while mu is released.
func (s *progressSink) record(result Result) {
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.mu.Lock()
	s.results = append(s.results, result)
	s.progress.Completed++
	if result.Reachable {
		s.progress.Found++
	}
	snapshot := s.progress
	s.mu.Unlock()
	if s.onProgress != nil {
		latest := result
		snapshot.Latest = &latest
		s.onProgress(snapshot)
	}
}

// snapshot returns a consistent view of the counters and collected results.
func (s *progressSink) snapshot() (Progress, []Result) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress, slices.Clone(s.results)
}

// Run probes candidates with a bounded worker pool and reports progress serially.
// Cancellation returns PhaseCancelled with the finished probes in candidate order.
// Configuration errors return PhaseIdle. Individual probe errors are in Result.
func Run(ctx context.Context, cfg Config, onProgress func(Progress)) ([]Result, Phase, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Concurrency < 1 || cfg.Concurrency > 99 {
		return nil, PhaseIdle, &ConfigurationError{
			Reason: ConfigurationReasonInvalidConcurrency,
			Detail: fmt.Sprintf("scan concurrency must be between 1 and 99 (got %d)", cfg.Concurrency),
		}
	}
	if cfg.Timeout < time.Second || cfg.Timeout > 99*time.Second {
		return nil, PhaseIdle, &ConfigurationError{
			Reason: ConfigurationReasonInvalidTimeout,
			Detail: fmt.Sprintf("scan timeout must be between 1s and 99s (got %s)", cfg.Timeout),
		}
	}
	if cfg.Mode != ModeHTTP && cfg.Mode != ModeEnhanced {
		return nil, PhaseIdle, &ConfigurationError{
			Reason: ConfigurationReasonInvalidMode,
			Detail: fmt.Sprintf("unsupported scan mode %q", cfg.Mode),
		}
	}
	// Evaluate the effective User-Agent once for the scan. Keep its template in
	// results so channels can resolve their own UA when opened.
	effectiveUA, uaHeader := effectiveScanUserAgent(cfg.UserAgent, cfg.Headers)
	wireUA := effectiveUA
	if netx.HasUAExpressionSyntax(effectiveUA) {
		resolved, err := netx.EvaluateUAExpr(effectiveUA, nil, netx.DefaultMaxUAOutputLen)
		if err != nil {
			return nil, PhaseIdle, &ConfigurationError{
				Reason: ConfigurationReasonInvalidUserAgent,
				Detail: fmt.Sprintf("invalid scan user agent: %v", err),
				Err:    err,
			}
		}
		wireUA = resolved
	}
	candidates, err := ExpandTemplate(cfg.Template, cfg.MaxCandidates)
	if err != nil {
		return nil, PhaseIdle, newTemplateConfigurationError(err)
	}
	progress := newProgressSink(onProgress)
	progress.progress = Progress{Phase: PhaseRunning, Total: len(candidates)}
	progress.results = make([]Result, 0, len(candidates))
	streamURLs := make([]*url.URL, len(candidates))
	for i, candidate := range candidates {
		if ctx.Err() != nil {
			progress.setPhase(PhaseCancelled)
			return nil, PhaseCancelled, nil
		}
		streamURLs[i], err = validateStreamURL(candidate.URL, cfg.Mode)
		if err != nil {
			return nil, PhaseIdle, newCandidateConfigurationError(candidate.Index, err)
		}
	}
	var ffprobe string
	if cfg.Mode == ModeEnhanced {
		ffprobe, err = locateFFprobe(cfg.FFprobePath)
		if err != nil {
			return nil, PhaseIdle, err
		}
	}
	cfg.Headers = maps.Clone(cfg.Headers)
	if uaHeader != "" && wireUA != effectiveUA {
		cfg.Headers[uaHeader] = wireUA
	}

	// Resolve the proxy policy before any worker starts. A caller-supplied client owns its
	// own policy, but a nil client must never reach the origin directly via http.DefaultClient
	// when ProxyURL or DisableSystemProxy is configured.
	if cfg.Mode == ModeHTTP && cfg.Client == nil {
		client, clientErr := newManagedScanHTTPClient(cfg)
		if clientErr != nil {
			return nil, PhaseIdle, clientErr
		}
		cfg.Client = client
		defer client.CloseIdleConnections()
	}
	// Install redirect policies once. The prepared clients share the caller's
	// pools when possible; the scan owns any new guarded transport it creates.
	var localProbeClient, publicProbeClient *http.Client
	if cfg.Mode == ModeHTTP {
		localProbeClient = probeClient(cfg.Client, true)
		if slices.ContainsFunc(streamURLs, func(u *url.URL) bool {
			return !source.IsRestrictedMediaHost(u.Hostname())
		}) {
			publicProbeClient = probeClient(cfg.Client, false)
			if !source.IsRestrictedDialGuarded(cfg.Client) && source.IsRestrictedDialGuarded(publicProbeClient) {
				defer publicProbeClient.CloseIdleConnections()
			}
		}
	}
	probeProxy := cfg.ProxyURL
	var probeBridge *scanProxyBridge
	if cfg.Mode == ModeEnhanced && strings.TrimSpace(cfg.ProxyURL) != "" {
		// Reject a proxy that FFprobe cannot honor before the shared bridge starts and
		// before PhaseRunning is reported. Otherwise every candidate would fail with a
		// per-probe configuration error that Run reports as an ordinary unreachable
		// result instead of failing the scan fast.
		if proxyErr := validateScanProxyForStreams(cfg.ProxyURL, streamURLs); proxyErr != nil {
			return nil, PhaseIdle, proxyErr
		}
		normalizedProxy, proxyErr := scanProxyURL(cfg.ProxyURL)
		if proxyErr != nil {
			return nil, PhaseIdle, &ConfigurationError{
				Reason: ConfigurationReasonInvalidProxy,
				Detail: fmt.Sprintf("invalid scan proxy: %v", proxyErr),
				Err:    proxyErr,
			}
		}
		// Go HTTP clients speak SOCKS5/HTTPS proxies natively, so they receive
		// the original normalized proxy. Only FFprobe, which understands just a
		// plain HTTP proxy environment, needs the loopback bridge — and only
		// when it connects directly. That bridge is created lazily on first use
		// so a scan whose probes all use the Go relay never starts one, and its
		// ephemeral URL is never inserted into the process-wide transport pool.
		probeProxy = normalizedProxy.String()
		probeBridge = newScanProxyBridge(probeProxy)
		defer probeBridge.Close()
	}
	progress.setPhase(PhaseRunning)

	var (
		workers sync.WaitGroup
		next    atomic.Int64
	)
	for range min(cfg.Concurrency, len(candidates)) {
		workers.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1) - 1)
				if i >= len(candidates) || ctx.Err() != nil {
					return
				}

				probeCtx, cancel := context.WithTimeoutCause(ctx, cfg.Timeout, errProbeTimeout)
				var meta ProbeMetadata
				var err error
				if cfg.Mode == ModeHTTP {
					probeOn := localProbeClient
					if !source.IsRestrictedMediaHost(streamURLs[i].Hostname()) {
						probeOn = publicProbeClient
					}
					meta, err = httpProbeWithClient(probeCtx, probeOn, candidates[i].URL, wireUA, cfg.Headers)
				} else {
					meta, err = probeMediaWithScanOptions(probeCtx, ffprobe, streamURLs[i], wireUA, cfg.Headers, scanProbeOptions{
						proxyURL:           probeProxy,
						proxyBridge:        probeBridge,
						disableSystemProxy: cfg.DisableSystemProxy,
						rtspOverTCP:        cfg.RTSPOverTCP,
						fast:               true,
					})
				}
				// A completed classification can return while the parent is being cancelled,
				// for example if cancellation arrives during response-body cleanup.
				parentErr := ctx.Err()
				aborted := parentErr != nil && context.Cause(probeCtx) != errProbeTimeout &&
					(errors.Is(err, parentErr) || errors.Is(err, context.Cause(ctx)))
				cancel()
				if aborted {
					return
				}
				result := Result{Candidate: candidates[i], Reachable: err == nil, Meta: meta, UserAgent: effectiveUA}
				if err != nil {
					result.Error = err.Error()
				}
				progress.record(result)
			}
		})
	}
	workers.Wait()
	// All workers have returned, so the collected slice can be sorted in place.
	results := progress.results
	if len(results) < cap(results) {
		// A canceled scan may have finished only a few of its candidates.
		_, results = progress.snapshot()
	}
	slices.SortFunc(results, func(a, b Result) int {
		return cmp.Compare(a.Candidate.Index, b.Candidate.Index)
	})
	phase := PhaseCompleted
	if ctx.Err() != nil {
		phase = PhaseCancelled
	}
	progress.setPhase(phase)
	return results, phase, nil
}

// newManagedScanHTTPClient builds the pooled client Run uses when the caller did not
// supply one. It enforces the configured proxy policy and keeps enough idle connections
// per host for the configured worker count.
func newManagedScanHTTPClient(cfg Config) (*http.Client, error) {
	transport, ok := http.DefaultTransport.(*http.Transport)
	var tr *http.Transport
	if ok && transport != nil {
		tr = transport.Clone()
	} else {
		tr = &http.Transport{}
	}
	tr.MaxIdleConnsPerHost = max(16, cfg.Concurrency)
	proxyURL, err := scanProxyURL(cfg.ProxyURL)
	if err != nil {
		return nil, &ConfigurationError{Reason: ConfigurationReasonInvalidProxy, Detail: err.Error(), Err: err}
	}
	switch {
	case proxyURL != nil:
		tr.Proxy = http.ProxyURL(proxyURL)
	case cfg.DisableSystemProxy:
		tr.Proxy = nil
	default:
		// Honour the same dynamic resolver as enhanced scans and source fetches:
		// http.ProxyFromEnvironment ignores ALL_PROXY, mixed-case NO_PROXY spellings,
		// and macOS/Windows OS-level proxy settings.
		tr.Proxy = source.SystemProxyDynamic
	}
	return &http.Client{Transport: tr}, nil
}

// scanProxyURL validates the configured proxy address, returning nil when none is set.
func scanProxyURL(rawProxyURL string) (*url.URL, error) {
	rawProxyURL = strings.TrimSpace(rawProxyURL)
	if rawProxyURL == "" {
		return nil, nil
	}
	proxyURL, err := source.ParseProxyURL("", rawProxyURL)
	if err != nil {
		return nil, fmt.Errorf("invalid scan proxy: %w", err)
	}
	return proxyURL, nil
}

// validateScanProxyForStreams rejects an enhanced-scan proxy configuration before any
// worker starts. The proxy address is validated first so a malformed value is always
// reported as such; then every candidate URL must be routable through an HTTP proxy,
// mirroring the per-probe check in probeMediaWithScanOptions.
func validateScanProxyForStreams(rawProxyURL string, streamURLs []*url.URL) *ConfigurationError {
	if _, err := scanProxyURL(rawProxyURL); err != nil {
		return &ConfigurationError{Reason: ConfigurationReasonInvalidProxy, Detail: err.Error(), Err: err}
	}
	for _, u := range streamURLs {
		// url.Parse lowercases the scheme, so this is the same check probe.go makes.
		if u.Scheme == "http" || u.Scheme == "https" {
			continue
		}
		return &ConfigurationError{
			Reason: ConfigurationReasonInvalidProxy,
			Detail: fmt.Sprintf("proxy routing is not supported for %s scan streams", u.Scheme),
		}
	}
	return nil
}

// scanProxyBridge lazily starts the single loopback HTTP bridge FFprobe needs
// for proxy schemes it cannot speak (SOCKS5 and HTTPS). Go HTTP upstream
// clients use the original normalized proxy directly and never touch it, so a
// scan whose probes all traverse the loopback relay neither starts a bridge
// nor inserts its ephemeral URL into the process-wide transport pool.
type scanProxyBridge struct {
	raw   string
	once  sync.Once
	mu    sync.Mutex
	local string
	stop  func()
	err   error
}

func newScanProxyBridge(raw string) *scanProxyBridge {
	return &scanProxyBridge{raw: raw}
}

// open returns the loopback proxy URL for direct FFprobe attempts, starting
// the shared bridge on first use.
func (b *scanProxyBridge) open() (string, error) {
	if b == nil {
		return "", nil
	}
	b.once.Do(func() {
		local, stop, err := startSharedScanProxyBridge(b.raw)
		b.mu.Lock()
		b.local, b.stop, b.err = local, stop, err
		b.mu.Unlock()
	})
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.local, b.err
}

// Close stops the bridge if it was ever started.
func (b *scanProxyBridge) Close() {
	if b == nil {
		return
	}
	b.mu.Lock()
	stop := b.stop
	b.stop = nil
	b.mu.Unlock()
	if stop != nil {
		stop()
	}
}

// startSharedScanProxyBridge starts the single loopback HTTP bridge that serves every
// FFprobe candidate of a scan. Plain HTTP proxies need no bridge and are returned as-is.
func startSharedScanProxyBridge(rawProxyURL string) (string, func(), error) {
	rawProxyURL = strings.TrimSpace(rawProxyURL)
	// Validate and normalize first: a bare "host:port" is a valid proxy, while a
	// malformed one must fail the whole scan before any worker starts.
	proxyURL, err := scanProxyURL(rawProxyURL)
	if err != nil {
		return "", nil, &ConfigurationError{
			Reason: ConfigurationReasonInvalidProxy,
			Detail: err.Error(),
			Err:    err,
		}
	}
	normalizedProxy := ""
	if proxyURL != nil {
		normalizedProxy = proxyURL.String()
	}
	env, cleanup, err := netx.SubprocessProxyEnv(os.Environ(), normalizedProxy)
	if err != nil {
		return "", nil, &ConfigurationError{
			Reason: ConfigurationReasonInvalidProxy,
			Detail: fmt.Sprintf("invalid scan proxy: %v", err),
			Err:    err,
		}
	}
	if cleanup == nil {
		cleanup = func() {}
	}
	localProxy := normalizedProxy
	for _, entry := range env {
		name, value, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(name, "http_proxy") && value != "" {
			localProxy = value
			break
		}
	}
	return localProxy, cleanup, nil
}

// MinHeightFilter selects results at or above the given height, in input order.
// A non-positive minimum includes results whose height is unknown.
func MinHeightFilter(results []Result, minHeight int) []Result {
	if minHeight <= 0 {
		return results
	}
	var filtered []Result
	for _, result := range results {
		if result.Meta.Height >= minHeight {
			filtered = append(filtered, result)
		}
	}
	return filtered
}

// ResultsToChannels converts reachable candidates to channels in input order.
func ResultsToChannels(results []Result, groupTitle string, minHeight int) []model.Channel {
	filtered := MinHeightFilter(results, minHeight)
	channels := make([]model.Channel, 0, len(filtered))
	for _, result := range filtered {
		if !result.Reachable {
			continue
		}
		channel := model.Channel{
			model.KeyName:       result.Candidate.Name,
			model.KeyURL:        result.Candidate.URL,
			model.KeyGroupTitle: groupTitle,
		}
		if result.Meta.Width > 0 {
			channel["width"] = strconv.Itoa(result.Meta.Width)
		}
		if result.Meta.Height > 0 {
			channel["height"] = strconv.Itoa(result.Meta.Height)
		}
		dpi := result.Meta.DPI
		if dpi == "" {
			dpi = FormatDPI(result.Meta.Width, result.Meta.Height)
		}
		if dpi != "" {
			channel["dpi"] = dpi
		}
		if ua := strings.TrimSpace(result.UserAgent); ua != "" {
			channel[model.KeyHTTPUserAgent] = ua
		}
		channels = append(channels, channel)
	}
	return channels
}

func effectiveScanUserAgent(userAgent string, headers map[string]string) (ua, header string) {
	ua = strings.TrimSpace(userAgent)
	// ApplyHeaders sorts raw header keys, so the last matching key wins.
	for k, v := range headers {
		if k > header && strings.EqualFold(strings.TrimSpace(k), "User-Agent") {
			header = k
			ua = strings.TrimSpace(v)
		}
	}
	return ua, header
}
