// Package rtl reports an element's effective reading direction, as MyGo
// resolves it for layout and its own controls: the element's own Direction,
// else the one it inherits from its ancestors, else the window's. It follows
// live direction changes, so widgets react to root.Direction overrides the
// way ui.SliderBase and the other bases do.
package rtl

import "github.com/egoist/mygo/ui"

// Track returns a signal reporting whether an element made here lays out
// right to left. Call it while making the widget's children, or right where
// the widget is made, so that the element it resolves from is the widget's
// own: a binding, draw or handler reading the signal sees the direction
// MyGo's own controls read through their node.
//
// ui.Current().Direction() resolves from the context's build parent, which is
// stale outside a build (bindings and draw callbacks run with it back at 0),
// so reading it there answers the window's direction alone. Track keeps the
// answer current from inside a Dynamic, which runs with the element's parent
// chain in place, and publishes it as a signal for code that runs later.
func Track() *ui.Signal[bool] {
	rtl := ui.NewSignal(false).OwnedWrite()
	ui.Dynamic(func() {
		rtl.Set(ui.Current().Direction() == ui.RightToLeft)
	})
	return rtl
}

// Of returns the direction rtl says.
func Of(rightToLeft bool) ui.Direction {
	if rightToLeft {
		return ui.RightToLeft
	}
	return ui.LeftToRight
}
