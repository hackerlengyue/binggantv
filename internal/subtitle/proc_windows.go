//go:build windows

package subtitle

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"golang.org/x/sys/windows"

	"binggantv/internal/winproc"
)

func asrCommandContext(ctx context.Context, bin string, args []string) (*exec.Cmd, error) {
	if !isBatchScriptPath(bin) {
		return exec.CommandContext(ctx, bin, args...), nil
	}
	if !isWhisperBatchFile(bin) {
		return nil, errors.New("only Whisper batch shims are supported")
	}
	shimArgs := append([]string{bin}, args...)
	for _, arg := range shimArgs {
		// The shim can reparse its arguments after the initial cmd.exe
		// expansion. Apply the same guard to every value, including paths.
		if strings.ContainsAny(arg, `"%^&|<>()!`) || strings.ContainsFunc(arg, unicode.IsControl) {
			return nil, errors.New("Whisper batch shim arguments must not contain shell metacharacters or control characters")
		}
	}
	systemDir, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, filepath.Join(systemDir, "cmd.exe"))
	// CmdLine bypasses Args, so the shim's own environment must start from a
	// complete environment. Callers set cmd.Env through this path and
	// configureSubprocess never touches Env, so the appended KANKAN_WHISPER_ARG_*
	// entries always survive to the child.
	cmd.Env = os.Environ()
	// cmd.exe has different quoting rules from regular Windows executables.
	// Expand the validated arguments inside quotes to retain paths with spaces.
	var line strings.Builder
	line.WriteString(`cmd.exe /d /v:off /s /c "`)
	for i, arg := range shimArgs {
		if i > 0 {
			line.WriteByte(' ')
		}
		key := "KANKAN_WHISPER_ARG_" + strconv.Itoa(i)
		cmd.Env = append(cmd.Env, key+"="+arg)
		line.WriteString(`"%` + key + `%"`)
	}
	line.WriteByte('"')
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: line.String()}
	return cmd, nil
}

// startSubprocess requires a kill-on-close Job Object because subtitle helpers
// (including cmd.exe Whisper shims and ffmpeg) may spawn descendants that must
// be terminated when the direct helper exits.
func startSubprocess(cmd *exec.Cmd) (func(), error) {
	return winproc.StartInKillOnCloseJob(cmd)
}

// waitSubprocess waits through the job guard. WaitInJob releases the
// kill-on-close job as soon as the root exits, so descendants cannot hold
// inherited stdout open past the helper's exit.
func waitSubprocess(cmd *exec.Cmd, release func()) error {
	return winproc.WaitInJob(cmd, release)
}

func configureSubprocess(cmd *exec.Cmd) {
	winproc.ConfigureMediaProcess(cmd, commandWaitDelay)
}
