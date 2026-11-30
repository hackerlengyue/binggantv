package main

// Blank-import MyGo's built-in localization catalogs so native menus, dialogs,
// and standard controls (RoleEditMenu, RoleWindowMenu, RoleQuit, etc.) display
// in Simplified Chinese, Traditional Chinese, and Japanese on Windows and Linux.
import (
	_ "github.com/egoist/mygo/locales/ja"
	_ "github.com/egoist/mygo/locales/zh-Hans"
	_ "github.com/egoist/mygo/locales/zh-Hant"
)
