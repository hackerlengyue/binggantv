package subtitle

import (
	"strings"
	"sync"
	"time"
)

// DisplayMode selects how aggressively partial ASR captions are shown.
//
//   - realtime: emit every partial and final update immediately (legacy
//     behavior; captions follow the recognizer as closely as possible).
//   - smooth: recommended default. Throttle partial updates inside a short
//     jitter window and suppress duplicate/regressing partials, while always
//     emitting finalized chunks immediately. Only finals reach translation.
//   - stable: drop every non-final partial and emit only finalized chunks.
type DisplayMode string

const (
	// DisplayModeRealtime emits every update immediately ("实时模式").
	DisplayModeRealtime DisplayMode = "realtime"
	// DisplayModeSmooth throttles partials and emits finals immediately ("平滑模式").
	DisplayModeSmooth DisplayMode = "smooth"
	// DisplayModeStable emits only finalized chunks ("稳定模式").
	DisplayModeStable DisplayMode = "stable"

	// DefaultSmoothWindow is the jitter window used by smooth mode when the
	// caller does not provide one.
	DefaultSmoothWindow = 220 * time.Millisecond
)

// Label returns the user-facing Chinese label for a display mode.
func (m DisplayMode) Label() string {
	switch m {
	case DisplayModeRealtime:
		return "实时模式"
	case DisplayModeStable:
		return "稳定模式"
	default:
		return "平滑模式"
	}
}

// ParseDisplayMode accepts the English identifiers and the Chinese labels used
// by the settings UI. Empty or unknown values fall back to smooth mode.
func ParseDisplayMode(raw string) DisplayMode {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "realtime", "real-time", "实时", "实时模式":
		return DisplayModeRealtime
	case "stable", "稳定", "稳定模式":
		return DisplayModeStable
	case "smooth", "平滑", "平滑模式":
		return DisplayModeSmooth
	default:
		return DisplayModeSmooth
	}
}

func normalizeDisplayMode(mode DisplayMode) DisplayMode {
	switch mode {
	case DisplayModeRealtime, DisplayModeSmooth, DisplayModeStable:
		return mode
	}
	return ParseDisplayMode(string(mode))
}

func normalizeSmoothWindow(window time.Duration) time.Duration {
	if window <= 0 {
		return DefaultSmoothWindow
	}
	return window
}

// SubtitleStabilizer decides which caption updates reach the UI. It is safe
// for concurrent use; Process may be called from multiple goroutines.
type SubtitleStabilizer struct {
	mu        sync.Mutex
	mode      DisplayMode
	smoothFor time.Duration
	nowFn     func() time.Time

	lastEmit    time.Time
	lastPartial string
}

// NewSubtitleStabilizer creates a stabilizer. A zero or negative smoothWindow
// uses DefaultSmoothWindow. An empty mode is treated as smooth mode; sessions
// that must preserve legacy behavior leave LiveASRConfig.DisplayMode empty and
// never construct a stabilizer at all.
func NewSubtitleStabilizer(mode DisplayMode, smoothWindow time.Duration) *SubtitleStabilizer {
	return &SubtitleStabilizer{
		mode:      normalizeDisplayMode(mode),
		smoothFor: normalizeSmoothWindow(smoothWindow),
		nowFn:     time.Now,
	}
}

// SetMode changes the display mode and resets the smoothing window. The next
// partial update after switching is emitted immediately.
func (s *SubtitleStabilizer) SetMode(mode DisplayMode) {
	if s == nil {
		return
	}
	next := normalizeDisplayMode(mode)
	s.mu.Lock()
	defer s.mu.Unlock()
	if next == s.mode {
		return
	}
	s.mode = next
	s.resetLocked()
}

// Mode returns the current display mode.
func (s *SubtitleStabilizer) Mode() DisplayMode {
	if s == nil {
		return DisplayModeSmooth
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode
}

// SmoothWindow returns the configured partial-update jitter window.
func (s *SubtitleStabilizer) SmoothWindow() time.Duration {
	if s == nil {
		return DefaultSmoothWindow
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.smoothFor
}

// Reset clears smoothing state, for example when the audio stream restarts.
func (s *SubtitleStabilizer) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resetLocked()
}

func (s *SubtitleStabilizer) resetLocked() {
	s.lastEmit = time.Time{}
	s.lastPartial = ""
}

func (s *SubtitleStabilizer) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

// Process reports whether a caption line should be displayed. Empty lines are
// always dropped. In smooth mode, non-final updates are throttled to one per
// jitter window and duplicate or regressing partials are suppressed; finals
// are always emitted and reset the window so a new utterance is not delayed.
func (s *SubtitleStabilizer) Process(line LiveSubtitleLine) (LiveSubtitleLine, bool) {
	line.Original = strings.TrimSpace(line.Original)
	if line.Original == "" {
		return line, false
	}
	if s == nil {
		return line, true
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch s.mode {
	case DisplayModeRealtime:
		return line, true
	case DisplayModeStable:
		if !line.Final {
			return line, false
		}
		s.resetLocked()
		return line, true
	case DisplayModeSmooth:
		if line.Final {
			// Finals always flush immediately; the next utterance starts a
			// fresh jitter window.
			s.resetLocked()
			return line, true
		}
		if s.lastPartial != "" {
			if line.Original == s.lastPartial {
				return line, false
			}
			// A shorter strict prefix of what the viewer already sees is
			// recognizer rollback noise, not new content.
			if len(line.Original) < len(s.lastPartial) && strings.HasPrefix(s.lastPartial, line.Original) {
				return line, false
			}
		}
		now := s.now()
		if !s.lastEmit.IsZero() && now.Sub(s.lastEmit) < s.smoothFor {
			return line, false
		}
		s.lastEmit = now
		s.lastPartial = line.Original
		return line, true
	default:
		return line, true
	}
}
