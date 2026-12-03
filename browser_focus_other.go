//go:build !windows && !darwin && !linux

package main

import "github.com/egoist/mygo"

func focusBrowserNativeSurface(*mygo.Window) {}
