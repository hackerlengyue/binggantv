package overlay

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/motion"
)

// Placement is the side of its anchor an overlay shows on. Where there is no room there, it shows
// on the opposite side.
type Placement int

const (
	Top Placement = iota
	Bottom
	Left
	Right
)

// side is where a preset made for a panel below its anchor comes from and goes to, from p.
func (p Placement) side() motion.Side {
	switch p {
	case Bottom:
		return motion.Bottom
	case Left:
		return motion.Left
	case Right:
		return motion.Right
	}
	return motion.Top
}

// uiSide is p as ui.Placement takes it.
func (p Placement) uiSide() ui.Side {
	switch p {
	case Bottom:
		return ui.SideBottom
	case Left:
		return ui.SideLeft
	case Right:
		return ui.SideRight
	}
	return ui.SideTop
}

// place is p's side of the anchor, centered along it, gap DIPs away, as an attached panel takes it.
func (p Placement) place(gap float32) ui.Placement {
	return ui.Placement{Side: p.uiSide(), Align: s.Center, Offset: gap}
}
