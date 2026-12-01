package player

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"binggantv/internal/winproc"
)

func TestWave11RelayFFmpegExitScrubsCredentials(t *testing.T) {
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const phrase = "fixture-rtsp-phrase"
	const stream = "rtsp://viewer:" + phrase + "@source.example/live"
	const diagnostics = "Opening input\n" +
		"Authorization: Bearer fixture-bearer\r\n" +
		"Cookie: SID=fixture-cookie; pref=value\r\n" +
		"Decoder exited with invalid data from " + stream +
		" on https://other.example/playlist?token=fixture-query\n"
	t.Setenv("KANKAN_PLAYER_TEST_TOOL_STDERR", diagnostics)
	sess, err := startFFmpegHLSAttempt(t.Context(), "127.0.0.1:1", tool, StreamOptions{
		URL: stream, DisableSystemProxy: true,
	}, stream, false, false, false, false)
	if sess != nil {
		sess.Stop()
		t.Fatal("failing tool unexpectedly started a session")
	}
	if err == nil || !strings.Contains(err.Error(), "Decoder exited with invalid data") {
		t.Fatalf("diagnostic tail missing from %v", err)
	}
	for _, secret := range []string{phrase, "fixture-query", "fixture-bearer", "fixture-cookie"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("FFmpeg diagnostic exposed %q: %v", secret, err)
		}
	}
}

func TestWave11RelayFFmpegDiagnosticDiscardsPartialLine(t *testing.T) {
	var stderr ffmpegStderr
	_, _ = io.WriteString(&stderr, "Cookie: "+strings.Repeat("x", ffmpegStderrLimit)+"fixture-tail\r\n folded-value\r\nDecoder exited\n")
	if got := stderr.summary(); got != "Decoder exited" {
		t.Fatalf("diagnostic included a partially retained line: %q", got[max(0, len(got)-100):])
	}
}

const wave11FFmpegTestMode = "KANKAN_PLAYER_TEST_FFMPEG_JOB"

func runWave11FFmpegJobHelper(mode string) {
	if mode == "hold" {
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	tool, err := os.Executable()
	if err != nil {
		panic(err)
	}
	child := exec.Command(tool)
	child.Stderr = os.Stderr
	child.Env = append(os.Environ(), wave11FFmpegTestMode+"=hold")
	if err := child.Start(); err != nil {
		panic(err)
	}
	os.Exit(0)
}

func TestWave11RelayWaitClosesWindowsJobBeforePipeWait(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires Windows process jobs")
	}
	t.Setenv(wave11FFmpegTestMode, "spawn")
	tool, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := newFFmpegCommand(t.Context(), tool)
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	release, err := winproc.StartInKillOnCloseJob(cmd)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := waitFFmpegHLSProcess(cmd, release); err != nil {
		t.Fatalf("wait returned %v with a descendant holding stderr", err)
	}
}

type wave11BlockedReadBody struct {
	started chan struct{}
	release chan struct{}
}

func (b wave11BlockedReadBody) Read([]byte) (int, error) {
	close(b.started)
	<-b.release
	return 0, io.EOF
}

func (b wave11BlockedReadBody) Close() error { return nil }

func TestWave11RelayIdleCloseStopsActiveTimer(t *testing.T) {
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	upstream := wave11BlockedReadBody{started: make(chan struct{}), release: make(chan struct{})}
	body := &relayIdleBody{body: upstream, ctx: ctx, cancel: cancel, timeout: time.Hour}
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = body.Read(make([]byte, 1))
	}()
	defer func() {
		close(upstream.release)
		<-readDone
	}()
	<-upstream.started
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	body.mu.Lock()
	stillArmed := body.timer.Stop()
	deadline := body.deadline
	body.mu.Unlock()
	if stillArmed || !deadline.IsZero() {
		t.Errorf("Close left timer armed=%t, deadline=%v", stillArmed, deadline)
	}
	if _, err := body.Read(make([]byte, 1)); !errors.Is(err, net.ErrClosed) {
		t.Errorf("read after close returned %v", err)
	}
	if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
		t.Errorf("close cancelled with %v", cause)
	}
}
