package field

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/testkit"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

func tempFiles(t *testing.T, names ...string) []string {
	t.Helper()
	dir := t.TempDir()
	paths := make([]string, len(names))
	for i, n := range names {
		p := filepath.Join(dir, n)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("data of "+n), 0o644); err != nil {
			t.Fatal(err)
		}
		paths[i] = p
	}
	return paths
}

func uploadTester(t *testing.T, p UploadProps, content func()) *ui.Tester {
	return testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Upload(p, content).Label("upload").Style(s.Width(300))
		})
	}, 400, 300)
}

func names(files []File) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Name
	}
	return out
}

func dropCenter(tt *ui.Tester, t *testing.T, paths ...string) bool {
	t.Helper()
	b, ok := tt.Find("upload")
	if !ok {
		t.Fatal("no upload")
	}
	return tt.DropFiles(b.Center(), paths...)
}

func TestUploadDraggerDropFiltersByAccept(t *testing.T) {
	paths := tempFiles(t, "a.png", "b.txt", "c.JPG")
	var got []File
	tt := uploadTester(t, UploadProps{Dragger: true, Multiple: true, Accept: "image/*", OnFiles: func(f []File) { got = f }}, nil)
	if !dropCenter(tt, t, paths...) {
		t.Fatal("dragger did not take the drop")
	}
	tt.Frame()
	if want := []string{"a.png", "c.JPG"}; !slices.Equal(names(got), want) {
		t.Fatalf("files %v, want %v", names(got), want)
	}
	if got[0].Path != paths[0] || got[0].Type != "image/png" || got[0].Size != int64(len("data of a.png")) {
		t.Errorf("file %+v", got[0])
	}
	data, err := got[0].ReadAll()
	if err != nil || string(data) != "data of a.png" {
		t.Errorf("ReadAll %q, %v", data, err)
	}
}

func TestUploadAcceptExtensionsAndExactTypes(t *testing.T) {
	cases := []struct {
		accept, name string
		ok           bool
	}{
		{".PDF, .md", "notes.md", true},
		{".pdf,.md", "a.pdf.txt", false},
		{"application/pdf", "doc.pdf", true},
		{"application/pdf", "doc.png", false},
		{"", "anything.bin", true},
		{" , ", "anything.bin", true},
	}
	for _, k := range cases {
		f := File{Name: k.name, Type: mimeOf(k.name)}
		if got := matchesAccept(f, k.accept); got != k.ok {
			t.Errorf("matchesAccept(%q, %q) = %v, want %v", k.name, k.accept, got, k.ok)
		}
	}
}

func TestUploadSingleTakesTheFirstFile(t *testing.T) {
	paths := tempFiles(t, "a.png", "b.png")
	var got []File
	tt := uploadTester(t, UploadProps{Dragger: true, OnFiles: func(f []File) { got = f }}, nil)
	dropCenter(tt, t, paths...)
	tt.Frame()
	if want := []string{"a.png"}; !slices.Equal(names(got), want) {
		t.Fatalf("files %v, want %v", names(got), want)
	}
}

func TestUploadBeforeUploadThenMaxCount(t *testing.T) {
	paths := tempFiles(t, "a.png", "skip.png", "b.png", "c.png")
	var got []File
	var seen []string
	tt := uploadTester(t, UploadProps{Dragger: true, Multiple: true, MaxCount: 2,
		BeforeUpload: func(f File) bool { seen = append(seen, f.Name); return f.Name != "skip.png" },
		OnFiles:      func(f []File) { got = f }}, nil)
	dropCenter(tt, t, paths...)
	tt.Frame()
	if want := []string{"a.png", "b.png"}; !slices.Equal(names(got), want) {
		t.Fatalf("files %v, want %v", names(got), want)
	}
	if len(seen) != 4 {
		t.Errorf("BeforeUpload saw %v, want every file", seen)
	}
}

func TestUploadNothingAcceptedCallsNothing(t *testing.T) {
	paths := tempFiles(t, "b.txt")
	called := false
	tt := uploadTester(t, UploadProps{Dragger: true, Accept: "image/*", OnFiles: func([]File) { called = true }}, nil)
	dropCenter(tt, t, paths...)
	tt.Frame()
	if called {
		t.Error("OnFiles called with no accepted file")
	}
}

