package field

import (
	"io/fs"
	"mime"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/ui"
	"github.com/lobehub/lobe-mygo/pkg/internal/l10n"
	"github.com/lobehub/lobe-mygo/pkg/lucide"
	"github.com/lobehub/lobe-mygo/pkg/theme"
)

// File is a file picked or dropped on an Upload.
type File struct {
	// Name is the file's name, without its folder.
	Name string
	// Path is where the file is, empty for a file picked in a browser, which has no path: Data
	// holds it then.
	Path string
	// Type is the file's media type, as "image/png", guessed from its extension; empty when
	// unknown.
	Type string
	// Size is the file's length in bytes.
	Size int64
	// Data is the content of a file without a Path.
	Data []byte
}

// ReadAll returns the file's content.
func (f File) ReadAll() ([]byte, error) {
	if f.Path == "" {
		return f.Data, nil
	}
	return os.ReadFile(f.Path)
}

// PickOptions are what a Picker is asked to pick.
type PickOptions struct {
	Accept    string
	Multiple  bool
	Directory bool
}

type UploadProps struct {
	// Accept limits the files taken, as HTML's accept: a comma-separated list of extensions
	// (".pdf"), media types ("application/pdf") and kinds of them ("image/*").
	Accept string
	// Multiple takes several files at once; without it only the first file of a pick or a drop is
	// taken.
	Multiple bool
	// Directory picks folders instead of files, which give the files in them.
	Directory bool
	// MaxCount is the most files taken at once, after BeforeUpload; no limit when zero.
	MaxCount int
	// Disabled neither opens the picker nor takes drops.
	Disabled bool
	// DisabledWhen supplies the disabled state in place of Disabled, following what it reads.
	DisabledWhen func() bool
	// NoClick keeps a click or Enter from opening the picker, for a dragger that only takes drops.
	NoClick bool
	// Dragger makes a dashed drop zone that also takes files dropped on it; with no content it
	// shows an icon, Title and Description.
	Dragger bool
	// Title is the default dragger's text: "Click or drag file to this area to upload" when empty.
	Title string
	// Description is a line under the default dragger's Title.
	Description string
	// BeforeUpload is asked about each accepted file in turn; returning false drops it.
	BeforeUpload func(File) bool
	// OnFiles gets the files taken, once for each pick or drop that takes any.
	OnFiles func([]File)
	// Picker shows the picker the click opens, from a goroutine of its own, and returns the files
	// chosen, nil when canceled: PickFiles when nil, mygo's Dialog.Open in a native app and a file
	// input in a browser.
	Picker func(PickOptions) ([]File, error)
}

type uploadPicking struct {
	mu      sync.Mutex
	picking bool
	alive   bool
}

// Upload opens a file picker when clicked, or as a dragger also takes files dropped on it, and
// hands the files it accepts to OnFiles. content is what it shows; a dragger shows its default
// texts when content is nil.
func Upload(p UploadProps, content func()) ui.Element {
	disabled := boolOr(p.Disabled, p.DisabledWhen)
	over := ui.NewSignal(false)
	picking := &uploadPicking{alive: true}
	ui.OnCleanup(func() {
		picking.mu.Lock()
		picking.alive = false
		picking.mu.Unlock()
	})

	b := ui.ButtonBase()
	if p.Disabled || p.DisabledWhen != nil {
		b.Disabled(disabled)
	}
	if p.Dragger {
		b.OnFileDrop(func(paths []string) {
			if disabled() {
				return
			}
			files := make([]File, 0, len(paths))
			for _, path := range paths {
				files = append(files, fileAt(path))
			}
			deliver(picking, files, p)
		})
		b.OnFileDragOver(func(inside bool) { over.Set(inside && !disabled()) })
	}
	b.OnClick(func() {
		if disabled() || p.NoClick {
			return
		}
		openPicker(picking, p)
	})

	if p.Dragger {
		styleDragger(b, p, disabled, over, content)
	} else {
		b.Style(
			s.Cursor(s.CursorPointer),
			s.Dynamic(func() s.Attr {
				if disabled() {
					return s.Cursor(s.CursorNotAllowed)
				}
				return s.Attr{}
			}),
		)
		if content != nil {
			b.Children(content)
		}
	}
	return b
}

func openPicker(picking *uploadPicking, p UploadProps) {
	picking.mu.Lock()
	if picking.picking {
		picking.mu.Unlock()
		return
	}
	picking.picking = true
	picking.mu.Unlock()
	pick := p.Picker
	if pick == nil {
		pick = PickFiles
	}
	opts := PickOptions{Accept: p.Accept, Multiple: p.Multiple, Directory: p.Directory}
	c := ui.Current()
	go func() {
		files, _ := pick(opts)
		picking.mu.Lock()
		picking.picking = false
		alive := picking.alive
		picking.mu.Unlock()
		if alive && len(files) > 0 {
			c.Post(func() {
				picking.mu.Lock()
				ok := picking.alive
				picking.mu.Unlock()
				if ok {
					deliver(picking, files, p)
				}
			})
		}
	}()
}

