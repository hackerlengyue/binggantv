//go:build !windows

package player

import "os/exec"

var externalLookPath = exec.LookPath

func configureExternalCommand(cmd *exec.Cmd) {}

func readWindowsExternalRegistryPaths(kind ExternalPlayerKind) []string { return nil }
