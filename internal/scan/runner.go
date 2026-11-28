package scan

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"kankan/internal/model"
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

// Run probes candidates with a bounded worker pool and reports progress serially.
// Cancellation returns PhaseCancelled with the finished probes in candidate order.
// Configuration errors return PhaseIdle. Individual probe errors are in Result.
func Run(ctx context.Context, cfg Config, onProgress func(Progress)) ([]Result, Phase, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Concurrency < 1 || cfg.Concurrency > 99 {
		return nil, PhaseIdle, fmt.Errorf("scan concurrency must be between 1 and 99 (got %d)", cfg.Concurrency)
	}
	if cfg.Timeout < time.Second || cfg.Timeout > 99*time.Second {
		return nil, PhaseIdle, fmt.Errorf("scan timeout must be between 1s and 99s (got %s)", cfg.Timeout)
	}
	if cfg.Mode != ModeHTTP && cfg.Mode != ModeEnhanced {
		return nil, PhaseIdle, fmt.Errorf("unsupported scan mode %q", cfg.Mode)
	}
	candidates, err := ExpandTemplate(cfg.Template, cfg.MaxCandidates)
	if err != nil {
		return nil, PhaseIdle, err
	}
	progress := Progress{Phase: PhaseRunning, Total: len(candidates)}
	report := func(snapshot Progress) {
		if onProgress != nil {
			onProgress(snapshot)
		}
	}
	streamURLs := make([]*url.URL, len(candidates))
	for i, candidate := range candidates {
		if ctx.Err() != nil {
			progress.Phase = PhaseCancelled
			report(progress)
			return nil, PhaseCancelled, nil
		}
		streamURLs[i], err = validateStreamURL(candidate.URL, cfg.Mode)
		if err != nil {
			return nil, PhaseIdle, fmt.Errorf("scan candidate %d: %w", candidate.Index+1, err)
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
	effectiveUA := effectiveScanUserAgent(cfg.UserAgent, cfg.Headers)
	report(progress)

	results := make([]Result, 0, len(candidates))
	var (
		workers sync.WaitGroup
		mu      sync.Mutex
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
					meta, err = HTTPProbe(probeCtx, cfg.Client, candidates[i].URL, cfg.UserAgent, cfg.Headers)
				} else {
					meta, err = probeMediaWithProxyOpts(probeCtx, ffprobe, streamURLs[i], cfg.UserAgent, cfg.Headers, cfg.ProxyURL, cfg.DisableSystemProxy, cfg.RTSPOverTCP)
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

				mu.Lock()
				results = append(results, result)
				progress.Completed++
				if result.Reachable {
					progress.Found++
				}
				snapshot := progress
				snapshot.Latest = &result
				report(snapshot)
				mu.Unlock()
			}
		})
	}
	workers.Wait()
	slices.SortFunc(results, func(a, b Result) int {
		return cmp.Compare(a.Candidate.Index, b.Candidate.Index)
	})
	progress.Phase = PhaseCompleted
	if ctx.Err() != nil {
		progress.Phase = PhaseCancelled
	}
	report(progress)
	return results, progress.Phase, nil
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

func effectiveScanUserAgent(userAgent string, headers map[string]string) string {
	ua := strings.TrimSpace(userAgent)
	for k, v := range headers {
		if strings.EqualFold(strings.TrimSpace(k), "User-Agent") {
			if hv := strings.TrimSpace(v); hv != "" {
				ua = hv
			}
		}
	}
	return ua
}
