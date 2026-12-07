package nav

import (
	"fmt"
	"testing"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func pagerTester(t *testing.T, cur *ui.Signal[int], p PaginationProps) *ui.Tester {
	t.Helper()
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() { Pagination(cur, p) })
	}, 600, 100)
	tt.Frame()
	return tt
}

func clickRole(t *testing.T, tt *ui.Tester, r ui.AccessRole, name string) {
	t.Helper()
	info, ok := tt.AccessByRole(r, name)
	if !ok {
		t.Fatalf("no %v %q; texts %q", r, name, tt.Texts())
	}
	tt.ClickAt(ui.Point{X: info.Bounds.X + info.Bounds.W/2, Y: info.Bounds.Y + info.Bounds.H/2})
	tt.Frame()
}

func TestPaginationPagesAndEllipses(t *testing.T) {
	cur := ui.NewSignal(10)
	tt := pagerTester(t, cur, PaginationProps{Total: 500})
	for _, page := range []string{"1", "8", "9", "10", "11", "12", "50"} {
		if !tt.HasText(page) {
			t.Errorf("no page %s in %q", page, tt.Texts())
		}
	}
	if tt.HasText("7") || tt.HasText("13") {
		t.Errorf("pages beyond two either side show: %q", tt.Texts())
	}
	clickRole(t, tt, ui.RoleButton, "Next 5 pages")
	if cur.Peek() != 15 {
		t.Errorf("jump forward: %d, want 15", cur.Peek())
	}
	clickRole(t, tt, ui.RoleButton, "Previous page")
	if cur.Peek() != 14 {
		t.Errorf("previous: %d", cur.Peek())
	}
	if err := tt.Click("50"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if cur.Peek() != 50 {
		t.Errorf("clicking 50: %d", cur.Peek())
	}
	clickRole(t, tt, ui.RoleButton, "Next page")
	if cur.Peek() != 50 {
		t.Errorf("next on the last page moved to %d", cur.Peek())
	}
}

func TestPaginationTotalAndSmallCounts(t *testing.T) {
	cur := ui.NewSignal(2)
	tt := pagerTester(t, cur, PaginationProps{Total: 45, PageSize: 20, ShowTotal: func(total, from, to int) string {
		return fmt.Sprintf("%d-%d of %d", from, to, total)
	}})
	if !tt.HasText("21-40 of 45") {
		t.Errorf("texts %q, want the range", tt.Texts())
	}
	_, three := tt.AccessByRole(ui.RoleButton, "3")
	_, four := tt.AccessByRole(ui.RoleButton, "4")
	if !three || four {
		t.Errorf("45 items by 20: %q, want pages 1-3", tt.Texts())
	}
	one := ui.NewSignal(1)
	tt = pagerTester(t, one, PaginationProps{Total: 5, HideOnSinglePage: true})
	if _, ok := tt.AccessByRole(ui.RoleButton, "1"); ok {
		t.Error("a single page shows despite HideOnSinglePage")
	}
}

func TestPaginationKeepsFocusAcrossPageTurnsAndClampsSignal(t *testing.T) {
	low := ui.NewSignal(0)
	pagerTester(t, low, PaginationProps{Total: 50})
	if low.Peek() != 1 {
		t.Fatalf("low signal = %d, want clamped 1", low.Peek())
	}

	high := ui.NewSignal(100)
	pagerTester(t, high, PaginationProps{Total: 50})
	if high.Peek() != 5 {
		t.Fatalf("high signal = %d, want clamped 5", high.Peek())
	}

	cur := ui.NewSignal(2)
	tt := pagerTester(t, cur, PaginationProps{Total: 50})
	if err := tt.Focus("Next page"); err != nil {
		t.Fatal(err)
	}
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if cur.Peek() != 4 {
		t.Fatalf("cur = %d after two Enter presses on Next page, want 4", cur.Peek())
	}
}
