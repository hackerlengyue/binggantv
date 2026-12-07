package choice

import (
	"math"
	"testing"

	s "github.com/egoist/mygo/style"
)

func TestHSVRoundTrips(t *testing.T) {
	for _, c := range []s.Color{s.RGB(255, 0, 0), s.RGB(22, 119, 255), s.RGB(250, 219, 20), s.RGB(0, 0, 0), s.RGB(255, 255, 255), s.RGBA(114, 46, 209, 0.5)} {
		if got := toHSV(c).color(); got != c {
			t.Errorf("%+v → %+v → %+v", c, toHSV(c), got)
		}
	}
	h := toHSV(s.RGB(0, 255, 0))
	if math.Abs(float64(h.h-120)) > 0.5 || h.s != 1 || h.v != 1 {
		t.Errorf("green %+v, want h 120 s 1 v 1", h)
	}
}

func TestHexParseAndFormat(t *testing.T) {
	for _, c := range []struct {
		in   string
		want s.Color
	}{
		{"#1677ff", s.RGB(22, 119, 255)}, {"1677FF", s.RGB(22, 119, 255)}, {"#f00", s.RGB(255, 0, 0)},
		{"#1677ff80", s.RGBA(22, 119, 255, 128.0/255)},
	} {
		if got, ok := parseHex(c.in); !ok || got != c.want {
			t.Errorf("parseHex(%q) = %+v %v, want %+v", c.in, got, ok, c.want)
		}
	}
	for _, bad := range []string{"", "#12", "#gggggg", "#12345"} {
		if _, ok := parseHex(bad); ok {
			t.Errorf("parseHex(%q) accepted", bad)
		}
	}
	if got := formatHex(s.RGB(22, 119, 255)); got != "#1677FF" {
		t.Errorf("formatHex %q", got)
	}
}
