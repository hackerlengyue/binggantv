//go:build !windows

package subtitle

func punctuationCLITextSupported(string) bool { return true }

func narrowCLIPath(path string) (string, error) { return path, nil }
