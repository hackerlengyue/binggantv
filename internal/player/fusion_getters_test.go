package player

import (
	"sync"
	"testing"
	"time"
)

func TestFusionSyncEngineDriftThreshold(t *testing.T) {
	f := NewFusionSyncEngine(nil, nil)
	if got, want := f.DriftThreshold(), 150*time.Millisecond; got != want {
		t.Fatalf("DriftThreshold() = %v, want %v", got, want)
	}
}

func TestFusionSyncEngineHolding(t *testing.T) {
	f := NewFusionSyncEngine(nil, nil)
	if f.Holding() {
		t.Fatal("Holding() = true on a fresh engine, want false")
	}

	f.mu.Lock()
	f.heldRole = RoleVideo
	f.holdEndsAt = time.Now().Add(fusionHoldDuration)
	f.mu.Unlock()
	if !f.Holding() {
		t.Fatal("Holding() = false while a side is held, want true")
	}

	f.mu.Lock()
	f.heldRole = ""
	f.holdEndsAt = time.Time{}
	f.mu.Unlock()
	if f.Holding() {
		t.Fatal("Holding() = true after the hold was released, want false")
	}
}

// TestFusionSyncEngineGettersAreConcurrencySafe exercises the accessors under
// the race detector while the tuning state is mutated, proving they read the
// same lock Step uses instead of touching the fields directly.
func TestFusionSyncEngineGettersAreConcurrencySafe(t *testing.T) {
	f := NewFusionSyncEngine(nil, nil)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			f.SetOffsetMs(i)
			f.SetBaseRate(1.0)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = f.DriftThreshold()
			_ = f.Holding()
			_ = f.EffectiveOffsetMs()
		}
	}()
	wg.Wait()
}
