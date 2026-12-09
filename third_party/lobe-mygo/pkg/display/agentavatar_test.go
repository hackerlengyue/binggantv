package display

import (
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func TestAgentTraitsMatchLobe(t *testing.T) {
	cases := []struct {
		seed  string
		shape AgentShape
		color AgentColor
		tilt  float32
		phase time.Duration
	}{
		{"", AgentHex, AgentOrange, 2, -617 * time.Millisecond},
		{"LobeChat", AgentCapsule, AgentGray, -2, -2027 * time.Millisecond},
		{"agent-1", AgentStar, AgentPurple, -1, -843 * time.Millisecond},
		{"Claude", AgentCat, AgentGeekblue, 1, -966 * time.Millisecond},
		{"设计助手", AgentBowl, AgentGeekblue, -3, -2899 * time.Millisecond},
	}
	for _, k := range cases {
		got := agentTraits(k.seed)
		if got.shape != k.shape || got.color != k.color || got.tilt != k.tilt || got.phase != k.phase {
			t.Errorf("agentTraits(%q) = %+v, want shape %d color %d tilt %v phase %v", k.seed, got, k.shape, k.color, k.tilt, k.phase)
		}
	}
}

func TestAgentShapesHoldTheirEyes(t *testing.T) {
	for shape := AgentFace; shape <= AgentCat; shape++ {
		g := agentGeometry(shape)
		if g.body == nil {
			t.Fatalf("shape %d has no body", shape)
		}
		for _, x := range []float32{50 - g.eyeGap/2, 50, 50 + g.eyeGap/2} {
			if !g.body.Contains(x, g.eyeY) {
				t.Errorf("shape %d: body leaves out %v,%v", shape, x, g.eyeY)
			}
		}
		for _, p := range [][2]float32{{2, 2}, {98, 98}, {2, 98}} {
			if g.body.Contains(p[0], p[1]) {
				t.Errorf("shape %d reaches the corner %v", shape, p)
			}
		}
	}
}

func agentTester(t *testing.T, p AgentAvatarProps) *ui.Tester {
	t.Helper()
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20), s.Align(s.Start)).Children(func() {
			AgentAvatar(p).Label("agent")
		})
	}, 300, 200)
}

var (
	scleraColor = s.Hex("#fff8f6")
	pupilColor  = s.Hex("#080808")
)

func agentAt(t *testing.T, tt *ui.Tester, x, y float32) s.Color {
	t.Helper()
	info, ok := tt.AccessNamed("agent")
	if !ok {
		t.Fatal("no agent avatar")
	}
	b := info.Bounds
	return testkit.PixelAt(tt, 300, b.X+x*b.W/100, b.Y+y*b.H/100)
}

func TestAgentAvatarPaintsBodyAndEyes(t *testing.T) {
	tk := theme.Light()
	tt := agentTester(t, AgentAvatarProps{Size: 100, Shape: AgentFace, Color: AgentPurple, NoTilt: true})
	if info, _ := tt.AccessNamed("agent"); info.Bounds.W != 100 || info.Bounds.H != 100 {
		t.Fatalf("bounds %+v", info.Bounds)
	}
	if got := agentAt(t, tt, 50, 80); !testkit.Near(got, tk.Purple8) {
		t.Errorf("body %+v, want purple8 %+v", got, tk.Purple8)
	}
	if got := agentAt(t, tt, 33, 30); !testkit.Near(got, scleraColor) {
		t.Errorf("eye white %+v", got)
	}
	if got := agentAt(t, tt, 33, 44); !testkit.Near(got, pupilColor) {
		t.Errorf("pupil %+v", got)
	}
	if got := agentAt(t, tt, 2, 2); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("corner %+v, want the page", got)
	}
}

func TestAgentAvatarDefaultSizeAndCustomColor(t *testing.T) {
	custom := s.RGB(20, 160, 120)
	tt := agentTester(t, AgentAvatarProps{Shape: AgentFace, CustomColor: custom, NoTilt: true})
	if info, _ := tt.AccessNamed("agent"); info.Bounds.W != 40 {
		t.Errorf("width %v, want 40", info.Bounds.W)
	}
	if got := agentAt(t, tt, 50, 80); !testkit.Near(got, custom) {
		t.Errorf("body %+v, want the custom color", got)
	}
}

