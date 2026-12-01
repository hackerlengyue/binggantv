package appleplayer

import (
	"runtime"
	"testing"
	"time"

	"github.com/egoist/mygo"
)

// BenchmarkSnapshot includes the main-thread hop, Swift snapshot construction,
// and the same generated Go decoder used by OnUpdate.
func BenchmarkSnapshot(b *testing.B) {
	benchmarkSnapshot(b, false)
}

// BenchmarkSnapshotOnMain measures the bridge when the caller is already on
// the UI thread.
func BenchmarkSnapshotOnMain(b *testing.B) {
	benchmarkSnapshot(b, true)
}

func benchmarkSnapshot(b *testing.B, onMain bool) {
	if runtime.GOOS != "darwin" {
		b.Skip("the player is macOS-only")
	}
	for _, engine := range []string{"idle", "ksplayer", "avplayer"} {
		b.Run(engine, func(b *testing.B) {
			p, err := NewPlayer()
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = p.Close() })
			if engine != "idle" {
				err := p.Open(OpenRequest{
					URL: writeMP4Fixture(b), Engine: engine, HardwareDecode: true, AutoPlay: true, Muted: true,
				})
				if err != nil {
					b.Fatal(err)
				}
				waitFor(b, 8*time.Second, "playback with tracks", func() bool {
					snapshot := p.Snapshot()
					if snapshot.State == "failed" {
						b.Fatal(snapshot.Error)
					}
					return snapshot.ActiveEngine == engine && snapshot.PositionSec >= 0.2 &&
						len(snapshot.AudioTracks) > 0 && snapshot.Width > 0
				})
				// Keep the track list and position stable during measurement.
				p.Pause()
			}
			b.ReportAllocs()
			measure := func() {
				for b.Loop() {
					p.Snapshot()
				}
			}
			if onMain {
				mygo.RunOnMain(measure)
			} else {
				measure()
			}
		})
	}
}
