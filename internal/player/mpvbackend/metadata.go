package mpvbackend

import (
	"time"

	"binggantv/internal/player"
)

const (
	staticMetadata = 1 << iota
	trackMetadata
	allMetadata = staticMetadata | trackMetadata
)

// metadataCache is owned by the event/poll goroutine. Dynamic counters are
// added to a copy of the snapshot each tick.
type metadataCache struct {
	hasLoad           bool
	loadSeq           uint64
	fallbackAt        time.Time
	dirty, unobserved uint64
	snapshot          player.BackendSnapshot
}

func (c *metadataCache) read(loadSeq uint64, now time.Time, static func() player.BackendSnapshot, tracks func() (string, bool)) player.BackendSnapshot {
	if !c.hasLoad || c.loadSeq != loadSeq {
		c.hasLoad = true
		c.loadSeq = loadSeq
		c.dirty = allMetadata
		c.fallbackAt = time.Time{}
	}
	fallbackDue := c.unobserved != 0 && !now.Before(c.fallbackAt)
	if fallbackDue {
		c.dirty |= c.unobserved
	}
	// Startup reads can be empty while the decoder is still opening. Keep
	// probing static fields without forcing an extra track-list parse.
	retryStatic := c.unobserved&staticMetadata != 0 && !hasStaticMediaMetadata(c.snapshot)
	if retryStatic {
		c.dirty |= staticMetadata
	}
	if c.dirty&staticMetadata != 0 {
		snap := static()
		snap.AudioTracks, snap.SubtitleTracks = c.snapshot.AudioTracks, c.snapshot.SubtitleTracks
		c.snapshot = snap
	}
	if c.dirty&trackMetadata != 0 {
		raw, _ := tracks()
		c.snapshot.AudioTracks, c.snapshot.SubtitleTracks = parseTrackList(raw)
	}
	if fallbackDue || (retryStatic && hasStaticMediaMetadata(c.snapshot)) {
		c.fallbackAt = now.Add(5 * time.Second)
	}
	c.dirty = 0
	return c.snapshot
}

func hasStaticMediaMetadata(snap player.BackendSnapshot) bool {
	return snap.Width != 0 || snap.AudioCodec != "" || snap.AudioSampleRate != 0
}
