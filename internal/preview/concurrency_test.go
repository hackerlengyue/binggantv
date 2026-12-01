package preview

import (
	"testing"
	"time"
)

func TestUnlimitedPreviewConcurrencyCoversExplicitSettings(t *testing.T) {
	manager := NewManager("", "", -1, time.Second)
	t.Cleanup(manager.CancelAll)
	unlimited := manager.concurrency
	if unlimited < 17 {
		t.Fatalf("unlimited active limit = %d, below explicit 17", unlimited)
	}
	manager.Configure(17, time.Second)
	if manager.concurrency != 17 {
		t.Fatalf("explicit active limit = %d, want 17", manager.concurrency)
	}
	manager.Configure(1000, time.Second)
	if manager.concurrency > unlimited {
		t.Fatalf("explicit limit %d exceeds unlimited cap %d", manager.concurrency, unlimited)
	}
	manager.Configure(0, time.Second)
	if manager.concurrency != 0 {
		t.Fatal("zero did not disable captures")
	}
	manager.Configure(-1, time.Second)
	if manager.concurrency != unlimited {
		t.Fatalf("reconfigured unlimited active limit = %d, want %d", manager.concurrency, unlimited)
	}
}
