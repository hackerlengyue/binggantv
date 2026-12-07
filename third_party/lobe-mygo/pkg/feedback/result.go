package feedback

import (
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type ResultStatus int

const (
	ResultInfo ResultStatus = iota
	ResultSuccess
	ResultWarning
	ResultError
)

type ResultProps struct {
	// Status picks the icon and its color.
	Status ResultStatus
	// Title and SubTitle say what happened.
	Title, SubTitle string
	// TitleText and SubTitleText, when not nil, supply the texts instead, following what they
	// read.
	TitleText, SubTitleText func() string
	// Icon replaces the status's icon, without its circle.
	Icon *ui.SVG
	// Extra builds the actions below, as buttons.
	Extra func()
}

// Result shows the outcome of an operation: an icon in a tinted circle, a title, a subtitle and
// actions, centered.
func Result(p ResultProps) ui.Element {
	root := ui.Column()
	root.Style(s.Gap(6), s.Padding(16, 8), s.Align(s.Center), s.Width(s.Fill))
	root.Children(func() {
		if p.Icon != nil {
			ui.Icon(p.Icon).Style(
				s.FontSize(72),
				s.Margin(0, 0, 12, 0),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					_, fg, _ := resultTone(tk, p.Status)
					return s.TextColor(fg)
				}),
			)
		} else {
			ui.Row().Style(
				s.Width(72),
				s.Height(72),
				s.Radius(36),
				s.Align(s.Center),
				s.Justify(s.Center),
				s.Margin(0, 0, 12, 0),
				s.NoShrink(true),
				theme.Style(func(tk *theme.Tokens) s.Attr {
					_, fg, bg := resultTone(tk, p.Status)
					return s.Of(s.Background(bg), s.TextColor(fg))
				}),
			).Children(func() {
				ui.Icon(resultGlyph(p.Status)).Style(s.FontSize(36))
			})
		}
		ui.Show(func() bool { return resultTitle(p) != "" }, func() {
			ui.Text(func() string { return resultTitle(p) }).Style(
				s.FontSize(20),
				s.FontWeight(s.Semibold),
				s.TextAlign(s.Center),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
			)
		})
		ui.Show(func() bool { return resultSubTitle(p) != "" }, func() {
			ui.Text(func() string { return resultSubTitle(p) }).Style(
				s.FontSize(13),
				s.TextAlign(s.Center),
				s.MaxWidth(13*0.55*36),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
			)
		})
		if p.Extra != nil {
			ui.Row().Style(
				s.Gap(8),
				s.Wrap(true),
				s.Justify(s.Center),
				s.Align(s.Center),
				s.Margin(10, 0, 0, 0),
			).Children(p.Extra)
		}
	})
	return root
}

func resultTitle(p ResultProps) string {
	if p.TitleText != nil {
		return p.TitleText()
	}
	return p.Title
}

func resultSubTitle(p ResultProps) string {
	if p.SubTitleText != nil {
		return p.SubTitleText()
	}
	return p.SubTitle
}

// resultTone returns the status's icon, its color and the tint of its circle.
func resultTone(tk *theme.Tokens, st ResultStatus) (*ui.SVG, s.Color, s.Color) {
	switch st {
	case ResultSuccess:
		return lucide.Check(), tk.Success, tk.Success.Alpha(0.12)
	case ResultWarning:
		return lucide.TriangleAlert(), tk.Warning, tk.Warning.Alpha(0.12)
	case ResultError:
		return lucide.X(), tk.Error, tk.Error.Alpha(0.12)
	}
	return lucide.Info(), tk.TextSecondary, tk.FillTertiary
}

func resultGlyph(st ResultStatus) *ui.SVG {
	glyph, _, _ := resultTone(theme.Light(), st)
	return glyph
}
