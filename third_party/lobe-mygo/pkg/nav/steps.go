package nav

import (
	"strconv"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

type StepStatus int

const (
	StepAuto StepStatus = iota
	StepWait
	StepProcess
	StepFinish
	StepError
)

type StepItem struct {
	// Title and Description are what the step says.
	Title, Description string
	// Icon replaces the step's number or check.
	Icon *ui.SVG
	// Status overrides the status Current gives the step.
	Status StepStatus
}

type StepsProps struct {
	// Items are the steps, in order.
	Items []StepItem
	// Current is the index of the step in process: the ones before it are finished and the ones
	// after wait. Negative leaves every step without a status, in a neutral look.
	Current int
	// Vertical stacks the steps with the connector running down beside them.
	Vertical bool
	// Dot shows a small dot for each step instead of a numbered circle.
	Dot bool
}

const stepGuide StepStatus = -1

func stepStatus(i, current int, it StepItem) StepStatus {
	switch {
	case it.Status != StepAuto:
		return it.Status
	case current < 0:
		return stepGuide
	case i < current:
		return StepFinish
	case i == current:
		return StepProcess
	}
	return StepWait
}

// Steps shows the steps of a process, numbered circles linked by connectors that turn primary
// after the steps finished.
func Steps(p StepsProps) ui.Element {
	var root ui.Element
	if p.Vertical {
		root = ui.Column().Style(s.AlignSelf(s.Stretch))
	} else {
		root = ui.Row().Style(s.Gap(8), s.Align(s.Center), s.AlignSelf(s.Stretch))
	}
	root.Children(func() {
		for i, it := range p.Items {
			status := stepStatus(i, p.Current, it)
			last := i == len(p.Items)-1
			item := ui.Row().Key(i).Style(s.Gap(8), s.Align(s.Center), s.MinWidth(0))
			if p.Vertical {
				item.Style(s.Gap(12), s.Align(s.Start))
				if !last {
					item.Style(s.Padding(0, 0, 18, 0))
				}
			} else if !last {
				item.Style(s.Grow(1), s.Basis(0))
			}
			item.Children(func() {
				stepIndicator(i, it, status, p.Dot)
				if it.Title != "" || it.Description != "" {
					body := ui.Column().Style(s.Gap(2), s.MinWidth(0))
					if p.Vertical {
						body.Style(s.Grow(1))
					}
					body.Children(func() {
						if it.Title != "" {
							title := ui.Text(it.Title).Style(
								s.FontSize(14),
								s.LineHeight(22.0/14),
								theme.Style(func(tk *theme.Tokens) s.Attr {
									switch status {
									case StepError:
										return s.TextColor(tk.Error)
									case StepWait:
										return s.TextColor(tk.TextDescription)
									case StepProcess:
										return s.Of(s.TextColor(tk.Text), s.FontWeight(s.Medium))
									}
									return s.TextColor(tk.Text)
								}),
							)
							if !p.Vertical {
								title.Style(s.SingleLine(true))
							}
						}
						if it.Description != "" {
							ui.Text(it.Description).Style(
								s.FontSize(13),
								s.LineHeight(1.5),
								theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextSecondary) }),
							)
						}
					})
				}
				if !last {
					line := func(tk *theme.Tokens) s.Color {
						if status == StepFinish {
							return tk.Primary
						}
						return tk.BorderSecondary
					}
					conn := ui.Box().Style(theme.Style(func(tk *theme.Tokens) s.Attr {
						return s.Background(line(tk))
					}))
					switch {
					case p.Vertical && p.Dot:
						conn.Style(s.Position(s.Absolute), s.Top(20), s.Bottom(4), s.InsetStart(3), s.Width(1))
					case p.Vertical:
						conn.Style(s.Position(s.Absolute), s.Top(26), s.Bottom(4), s.InsetStart(11), s.Width(1))
					default:
						conn.Style(s.Height(1), s.Grow(1), s.MinWidth(16))
					}
				}
			})
		}
	})
	return root
}

func stepIndicator(key int, it StepItem, status StepStatus, dot bool) {
	if dot {
		bg := func(tk *theme.Tokens) s.Color {
			if status == StepProcess || status == StepFinish {
				return tk.Primary
			}
			return tk.TextQuaternary
		}
		ui.Box().Key(key).Style(
			s.Width(7), s.Height(7), s.Radius(3.5), s.NoShrink(true), s.Margin(8, 0, 0, 0),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.Background(bg(tk)) }),
		)
		return
	}
	ind := ui.Row().Key(key).Style(
		s.Width(22), s.Height(22), s.Radius(11), s.NoShrink(true),
		s.Justify(s.Center), s.Align(s.Center),
		s.FontSize(12), s.FontWeight(s.Medium),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			border, fg := tk.Border, tk.TextDescription
			attrs := []s.Attr{}
			switch status {
			case StepError:
				border, fg = tk.Error, tk.Error
			case StepFinish:
				border, fg = tk.Primary, tk.Primary
			case StepProcess:
				border, fg = tk.Primary, tk.PrimaryForeground
				attrs = append(attrs, s.Background(tk.Primary))
			case stepGuide:
				fg = tk.TextSecondary
			}
			return s.Of(append(attrs,
				s.BorderWidth(1),
				s.BorderColor(border),
				s.TextColor(fg),
			)...)
		}),
	)
	ind.Children(func() {
		switch {
		case it.Icon != nil:
			ui.Icon(it.Icon).Style(s.FontSize(12))
		case status == StepFinish:
			ui.Icon(lucide.Check()).Style(s.FontSize(12))
		default:
			ui.Text(strconv.Itoa(key + 1)).Style(s.FontFeatures("tnum"))
		}
	})
}
