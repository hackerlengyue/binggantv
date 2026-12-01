//go:build windows

package subtitle

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/windows"
)

func TestConfigureSubprocessKeepsConsoleHidden(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "cmd.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_SUSPENDED}
	configureSubprocess(cmd)
	equal(t, "creation flags", cmd.SysProcAttr.CreationFlags, uint32(0x08000000|windows.CREATE_SUSPENDED))
	equal(t, "hide window", cmd.SysProcAttr.HideWindow, true)
}

func TestWhisperBatchShimArgumentGuard(t *testing.T) {
	shim := filepath.Join(t.TempDir(), "whisper.cmd")
	cmd, err := asrCommandContext(t.Context(), shim, []string{`C:\clips\audio clip.wav`, "--model", "tiny.pt"})
	if err != nil {
		t.Fatalf("asrCommandContext rejected a legitimate path: %v", err)
	}
	if cmd.SysProcAttr == nil || !strings.Contains(cmd.SysProcAttr.CmdLine, "KANKAN_WHISPER_ARG_1") {
		t.Fatalf("shim command attributes = %+v, want the expanded argument keys", cmd.SysProcAttr)
	}
	if cmd, err := asrCommandContext(t.Context(), filepath.Join(t.TempDir(), "other.BaT."), nil); err == nil || cmd != nil {
		t.Error("constructed a command for an unsupported batch shim")
	}
}

func TestWhisperBatchShimTranscribesOnWindows(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "audio test")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, ext := range []string{".cmd", ".bat"} {
		t.Run(ext, func(t *testing.T) {
			shim := filepath.Join(dir, "whisper"+ext)
			if err := os.WriteFile(shim, []byte("@echo off\r\n> \"%~dpn1.txt\" echo hello\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			backend := localASR{kind: asrWhisper, bin: shim, model: "tiny.pt", language: "auto"}
			got, err := backend.transcribe(t.Context(), filepath.Join(dir, "audio clip.wav"))
			if err != nil || got != "hello" {
				t.Errorf("transcribe = %q, %v", got, err)
			}
		})
	}
}