func TestUploadDroppedFolderGivesItsFiles(t *testing.T) {
	paths := tempFiles(t, "pics/a.png", "pics/sub/b.png", "pics/.DS_Store", "pics/.git/x.png")
	var got []File
	tt := uploadTester(t, UploadProps{Dragger: true, Multiple: true, Directory: true, OnFiles: func(f []File) { got = f }}, nil)
	dropCenter(tt, t, filepath.Dir(paths[0]))
	if !settleUntil(tt, func() bool { return got != nil }) {
		t.Fatal("the folder's files never arrived")
	}
	if want := []string{"a.png", "b.png"}; !slices.Equal(names(got), want) {
		t.Fatalf("files %v, want %v", names(got), want)
	}
}

func TestUploadFolderIgnoredWithoutDirectory(t *testing.T) {
	paths := tempFiles(t, "pics/a.png")
	var got []File
	tt := uploadTester(t, UploadProps{Dragger: true, Multiple: true, OnFiles: func(f []File) { got = f }}, nil)
	dropCenter(tt, t, filepath.Dir(paths[0]))
	if settleUntil(tt, func() bool { return got != nil }) {
		t.Errorf("a folder dropped on an Upload without Directory was taken: %v", names(got))
	}
}

func TestUploadMixedDropLeavesTheFolderOutWithoutDirectory(t *testing.T) {
	paths := tempFiles(t, "a.png", "pics/b.png")
	var got []File
	tt := uploadTester(t, UploadProps{Dragger: true, Multiple: true, OnFiles: func(f []File) { got = f }}, nil)
	dropCenter(tt, t, paths[0], filepath.Dir(paths[1]))
	tt.Frame()
	if want := []string{"a.png"}; !slices.Equal(names(got), want) {
		t.Fatalf("files %v, want %v", names(got), want)
	}
}

func TestUploadTriggerTakesNoDrop(t *testing.T) {
	paths := tempFiles(t, "a.png")
	tt := uploadTester(t, UploadProps{OnFiles: func([]File) {}}, func() { ui.Text("Choose") })
	if dropCenter(tt, t, paths...) {
		t.Error("a plain trigger took a drop")
	}
}

type fakePicker struct {
	mu    sync.Mutex
	opts  []PickOptions
	files []File
}

func (p *fakePicker) pick(o PickOptions) ([]File, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opts = append(p.opts, o)
	return p.files, nil
}

func (p *fakePicker) calls() []PickOptions {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.opts)
}

