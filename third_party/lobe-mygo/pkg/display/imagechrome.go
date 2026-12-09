package display

import (
	"math"
	"strconv"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func viewerPill() ui.Element {
	e := ui.Row()
	e.Style(
		s.Padding(4),
		s.Radius(999),
		s.Align(s.Center),
		theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(tk.BgLayout.Alpha(0.6)) }),
	)
	return e
}

func chromeIconButton[S ui.SVGValue, L ui.StringValue](title L, svg S, fn func()) {
	b := ui.ButtonBase().Label(title)
	b.Style(
		s.Width(36),
		s.Height(36),
		s.Radius(999),
		s.Justify(s.Center),
		s.Align(s.Center),
		s.Cursor(s.CursorPointer),
		ui.Animate(listTransition),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.TextColor(tk.TextSecondary),
				s.Hover(s.Background(tk.FillTertiary), s.TextColor(tk.Text)),
			)
		}),
	)
	b.OnClick(fn)
	b.Children(func() { ui.Icon(svg).Style(s.FontSize(20)) })
}

// naturalRatio is what the picture shows at compared with its natural size there: 1 at 100%.
func (v *imageViewer) naturalRatio() float32 {
	fit := v.fitValue()
	if fit.W <= 0 {
		return 1
	}
	nw, _ := naturalSize(v.itemAtTracked(v.index.Get()).src, v.quarter.Get())
	if nw <= 0 {
		return 1
	}
	return nw / fit.W
}

func (v *imageViewer) actualSize() bool {
	return math.Abs(float64(v.scale.Get()-v.naturalRatio())) > 0.01
}

func (v *imageViewer) percent() int {
	ratio := v.naturalRatio()
	if ratio <= 0 {
		return 0
	}
	return int(math.Round(float64(v.scale.Get() / ratio * 100)))
}

// chromeControls builds the viewer's buttons over the backdrop: close, the pager, rotation, zoom
// and the download the image offered.
func (v *imageViewer) chromeControls() {
	closePill := viewerPill()
	closePill.Style(s.Position(s.Absolute), s.Top(16), s.Right(16))
	closePill.Children(func() {
		chromeIconButton(l10n.Bind("close"), lucide.X(), func() { v.close() })
	})
	ui.Show(func() bool { return v.itemCount() > 1 }, func() {
		counter := ui.Row()
		counter.Style(s.Position(s.Absolute), s.Top(16), s.Left(0), s.Right(0), s.Justify(s.Center))
		counter.IgnoreInput(true)
		counter.Children(func() {
			pill := viewerPill()
			pill.Style(s.Padding(4, 12))
			pill.Children(func() {
				ui.Text(func() string {
					return strconv.Itoa(v.index.Get()+1) + " / " + strconv.Itoa(v.itemCount())
				}).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
				)
			})
		})
		prev := ui.Column()
		prev.Style(s.Position(s.Absolute), s.Left(16), s.Top(0), s.Bottom(0), s.Justify(s.Center))
		prev.Children(func() {
			ui.Show(func() bool { return v.index.Get() > 0 }, func() {
				viewerPill().Children(func() {
					chromeIconButton(l10n.Bind("imagePrevious"), lucide.ChevronLeft(), func() {
						v.showIndex(v.index.Peek() - 1)
					})
				})
			})
		})
		next := ui.Column()
		next.Style(s.Position(s.Absolute), s.Right(16), s.Top(0), s.Bottom(0), s.Justify(s.Center))
		next.Children(func() {
			ui.Show(func() bool { return v.index.Get() < v.itemCount()-1 }, func() {
				viewerPill().Children(func() {
					chromeIconButton(l10n.Bind("imageNext"), lucide.ChevronRight(), func() {
						v.showIndex(v.index.Peek() + 1)
					})
				})
			})
		})
	})
	toolbar := ui.Row()
	toolbar.Style(s.Position(s.Absolute), s.Bottom(16), s.Left(0), s.Right(0), s.Justify(s.Center))
	toolbar.Children(func() {
		pill := viewerPill()
		pill.Style(s.Padding(4, 6))
		pill.Children(func() {
			chromeIconButton(l10n.Bind("imageRotateLeft"), lucide.RotateCcw(), func() { v.rotate(-1) })
			chromeIconButton(l10n.Bind("imageRotateRight"), lucide.RotateCw(), func() { v.rotate(1) })
			chromeIconButton(l10n.Bind("imageZoomOut"), lucide.ZoomOut(), func() {
				v.zoomTo(v.fitPeek(), v.scale.Peek()/zoomStep, v.viewport.Peek().W/2, v.viewport.Peek().H/2)
			})
			ui.Row().Style(s.Width(56), s.Height(36), s.Justify(s.Center), s.Align(s.Center)).Children(func() {
				ui.Text(func() string { return strconv.Itoa(v.percent()) + "%" }).Style(
					s.FontSize(12),
					s.FontFeatures("tnum"),
					theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
				)
			})
			chromeIconButton(l10n.Bind("imageZoomIn"), lucide.ZoomIn(), func() {
				v.zoomTo(v.fitPeek(), v.scale.Peek()*zoomStep, v.viewport.Peek().W/2, v.viewport.Peek().H/2)
			})
			ui.Show(func() bool { return v.naturalRatio() > 1.001 }, func() {
				c := ui.Current()
				chromeIconButton(func() string {
					if v.actualSize() {
						return l10n.TextOf(c, "imageActualSize")
					}
					return l10n.TextOf(c, "imageFitToScreen")
				}, func() *ui.SVG {
					if v.actualSize() {
						return lucide.Expand()
					}
					return lucide.Shrink()
				}, func() {
					if v.actualSize() {
						v.zoomTo(v.fitPeek(), v.naturalRatio(), v.viewport.Peek().W/2, v.viewport.Peek().H/2)
					} else {
						v.reset()
					}
				})
			})
			ui.Show(func() bool { return v.itemAtTracked(v.index.Get()).onDownload != nil }, func() {
				chromeIconButton(l10n.Bind("download"), lucide.Download(), func() {
					item := v.itemAt(v.index.Peek())
					if item.onDownload != nil {
						item.onDownload(item.src)
					}
				})
			})
		})
	})
}