func styleDragger(b ui.Element, p UploadProps, disabled func() bool, over *ui.Signal[bool], content func()) {
	b.Style(
		s.Direction(s.Vertical),
		s.Align(s.Center),
		s.Justify(s.Center),
		s.Gap(6),
		s.Padding(28, 20),
		s.BorderWidth(1),
		s.BorderStyle(s.Dashed),
		s.Cursor(s.CursorPointer),
		uploadTransition,
		theme.Style(func(tk *theme.Tokens) s.Attr {
			return s.Of(
				s.Radius(tk.BorderRadiusLG),
				s.BorderColor(tk.Border),
				s.Background(tk.FillQuaternary),
				s.Hover(s.BorderColor(tk.TextTertiary), s.Background(tk.FillTertiary)),
				s.Disabled(s.Cursor(s.CursorNotAllowed)),
			)
		}),
		theme.Style(func(tk *theme.Tokens) s.Attr {
			if over.Get() && !disabled() {
				return s.Of(s.BorderColor(tk.TextTertiary), s.Background(tk.FillTertiary))
			}
			return s.Attr{}
		}),
	)
	if content != nil {
		b.Children(content)
		return
	}
	b.Children(func() {
		c := ui.Current()
		ui.Icon(lucide.Upload()).Style(
			s.FontSize(24),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
		)
		ui.Text(func() string {
			if p.Title != "" {
				return p.Title
			}
			return l10n.TextOf(c, "uploadTitle")
		}).Style(
			s.FontWeight(s.Medium),
			s.TextAlign(s.Center),
			theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.Text) }),
		)
		if p.Description != "" {
			ui.Text(p.Description).Style(
				s.FontSize(12),
				s.TextAlign(s.Center),
				theme.Style(func(tk *theme.Tokens) s.Attr { return s.TextColor(tk.TextTertiary) }),
			)
		}
	})
}

var uploadTransition = ui.Animate(&ui.Transition{
	Animation: ui.Animation{Duration: 150 * time.Millisecond},
	Colors:    true,
})

// deliver hands the files taken to p. Without Directory only files are taken, so a folder is
// left out; with it, the folders are walked for their files off the UI thread, and what they
// give is handed back on it.
func deliver(picking *uploadPicking, files []File, p UploadProps) {
	if !p.Directory {
		files = regularFiles(files)
	} else if hasFolder(files) {
		c := ui.Current()
		go func() {
			expanded := expandFolders(files)
			c.Post(func() {
				picking.mu.Lock()
				alive := picking.alive
				picking.mu.Unlock()
				if alive {
					deliverFiles(expanded, p)
				}
			})
		}()
		return
	}
	deliverFiles(files, p)
}

// deliverFiles filters files by what p takes and hands them to p.OnFiles.
func deliverFiles(files []File, p UploadProps) {
	taken := make([]File, 0, len(files))
	for _, f := range files {
		if !matchesAccept(f, p.Accept) {
			continue
		}
		if p.BeforeUpload != nil && !p.BeforeUpload(f) {
			continue
		}
		taken = append(taken, f)
	}
	limit := p.MaxCount
	if !p.Multiple {
		limit = 1
	}
	if limit > 0 && len(taken) > limit {
		taken = taken[:limit]
	}
	if len(taken) > 0 && p.OnFiles != nil {
		p.OnFiles(taken)
	}
}

// regularFiles leaves out the folders among files, which an Upload that takes no folders does
// not take.
func regularFiles(files []File) []File {
	out := make([]File, 0, len(files))
	for _, f := range files {
		if f.Path != "" {
			if info, err := os.Stat(f.Path); err == nil && info.IsDir() {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// hasFolder reports whether any of files is a folder, which takes walking.
func hasFolder(files []File) bool {
	for _, f := range files {
		if f.Path == "" {
			continue
		}
		if info, err := os.Stat(f.Path); err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

// expandFolders gives the files of each folder among files, in place of the folder.
func expandFolders(files []File) []File {
	out := make([]File, 0, len(files))
	for _, f := range files {
		if f.Path == "" {
			out = append(out, f)
			continue
		}
		info, err := os.Stat(f.Path)
		if err != nil || !info.IsDir() {
			out = append(out, f)
			continue
		}
		_ = filepath.WalkDir(f.Path, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") && path != f.Path {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !d.IsDir() {
				out = append(out, fileAt(path))
			}
			return nil
		})
	}
	return out
}

func fileAt(path string) File {
	f := File{Name: filepath.Base(path), Path: path, Type: mimeOf(path)}
	if info, err := os.Stat(path); err == nil && !info.IsDir() {
		f.Size = info.Size()
	}
	return f
}

func mimeOf(name string) string {
	t := mime.TypeByExtension(filepath.Ext(name))
	if i := strings.IndexByte(t, ';'); i >= 0 {
		t = t[:i]
	}
	return t
}

func acceptPatterns(accept string) []string {
	var out []string
	for _, s := range strings.Split(accept, ",") {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func matchesAccept(f File, accept string) bool {
	patterns := acceptPatterns(accept)
	if len(patterns) == 0 {
		return true
	}
	name, typ := strings.ToLower(f.Name), strings.ToLower(f.Type)
	for _, p := range patterns {
		switch {
		case strings.HasPrefix(p, "."):
			if strings.HasSuffix(name, p) {
				return true
			}
		case strings.HasSuffix(p, "/*"):
			if strings.HasPrefix(typ, p[:len(p)-1]) {
				return true
			}
		case typ == p:
			return true
		}
	}
	return false
}
