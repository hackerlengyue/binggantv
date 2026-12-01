package main

import (
	"embed"
	"io/fs"

	mygoi18n "github.com/egoist/mygo/i18n"
	_ "github.com/egoist/mygo/locales/ja"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	_ "github.com/egoist/mygo/locales/zh-Hant"
)

// MyGo's application catalog overrides the mygo.menu* messages used by native
// roles. The built-in catalogs supply English, Japanese and Chinese.
//
//go:embed internal/i18n/mygo/*.json
var mygoMenuMessages embed.FS

func init() {
	files, err := fs.Sub(mygoMenuMessages, "internal/i18n/mygo")
	if err != nil {
		panic(err)
	}
	catalog, err := mygoi18n.NewCatalog(files, "en")
	if err != nil {
		panic(err)
	}
	mygoi18n.Register(catalog)
}