func TestAgentAvatarStates(t *testing.T) {
	tk := theme.Light()
	base := AgentAvatarProps{Size: 100, Shape: AgentFace, Color: AgentPurple, NoTilt: true}

	done := base
	done.State = AgentDone
	tt := agentTester(t, done)
	if got := agentAt(t, tt, 33, 44); testkit.Near(got, pupilColor) {
		t.Error("a done agent still shows its pupils")
	}

	blocked := base
	blocked.State = AgentBlocked
	tt = agentTester(t, blocked)
	if got := agentAt(t, tt, 85.5, 9); !testkit.Near(got, tk.Error) {
		t.Errorf("badge %+v, want the error color", got)
	}

	thinking := base
	thinking.State = AgentThinking
	tt = agentTester(t, thinking)
	if got := agentAt(t, tt, 70, 10); testkit.Near(got, tk.BgLayout) {
		t.Error("no thought bubble")
	}
	tt = agentTester(t, base)
	if got := agentAt(t, tt, 70, 10); !testkit.Near(got, tk.BgLayout) {
		t.Errorf("an idle agent shows %+v where thinking shows a bubble", got)
	}
}

func frameOf(tt *ui.Tester) []byte {
	img := tt.Image()
	return append([]byte(nil), img.Pix...)
}

func differs(a, b []byte) bool {
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i] != b[i] {
			return true
		}
	}
	return false
}

func TestAgentAvatarTilt(t *testing.T) {
	upright := frameOf(agentTester(t, AgentAvatarProps{Size: 100, Seed: "LobeChat", NoTilt: true}))
	tilted := frameOf(agentTester(t, AgentAvatarProps{Size: 100, Seed: "LobeChat"}))
	if !differs(upright, tilted) {
		t.Error("a seeded tilt of -2° draws the same as none")
	}
}

func TestAgentAvatarAnimates(t *testing.T) {
	still := agentTester(t, AgentAvatarProps{Size: 100, Shape: AgentFace, Color: AgentPurple, NoTilt: true, State: AgentWorking})
	first := frameOf(still)
	still.Advance(375 * time.Millisecond)
	still.Frame()
	if differs(first, frameOf(still)) {
		t.Error("a still agent moved")
	}
	moving := agentTester(t, AgentAvatarProps{Size: 100, Shape: AgentFace, Color: AgentPurple, NoTilt: true, State: AgentWorking, Animated: true})
	start := frameOf(moving)
	moved := false
	for range 6 {
		moving.Advance(120 * time.Millisecond)
		moving.Frame()
		if differs(start, frameOf(moving)) {
			moved = true
			break
		}
	}
	if !moved {
		t.Error("an animated working agent does not bob")
	}
}

func TestAgentAvatarNamesItself(t *testing.T) {
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		AgentAvatar(AgentAvatarProps{Name: "Research agent"})
	}, 200, 200)
	if _, ok := tt.AccessByRole(ui.RoleImage, "Research agent"); !ok {
		t.Error("no image named Research agent")
	}
}

func TestAgentAvatarBlockedShakes(t *testing.T) {
	tt := agentTester(t, AgentAvatarProps{Size: 100, Shape: AgentFace, Color: AgentPurple, NoTilt: true, State: AgentBlocked, Animated: true})
	seen := map[s.Color]bool{}
	for range 40 {
		tt.Advance(40 * time.Millisecond)
		tt.Frame()
		seen[agentAt(t, tt, 6.6, 45)] = true
	}
	if len(seen) < 2 {
		t.Error("the body's edge never moves while blocked")
	}
}

func TestAgentAvatarNameSeeds(t *testing.T) {
	render := func(p AgentAvatarProps) []byte {
		p.Size = 100
		return frameOf(agentTester(t, p))
	}
	byName := render(AgentAvatarProps{Name: "LobeChat"})
	if differs(byName, render(AgentAvatarProps{Name: "LobeChat", Seed: "LobeChat"})) {
		t.Error("a name seeds differently from the same seed")
	}
	if !differs(byName, render(AgentAvatarProps{Name: "Claude"})) {
		t.Error("two names draw the same agent")
	}
}

