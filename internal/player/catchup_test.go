package player

import (
	"testing"
	"time"

	"binggantv/internal/model"
)

func TestLookBackAdvancePreservesPerProgramProgressID(t *testing.T) {
	base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	now := base.Add(3 * time.Hour)

	ch := model.Channel{
		model.KeyName:          "CCTV-1",
		model.KeyURL:           "https://example.test/live.m3u8",
		model.KeyCatchup:       "append",
		model.KeyCatchupSource: "?start=${start}&end=${end}",
	}

	progA := LookBackProgram{
		Title:      "News",
		Start:      base.Add(30 * time.Minute),
		End:        base.Add(60 * time.Minute),
		ProgressID: "catchup:programme:a",
	}
	progB := LookBackProgram{
		Title:      "News",
		Start:      base.Add(30 * time.Minute),
		End:        base.Add(75 * time.Minute),
		ProgressID: "catchup:programme:b",
	}
	progC := LookBackProgram{
		Title:      "Weather",
		Start:      base.Add(75 * time.Minute),
		End:        base.Add(90 * time.Minute),
		ProgressID: "catchup:programme:c",
	}

	session := &LookBackSession{
		ChannelKey:        ch.Key(),
		ProgramTitle:      "Lead-In",
		ProgramStart:      base,
		ProgramEnd:        base.Add(30 * time.Minute),
		ProgressID:        "catchup:programme:lead",
		FollowingPrograms: []LookBackProgram{progA, progB, progC},
	}

	next, switchedToLive, ok := session.AdvanceToNextProgram(ch, "", "", false, now)
	if !ok || switchedToLive || next == nil {
		t.Fatalf("AdvanceToNextProgram = (%v, %v, %v), want next session", next, switchedToLive, ok)
	}
	if next.ProgressID != progA.ProgressID {
		t.Fatalf("next.ProgressID = %q, want %q", next.ProgressID, progA.ProgressID)
	}
	if !next.ProgramEnd.Equal(progA.End) {
		t.Fatalf("next.ProgramEnd = %v, want %v", next.ProgramEnd, progA.End)
	}
	// Advancing again skips stale duplicate-start progB and reaches progC with its own ProgressID.
	third, switchedToLive, ok := next.AdvanceToNextProgram(ch, "", "", false, now)
	if !ok || switchedToLive || third == nil {
		t.Fatalf("second AdvanceToNextProgram = (%v, %v, %v), want third session", third, switchedToLive, ok)
	}
	if third.ProgressID != progC.ProgressID {
		t.Fatalf("third.ProgressID = %q, want %q", third.ProgressID, progC.ProgressID)
	}
}
