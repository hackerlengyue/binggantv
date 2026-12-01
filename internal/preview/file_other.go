//go:build !windows

package preview

import "os"

func openPreviewFile(name string) (*os.File, error) { return os.Open(name) }
