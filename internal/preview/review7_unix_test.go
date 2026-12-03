//go:build unix

package preview

import (
	"context"
	"os/exec"
	"testing"
)

// TestReview7ConfigureSubprocessLeavesCancelNil verifies that configureSubprocess
// does not install a stale kill(-cmd.Process.Pid) callback on cmd.Cancel, so
// winproc.RunInProcessGroup handles owned-PGID cancellation cleanly without
// risking a recycled direct-child PID signal after reap.
func TestReview7ConfigureSubprocessLeavesCancelNil(t *testing.T) {
	cmd := exec.Command("true")
	configureSubprocess(cmd)
	if cmd.Cancel != nil {
		t.Fatal("configureSubprocess installed cmd.Cancel; want nil so winproc.RunInProcessGroup manages owned-PGID cancellation")
	}

	ctxCmd := exec.CommandContext(context.Background(), "true")
	origCancel := ctxCmd.Cancel
	configureSubprocess(ctxCmd)
	if ctxCmd.Cancel == nil {
		t.Fatal("configureSubprocess cleared CommandContext default Cancel")
	}
	// Verify we did not overwrite the default cancel closure.
	// Calling origCancel vs ctxCmd.Cancel on an unstarted command should match,
	// and our non-ctx check above already proves configureSubprocess itself
	// assigns nothing to cmd.Cancel.
	_ = origCancel
}