func settleUntil(tt *ui.Tester, done func() bool) bool {
	for range 200 {
		tt.Frame()
		if done() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return false
}

func clickCenter(tt *ui.Tester, t *testing.T) {
	t.Helper()
	b, ok := tt.Find("upload")
	if !ok {
		t.Fatal("no upload")
	}
	tt.ClickAt(b.Center())
}

func TestUploadClickPicksFiles(t *testing.T) {
	fp := &fakePicker{files: []File{{Name: "a.png", Type: "image/png", Data: []byte("x")}, {Name: "b.txt", Type: "text/plain"}}}
	var got []File
	tt := uploadTester(t, UploadProps{Accept: "image/*,.md", Multiple: true, Picker: fp.pick, OnFiles: func(f []File) { got = f }},
		func() { ui.Text("Choose") })
	clickCenter(tt, t)
	if !settleUntil(tt, func() bool { return got != nil }) {
		t.Fatal("picked files never arrived")
	}
	if want := []string{"a.png"}; !slices.Equal(names(got), want) {
		t.Fatalf("files %v, want %v", names(got), want)
	}
	if data, _ := got[0].ReadAll(); string(data) != "x" {
		t.Errorf("ReadAll %q, want the picked data", data)
	}
	opts := fp.calls()
	if len(opts) != 1 || opts[0] != (PickOptions{Accept: "image/*,.md", Multiple: true}) {
		t.Errorf("picker options %+v", opts)
	}
}

func TestUploadKeyboardPicks(t *testing.T) {
	fp := &fakePicker{files: []File{{Name: "a.png"}}}
	var got []File
	tt := uploadTester(t, UploadProps{Dragger: true, Directory: true, Picker: fp.pick, OnFiles: func(f []File) { got = f }}, nil)
	tt.Key(0, ui.KeyTab)
	tt.Frame()
	if !tt.Focused("upload") {
		t.Fatal("upload not focusable")
	}
	tt.Key(0, ui.KeyEnter)
	if !settleUntil(tt, func() bool { return got != nil }) {
		t.Fatal("Enter did not pick")
	}
	if opts := fp.calls(); len(opts) != 1 || !opts[0].Directory {
		t.Errorf("picker options %+v, want Directory", opts)
	}
}

func TestUploadDisabledAndNoClick(t *testing.T) {
	paths := tempFiles(t, "a.png")
	for _, p := range []UploadProps{{Dragger: true, Disabled: true}, {Dragger: true, NoClick: true}} {
		fp := &fakePicker{files: []File{{Name: "a.png"}}}
		p.Picker = fp.pick
		p.OnFiles = func([]File) {}
		tt := uploadTester(t, p, nil)
		clickCenter(tt, t)
		settleUntil(tt, func() bool { return false })
		if n := len(fp.calls()); n != 0 {
			t.Errorf("%+v: picker opened %d times", p, n)
		}
		if took := dropCenter(tt, t, paths...); took == p.Disabled {
			t.Errorf("Disabled=%v: drop taken %v", p.Disabled, took)
		}
	}
}

func TestUploadDisabledWhen(t *testing.T) {
	paths := tempFiles(t, "a.png")
	disabled := ui.NewSignal(true)
	fp := &fakePicker{files: []File{{Name: "a.png"}}}
	var got []File
	tt := testkit.NewTester(t, func() {
		theme.Apply()
		ui.Column().Style(s.Padding(20)).Children(func() {
			Upload(UploadProps{
				Dragger:      true,
				Picker:       fp.pick,
				DisabledWhen: disabled.Get,
				OnFiles:      func(f []File) { got = f },
			}, nil).Label("upload").Style(s.Width(300))
		})
	}, 400, 300)
	clickCenter(tt, t)
	if took := dropCenter(tt, t, paths...); took {
		t.Error("a disabled dragger took the drop")
	}
	settleUntil(tt, func() bool { return false })
	if len(fp.calls()) != 0 || got != nil {
		t.Errorf("a disabled upload opened %d pickers and took %v", len(fp.calls()), names(got))
	}
	disabled.Set(false)
	tt.Advance(time.Second)
	if !dropCenter(tt, t, paths...) {
		t.Fatal("the enabled dragger did not take the drop")
	}
	tt.Frame()
	if want := []string{"a.png"}; !slices.Equal(names(got), want) {
		t.Errorf("files %v after enabling, want %v", names(got), want)
	}
}

func TestUploadDraggerDefaultTexts(t *testing.T) {
	tt := uploadTester(t, UploadProps{Dragger: true, Description: "PNG or JPG, up to 5 MB"}, nil)
	for _, s := range []string{"Click or drag file to this area to upload", "PNG or JPG, up to 5 MB"} {
		if !tt.HasText(s) {
			t.Errorf("texts %q, want %q", tt.Texts(), s)
		}
	}
	tt = uploadTester(t, UploadProps{Dragger: true, Title: "Drop a cover"}, nil)
	if !tt.HasText("Drop a cover") || tt.HasText("Click or drag") {
		t.Errorf("texts %q, want only the custom title", tt.Texts())
	}
}

func TestUploadOpensOnePickerAtATime(t *testing.T) {
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	pick := func(PickOptions) ([]File, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		<-release
		return nil, nil
	}
	tt := uploadTester(t, UploadProps{Dragger: true, Picker: pick, OnFiles: func([]File) {}}, nil)
	clickCenter(tt, t)
	tt.Frame()
	clickCenter(tt, t)
	tt.Frame()
	close(release)
	time.Sleep(20 * time.Millisecond)
	tt.Frame()
	clickCenter(tt, t)
	settleUntil(tt, func() bool { mu.Lock(); defer mu.Unlock(); return calls == 2 })
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Errorf("picker opened %d times, want once while open and again after", calls)
	}
}