func TestAgentAvatarBlockedPupilsShrink(t *testing.T) {
	base := AgentAvatarProps{Size: 100, Shape: AgentFace, Color: AgentPurple, NoTilt: true, State: AgentBlocked}
	tt := agentTester(t, base)
	if got := agentAt(t, tt, 33, 50); !testkit.Near(got, scleraColor) {
		t.Errorf("blocked pupil reaches %+v at 8 units from its center, want the eye white", got)
	}
	base.State = AgentWaiting
	tt = agentTester(t, base)
	if got := agentAt(t, tt, 33, 50); !testkit.Near(got, pupilColor) {
		t.Errorf("waiting pupil %+v at 8 units below center, want the pupil", got)
	}
}

func TestAgentAvatarSmallPupils(t *testing.T) {
	share := func(size float32) float32 {
		tt := agentTester(t, AgentAvatarProps{Size: size, Shape: AgentFace, Color: AgentPurple, NoTilt: true, State: AgentIdle})
		info, _ := tt.AccessNamed("agent")
		b := info.Bounds
		// Render the last frame once: PixelAt re-rasterizes the whole display
		// list on every call, which made this quarter-DIP scan time out under
		// -race.
		img := tt.Image()
		scale := float32(img.Bounds().Dx()) / float32(300)
		dark := 0
		for y := b.Y; y < b.Y+b.H; y += 0.25 {
			for x := b.X; x < b.X+b.W/2; x += 0.25 {
				px := img.RGBAAt(int(x*scale), int(y*scale))
				if testkit.Near(s.RGB(px.R, px.G, px.B), pupilColor) {
					dark++
				}
			}
		}
		return float32(dark) / (size * size)
	}
	if small, normal := share(24), share(25); small > normal*0.85 {
		t.Errorf("pupil share %v at 24 DIPs, %v at 25: want smaller pupils at sidebar sizes", small, normal)
	}
}

func TestAgentAvatarAsksForFramesOnlyWhenAnimated(t *testing.T) {
	still := agentTester(t, AgentAvatarProps{Shape: AgentFace, State: AgentWorking})
	still.Advance(time.Second)
	still.Frame()
	if still.FrameRequested() {
		t.Error("a still agent asks for frames")
	}
	moving := agentTester(t, AgentAvatarProps{Shape: AgentFace, State: AgentWorking, Animated: true})
	moving.Advance(16 * time.Millisecond)
	moving.Frame()
	if !moving.FrameRequested() {
		t.Error("an animated agent asks for no next frame")
	}
}

func TestAgentAvatarScopedTokensSurviveInactiveWindow(t *testing.T) {
	winCfg := theme.NewConfig(*theme.Light(), *theme.Dark())
	customPurple := s.RGB(20, 175, 95)
	scoped := ui.NewSignal(true)
	derived := theme.DeriveTheme(winCfg.Theme(false), func(th *ui.Theme, tk *theme.Tokens) {
		tk.Purple8 = customPurple
		th.Accent = customPurple
	})
	tt := testkit.NewTester(t, func() {
		winCfg.Apply()
		theme.Scope(func() *ui.Theme {
			if scoped.Get() {
				return derived
			}
			return winCfg.Theme(false)
		}).Children(func() {
			ui.Column().Style(s.Padding(20)).Children(func() {
				AgentAvatar(AgentAvatarProps{Size: 100, Shape: AgentFace, Color: AgentPurple, NoTilt: true, Name: "agent"})
			})
		})
	}, 300, 300)
	if got := agentAt(t, tt, 50, 18); !testkit.Near(got, customPurple) {
		t.Fatalf("scoped agent body = %+v, want %+v", got, customPurple)
	}
	tt.SetWindowActive(false)
	tt.Frame()
	if got := agentAt(t, tt, 50, 18); !testkit.Near(got, customPurple) {
		t.Errorf("inactive scoped agent body = %+v, want %+v", got, customPurple)
	}
	scoped.Set(false)
	tt.Frame()
	if got := agentAt(t, tt, 50, 18); !testkit.Near(got, theme.Light().Purple8) {
		t.Errorf("unscoped agent body = %+v, want Light Purple8 %+v", got, theme.Light().Purple8)
	}
}
