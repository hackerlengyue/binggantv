// Package l10n holds the texts Lobe MyGo's components say themselves, in English and the
// languages they are translated to: a library catalog of the namespace "lobe", said in the
// language of the window. An app changes them, or translates them to its other languages, with
// keys "lobe.<key>" in its own catalogs.
package l10n

import (
	"embed"
	"io/fs"

	"github.com/egoist/mygo/i18n"
	"github.com/egoist/mygo/ui"
)

const Namespace = "lobe"

//go:embed messages/*.json
var messages embed.FS

var catalog = func() *i18n.Catalog {
	files, err := fs.Sub(messages, "messages")
	if err != nil {
		panic(err)
	}
	c, err := i18n.NewLibraryCatalog(files, "en", Namespace)
	if err != nil {
		panic(err)
	}
	return c
}()

// Text says the message of key in the language of the window being built or
// handled. Call it while a view is made or while a binding, effect or handler
// runs; a view that read the language is made anew as it changes.
func Text(key string) string { return catalog.Format(ui.Current().Locale(), key, nil) }

// TextOf says the message of key in the language of c, safe to call inside a
// reactive binding even when a signal flushes outside a handler.
func TextOf(c *ui.Context, key string) string { return catalog.Format(c.Locale(), key, nil) }

// Bind returns a reactive string reader for key bound to the current window's
// context, so locale changes update the label without remounting the view and
// out-of-handler signal flushes never panic.
func Bind(key string) func() string {
	c := ui.Current()
	return func() string { return catalog.Format(c.Locale(), key, nil) }
}

// Format says the message of key with args in the language of the window being
// built or handled.
func Format(key string, args map[string]any) string {
	return catalog.Format(ui.Current().Locale(), key, args)
}

// FormatOf says the message of key with args in the language of c.
func FormatOf(c *ui.Context, key string, args map[string]any) string {
	return catalog.Format(c.Locale(), key, args)
}
