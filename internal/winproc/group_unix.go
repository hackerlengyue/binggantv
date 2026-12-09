//go:build unix

package winproc

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	supervisorPollInterval = 50 * time.Millisecond
	supervisorHelperEnv    = "KANKAN_WINPROC_HELPER"
	supervisorGraceMsEnv   = "KANKAN_WINPROC_GRACE_MS"
	supervisorHasDirFDEnv  = "KANKAN_WINPROC_HAS_DIR_FD"
	supervisorDirFDNum     = 3
)

func init() {
	switch os.Getenv(supervisorHelperEnv) {
	case "owner":
		os.Exit(runSupervisedOwnerHelper())
	case "supervisor":
		os.Exit(runSupervisedProcessGroupSupervisor())
	}
}

var (
	// waitForGroupLeaderExitFn observes the direct helper's exit without reaping it. It is
	// only a timing aid: process-group ownership is pinned by an unreaped owner process and
	// never depends on this observer succeeding after startup.
	waitForGroupLeaderExitFn = waitForGroupLeaderExit
	killProcessGroupFn       = func(pid int) error { return syscall.Kill(-pid, syscall.SIGKILL) }
	startGroupOwnerFn        = startProcessGroupOwner
	startGroupSupervisorFn   = startProcessGroupSupervisor
	supervisorTermGrace      = time.Second
)

// supervisedCleanups maps a started *exec.Cmd with a validated private cleanup
// directory to its live supervisor until either DetachProcessGroupCleanup
// transfers directory-lifetime ownership to the caller (for example Session.Stop)
// or waitFn disarms and reaps the supervisor itself.
var supervisedCleanups sync.Map // *exec.Cmd -> *groupSupervisor

var (
	errGroupOwnerUnavailable      = errors.New("process group owner unavailable")
	errGroupSupervisorUnavailable = errors.New("process group supervisor unavailable")
)

type supervisorCommand int

const (
	supCmdReaped supervisorCommand = iota + 1
	supCmdDisarm
)

type ownerStartResult struct {
	cmd *exec.Cmd
	inW *os.File
	err error
}

// runSupervisedOwnerHelper runs as a direct child of the supervisor helper in
// its own process group (Setpgid: true, same session as the parent app). It
// ignores SIGHUP/SIGINT/SIGTERM, signals readiness on stdout so the supervisor
// never emits "ready <ownerPID>" while SIGTERM still has default disposition,
// and blocks reading stdin until EOF or SIGKILL. Because the supervisor is its
// direct parent and Go never auto-reaps children, its PID/PGID remains
// kernel-pinned until the supervisor calls owner.Wait(), even if the owner is
// externally SIGKILLed or SIGSTOPped.
func runSupervisedOwnerHelper() int {
	signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM, syscall.SIGPIPE)
	_, _ = io.WriteString(os.Stdout, "ok\n")
	_ = os.Stdout.Close()
	_, _ = io.Copy(io.Discard, os.Stdin)
	return 0
}

// runSupervisedProcessGroupSupervisor runs in its own process group (distinct
// from both the parent app and its direct owner child). It receives any
// validated cleanup directory as an already-open FD on fd 3 (eliminating any
// path re-open or inode-reuse race), starts watching stdin BEFORE spawning the
// group owner so a SIGSTOPped fork/exec can never block crash cleanup, reports
// "ready <ownerPID>\n" on stdout (draining fd 3 if the parent already crashed
// with EPIPE), and handles "reaped", "disarm", or parent-crash EOF.
func runSupervisedProcessGroupSupervisor() int {
	signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGPIPE)

	grace := time.Second
	if raw := os.Getenv(supervisorGraceMsEnv); raw != "" {
		if ms, err := strconv.Atoi(raw); err == nil && ms >= 0 {
			grace = time.Duration(ms) * time.Millisecond
		}
	}

	dirFD := -1
	if os.Getenv(supervisorHasDirFDEnv) == "1" {
		var st unix.Stat_t
		if err := unix.Fstat(supervisorDirFDNum, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return 1
		}
		unix.CloseOnExec(supervisorDirFDNum)
		dirFD = supervisorDirFDNum
		defer unix.Close(dirFD)
	}

	// Start reading parent commands / crash EOF BEFORE starting the owner
	// child so a SIGSTOP between fork and exec of ownerCmd.Start() can never
	// block parent-crash directory cleanup.
	cmdCh := make(chan supervisorCommand, 4)
	go func() {
		defer close(cmdCh)
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			switch scanner.Text() {
			case "reaped":
				cmdCh <- supCmdReaped
			case "disarm":
				cmdCh <- supCmdDisarm
				return
			}
		}
	}()

	ownerCh := make(chan ownerStartResult, 1)
	go func() {
		exe, err := supervisorExecutablePath()
		if err != nil {
			ownerCh <- ownerStartResult{err: err}
			return
		}
		inR, inW, err := os.Pipe()
		if err != nil {
			ownerCh <- ownerStartResult{err: err}
			return
		}
		readyR, readyW, err := os.Pipe()
		if err != nil {
			_ = inR.Close()
			_ = inW.Close()
			ownerCh <- ownerStartResult{err: err}
			return
		}
		ownerCmd := exec.Command(exe)
		ownerCmd.Stdin = inR
		ownerCmd.Stdout = readyW
		ownerCmd.Dir = "/"
		ownerCmd.Env = []string{supervisorHelperEnv + "=owner", "LC_ALL=C"}
		ownerCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := ownerCmd.Start(); err != nil {
			_ = inR.Close()
			_ = inW.Close()
			_ = readyR.Close()
			_ = readyW.Close()
			ownerCh <- ownerStartResult{err: err}
			return
		}
		_ = inR.Close()
		_ = readyW.Close()
		line, readErr := bufio.NewReader(readyR).ReadString('\n')
		_ = readyR.Close()
		if readErr != nil || strings.TrimSpace(line) != "ok" {
			_ = inW.Close()
			_ = syscall.Kill(ownerCmd.Process.Pid, syscall.SIGKILL)
			_ = ownerCmd.Wait()
			if readErr == nil {
				readErr = fmt.Errorf("unexpected owner readiness line %q", strings.TrimSpace(line))
			}
			ownerCh <- ownerStartResult{err: readErr}
			return
		}
		ownerCh <- ownerStartResult{cmd: ownerCmd, inW: inW}
	}()

	armed := true
	var ownerRes ownerStartResult
	for {
		select {
		case ownerRes = <-ownerCh:
			goto ownerStarted
		case cmd, ok := <-cmdCh:
			if !ok {
				// Parent crashed (EOF on stdin) before ownerCmd.Start()
				// returned (e.g., SIGSTOP between fork and exec): drain
				// dirFD immediately and exit without hanging.
				drainDirFD(dirFD)
				return 1
			}
			switch cmd {
			case supCmdReaped:
				armed = false
			case supCmdDisarm:
				return 0
			}
		}
	}

ownerStarted:
	if ownerRes.err != nil {
		return finishSupervisorAfterOwnerStartError(dirFD, os.Stdout, cmdCh)
	}

	ownerCmd := ownerRes.cmd
	inW := ownerRes.inW
	ownerPID := ownerCmd.Process.Pid

	ownerReaped := false
	reapOwner := func() {
		if ownerReaped {
			return
		}
		ownerReaped = true
		if inW != nil {
			_ = inW.Close()
			inW = nil
		}
		// Ensure the owner exits even if it was SIGSTOPped or still blocked.
		_ = syscall.Kill(ownerPID, syscall.SIGKILL)
		_ = ownerCmd.Wait()
	}

	if _, err := fmt.Fprintf(os.Stdout, "ready %d\n", ownerPID); err != nil {
		// Parent crashed or closed the readiness pipe (EPIPE) before
		// receiving ownerPID: reap the owner and drain dirFD.
		reapOwner()
		drainDirFD(dirFD)
		return 1
	}
	_ = os.Stdout.Close()

	for cmd := range cmdCh {
		switch cmd {
		case supCmdReaped:
			armed = false
			reapOwner()
		case supCmdDisarm:
			armed = false
			reapOwner()
			return 0
		}
	}

	if armed && !ownerReaped {
		// Because ownerCmd is our direct unreaped child, ownerPID cannot be
		// recycled by the kernel until ownerCmd.Wait() runs below—even if the
		// owner was externally SIGKILLed or SIGSTOPped.
		_ = syscall.Kill(-ownerPID, syscall.SIGTERM)
		deadline := time.Now().Add(grace)
		for time.Now().Before(deadline) {
			if !processGroupHasOtherLiveMembers(ownerPID) {
				break
			}
			time.Sleep(supervisorPollInterval)
		}
		// Atomically SIGKILL every remaining worker AND the owner (including a
		// SIGSTOPped owner) while ownerPID is still kernel-pinned.
		_ = syscall.Kill(-ownerPID, syscall.SIGKILL)
		killDeadline := time.Now().Add(10 * supervisorPollInterval)
		for time.Now().Before(killDeadline) {
			if !processGroupHasOtherLiveMembers(ownerPID) {
				break
			}
			time.Sleep(supervisorPollInterval)
		}
		reapOwner()
	} else {
		reapOwner()
	}

	drainDirFD(dirFD)
	return 0
}

// finishSupervisorAfterOwnerStartError closes the readiness pipe to unblock a
// live parent (which explicitly sends "disarm" before waiting) and then blocks
// on cmdCh until either "disarm" arrives (preserving dirFD for the live parent)
// or cmdCh closes on parent crash EOF (draining dirFD cleanly).
func finishSupervisorAfterOwnerStartError(dirFD int, readyOut io.Closer, cmdCh <-chan supervisorCommand) int {
	if readyOut != nil {
		_ = readyOut.Close()
	}
	for cmd := range cmdCh {
		if cmd == supCmdDisarm {
			return 1
		}
	}
	drainDirFD(dirFD)
	return 1
}

// hlsSessionIDMarkerName is the small per-session nonce marker placed inside
// kankan-hls-* working directories by internal/player. Preserving a regular
// top-level .kankan-hls.id during parent-crash draining allows startup
// reclamation to verify the session nonce before removing the drained directory
// without ever relying on unverified empty-directory deletion.
const hlsSessionIDMarkerName = ".kankan-hls.id"

var (
	// Overridable in tests for fast deterministic timeout verification.
	drainDirFDLockTimeout = 2 * time.Second
	drainDirFDLockPoll    = 10 * time.Millisecond
)

// drainDirFD removes all entries inside the open directory descriptor dirFD
// using strictly FD-anchored openat/unlinkat syscalls without ever re-opening
// or resolving any ancestor path. It acquires a bounded non-blocking exclusive
// OS flock on dirFD while draining so startup reclamation cannot race against
// crash draining; if the flock cannot be acquired within the bounded wait (or
// fails with an unexpected error), it fails closed and skips draining rather
// than mutating dirFD unlocked or hanging indefinitely. Symlinks are unlinked
// directly without traversal, a regular top-level .kankan-hls.id marker is
// preserved for verified startup reclamation, and the directory entry itself is
// left untouched.
func drainDirFD(dirFD int) {
	if dirFD < 0 {
		return
	}
	timeout := drainDirFDLockTimeout
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	poll := drainDirFDLockPoll
	if poll <= 0 {
		poll = 10 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	locked := false
	for {
		err := unix.Flock(dirFD, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			locked = true
			break
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EAGAIN) {
			return
		}
		if !time.Now().Before(deadline) {
			return
		}
		time.Sleep(poll)
	}
	if !locked {
		return
	}
	defer func() {
		for {
			if err := unix.Flock(dirFD, unix.LOCK_UN); !errors.Is(err, unix.EINTR) {
				break
			}
		}
	}()
	drainDirFDWithLevel(dirFD, true)
}

func drainDirFDWithLevel(dirFD int, topLevel bool) {
	if dirFD < 0 {
		return
	}
	listFD, err := unix.Openat(dirFD, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		// Fallback for an already-unlinked directory FD where openat(".") may
		// return ENOENT: dup and rewind directly.
		dupFD, dupErr := unix.Dup(dirFD)
		if dupErr != nil {
			return
		}
		unix.CloseOnExec(dupFD)
		_, _ = unix.Seek(dupFD, 0, io.SeekStart)
		listFD = dupFD
	}
	f := os.NewFile(uintptr(listFD), ".")
	names, _ := f.Readdirnames(-1)
	_ = f.Close()
	for _, name := range names {
		if name == "." || name == ".." {
			continue
		}
		if topLevel && name == hlsSessionIDMarkerName {
			var st unix.Stat_t
			if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err == nil &&
				st.Mode&unix.S_IFMT == unix.S_IFREG && st.Size >= 0 && st.Size <= 256 {
				continue
			}
		}
		unlinkAtRecursive(dirFD, name)
	}
}

func unlinkAtRecursive(parentFD int, name string) {
	err := unix.Unlinkat(parentFD, name, 0)
	if err == nil || errors.Is(err, unix.ENOENT) {
		return
	}
	// On Linux unlinking a directory returns EISDIR; on Darwin/BSD it returns EPERM.
	subFD, openErr := unix.Openat(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if openErr == nil {
		drainDirFDWithLevel(subFD, false)
		_ = unix.Close(subFD)
		_ = unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
		return
	}
	_ = unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
}

// processGroupHasOtherLiveMembers reports whether any live (non-zombie) process
// other than pgid itself currently belongs to process group pgid. On Linux it
// inspects /proc directly without spawning a subprocess; on Darwin/BSD it falls
// back to `ps -eo pid=,pgid=,stat=`. If inspection fails, it conservatively
// returns true so callers wait the bounded grace period and escalate to SIGKILL.
func processGroupHasOtherLiveMembers(pgid int) bool {
	if has, ok := procGroupHasOtherLiveMembers(pgid); ok {
		return has
	}
	cmd := exec.Command("ps", "-eo", "pid=,pgid=,stat=")
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C"}
	out, err := cmd.Output()
	if err != nil {
		return true
	}
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) == 0 {
		return true
	}
	for line := range bytes.SplitSeq(trimmed, []byte{'\n'}) {
		fields := strings.Fields(string(line))
		if len(fields) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(fields[0])
		pg, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || pg != pgid || pid == pgid {
			continue
		}
		if !strings.HasPrefix(fields[2], "Z") {
			return true
		}
	}
	return false
}

func procGroupHasOtherLiveMembers(pgid int) (bool, bool) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false, false
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == pgid {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
		if err != nil {
			continue
		}
		end := bytes.LastIndexByte(raw, ')')
		if end < 0 || end+2 >= len(raw) {
			continue
		}
		fields := strings.Fields(string(raw[end+2:]))
		if len(fields) < 3 {
			continue
		}
		state := fields[0]
		if state == "Z" || state == "X" {
			continue
		}
		pgrp, err := strconv.Atoi(fields[2])
		if err == nil && pgrp == pgid {
			return true, true
		}
	}
	return false, true
}

type groupSupervisor struct {
	cmd        *exec.Cmd
	pw         *os.File
	ownerPID   int
	cleanupDir string

	mu         sync.Mutex
	reapedSent bool
	disarmed   bool
	detached   bool

	waitOnce sync.Once
	waitErr  error
}

func (s *groupSupervisor) markGroupReaped() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if !s.disarmed && !s.reapedSent && s.pw != nil {
		s.reapedSent = true
		_, _ = io.WriteString(s.pw, "reaped\n")
	}
	s.mu.Unlock()
}

func (s *groupSupervisor) detach() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.disarmed {
		return false
	}
	s.detached = true
	return true
}

func (s *groupSupervisor) disarmIfNotDetached() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.detached {
		s.mu.Unlock()
		return
	}
	s.disarmLocked()
	s.mu.Unlock()
	s.wait()
}

func (s *groupSupervisor) disarmAndWait() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.disarmLocked()
	s.mu.Unlock()
	s.wait()
}

func (s *groupSupervisor) disarmLocked() {
	if s.disarmed {
		return
	}
	s.disarmed = true
	if s.pw != nil {
		_, _ = io.WriteString(s.pw, "disarm\n")
		_ = s.pw.Close()
		s.pw = nil
	}
}

func (s *groupSupervisor) wait() {
	s.waitOnce.Do(func() {
		if s.cmd != nil {
			s.waitErr = s.cmd.Wait()
		}
	})
}

func readSupervisorReadyPID(r *os.File) (int, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		return 0, err
	}
	trimmed := strings.TrimSpace(line)
	rawPID, ok := strings.CutPrefix(trimmed, "ready ")
	if !ok {
		return 0, fmt.Errorf("unexpected supervisor readiness line %q", trimmed)
	}
	pid, err := strconv.Atoi(rawPID)
	if err != nil || pid <= 0 {
		return 0, fmt.Errorf("invalid supervisor owner pid %q", rawPID)
	}
	return pid, nil
}

// ValidateSupervisedCleanupDir verifies that dir names an existing, non-symlink
// private directory strictly beneath os.TempDir() and returns its canonical
// path. Empty input returns "", nil (no directory cleanup).
func ValidateSupervisedCleanupDir(dir string) (string, error) {
	realDir, dirFile, err := validateSupervisedCleanupDirFile(dir)
	if dirFile != nil {
		_ = dirFile.Close()
	}
	return realDir, err
}

// validateSupervisedCleanupDirFile validates dir strictly beneath os.TempDir()
// via os.OpenRoot and returns both the canonical path and an open *os.File
// pinned to that directory inode so the parent can hand the FD directly to the
// supervisor without closing and re-opening by path.
func validateSupervisedCleanupDirFile(dir string) (string, *os.File, error) {
	if dir == "" {
		return "", nil, nil
	}
	if strings.ContainsAny(dir, "\x00\r\n") {
		return "", nil, errors.New("cleanup directory contains invalid control characters")
	}
	if !filepath.IsAbs(dir) {
		return "", nil, errors.New("cleanup directory must be an absolute path")
	}
	clean := filepath.Clean(dir)
	if clean == "/" || filepath.Dir(clean) == clean {
		return "", nil, errors.New("cleanup directory cannot be filesystem root")
	}
	info, err := os.Lstat(clean)
	if err != nil {
		return "", nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return "", nil, errors.New("cleanup directory must be a real directory, not a symlink")
	}
	tmpRoot := os.TempDir()
	if tmpRoot == "" {
		return "", nil, errors.New("system temp directory unavailable")
	}
	if !filepath.IsAbs(tmpRoot) {
		tmpRoot, err = filepath.Abs(tmpRoot)
		if err != nil {
			return "", nil, err
		}
	}
	realTmp, err := filepath.EvalSymlinks(tmpRoot)
	if err != nil {
		return "", nil, err
	}
	realTmp = filepath.Clean(realTmp)
	realDir, err := filepath.EvalSymlinks(clean)
	if err != nil {
		return "", nil, err
	}
	realDir = filepath.Clean(realDir)
	if realDir == "/" || filepath.Dir(realDir) == realDir {
		return "", nil, errors.New("cleanup directory resolved to filesystem root")
	}
	rel, err := filepath.Rel(realTmp, realDir)
	if err != nil || rel == "" || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", nil, errors.New("cleanup directory must reside inside os.TempDir()")
	}
	root, err := os.OpenRoot(realTmp)
	if err != nil {
		return "", nil, err
	}
	defer root.Close()
	rootInfo, err := root.Lstat(rel)
	if err != nil {
		return "", nil, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", nil, errors.New("resolved cleanup directory is not a real directory")
	}
	dirFile, err := root.Open(rel)
	if err != nil {
		return "", nil, err
	}
	fi, err := dirFile.Stat()
	if err != nil {
		_ = dirFile.Close()
		return "", nil, err
	}
	if !fi.IsDir() || !os.SameFile(rootInfo, fi) {
		_ = dirFile.Close()
		return "", nil, errors.New("cleanup directory changed during validation")
	}
	return realDir, dirFile, nil
}

// startProcessGroupSupervisor launches the pure-Go self-reexec supervisor
// helper in its own process group. When dirFile is non-nil, the open directory
// descriptor is passed directly on fd 3 (ExtraFiles[0]) with zero path
// re-open or inode-reuse gap. The supervisor spawns the group-owner child
// directly so ownerPID stays kernel-pinned in the supervisor's child table
// across parent SIGKILL, owner SIGKILL, and owner SIGSTOP until the supervisor
// finishes SIGTERM -> grace -> SIGKILL and calls owner.Wait().
const linuxProcSelfExe = "/proc/self/exe"

func supervisorExecutablePath() (string, error) {
	return supervisorExecutablePathWith(runtime.GOOS, unix.Access, os.Executable)
}

func supervisorExecutablePathWith(
	goos string,
	access func(string, uint32) error,
	fallback func() (string, error),
) (string, error) {
	if goos == "linux" && access != nil && access(linuxProcSelfExe, unix.X_OK) == nil {
		return linuxProcSelfExe, nil
	}
	return fallback()
}

func startProcessGroupSupervisor(cleanupDir string, dirFile *os.File, grace time.Duration) (*groupSupervisor, error) {
	exe, err := supervisorExecutablePath()
	if err != nil {
		return nil, err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	readyR, readyW, err := os.Pipe()
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}
	graceMs := max(int64(0), grace.Milliseconds())
	env := []string{
		"PATH=/usr/bin:/bin",
		"LC_ALL=C",
		supervisorHelperEnv + "=supervisor",
		supervisorGraceMsEnv + "=" + strconv.FormatInt(graceMs, 10),
	}
	supCmd := exec.Command(exe)
	supCmd.Stdin = pr
	supCmd.Stdout = readyW
	supCmd.Dir = "/"
	if dirFile != nil {
		env = append(env, supervisorHasDirFDEnv+"=1")
		supCmd.ExtraFiles = []*os.File{dirFile}
	}
	supCmd.Env = env
	supCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := supCmd.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_ = readyR.Close()
		_ = readyW.Close()
		return nil, err
	}
	_ = pr.Close()
	_ = readyW.Close()
	ownerPID, err := readSupervisorReadyPID(readyR)
	_ = readyR.Close()
	if err != nil {
		_, _ = io.WriteString(pw, "disarm\n")
		_ = pw.Close()
		_ = supCmd.Wait()
		return nil, err
	}
	return &groupSupervisor{
		cmd:        supCmd,
		pw:         pw,
		ownerPID:   ownerPID,
		cleanupDir: cleanupDir,
	}, nil
}

// DetachProcessGroupCleanup transfers ownership of a supervised command's
// post-exit directory supervisor to the caller (for example Session.Stop),
// keeping the private temp directory guarded after the direct process exits
// cleanly until the returned release function disarms and reaps the supervisor.
// Returns nil when cmd has no detached directory supervisor.
func DetachProcessGroupCleanup(cmd *exec.Cmd) func() {
	if cmd == nil {
		return nil
	}
	entry, ok := supervisedCleanups.LoadAndDelete(cmd)
	if !ok {
		return nil
	}
	sup := entry.(*groupSupervisor)
	if !sup.detach() {
		return nil
	}
	return sup.disarmAndWait
}

// startProcessGroupOwner launches a lightweight process-group leader that
// blocks on a pipe until the caller closes pw. Once the target command has
// joined this process group (Setpgid: true, Pgid: owner.Process.Pid), closing
// pw lets the owner exit and remain an unreaped zombie owned by this process.
// Because owner.Process.Pid cannot be recycled until owner.Wait() runs, both
// cancellation and post-exit teardown can safely signal -owner.Process.Pid
// even while or after cmd.Wait() reaps cmd.Process.Pid.
func startProcessGroupOwner() (*exec.Cmd, *os.File, error) {
	pr, pw, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	owner := exec.Command("/bin/sh", "-c", "read _")
	owner.Stdin = pr
	owner.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := owner.Start(); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, nil, err
	}
	_ = pr.Close()
	return owner, pw, nil
}

// StartInProcessGroup starts cmd in a private process group and returns the
// group's PGID plus a required wait function. A separate owner process
// anchors the group: its PID is the PGID, stays unreaped until the direct
// helper has exited and the remaining group has been killed, and therefore
// keeps the PGID from being recycled even when exit observation fails at
// runtime. If that owner cannot be established the start fails instead of
// running the command outside a killable group. If beforeStart is non-nil it
// is called with the owner's PGID before cmd.Start so cancellation callbacks
// know the PGID before os/exec begins watching ctx.
func StartInProcessGroup(cmd *exec.Cmd, beforeStart func(pgid int)) (int, func(beforeReap func()) error, error) {
	return StartInOwnedProcessGroup(cmd, beforeStart)
}

// StartInOwnedProcessGroup starts cmd inside a private process group anchored
// by a separate owner process whose PID stays unreaped until after cmd.Wait
// finishes and the group has been killed.
func StartInOwnedProcessGroup(cmd *exec.Cmd, beforeStart func(pgid int)) (int, func(beforeReap func()) error, error) {
	return startInOwnedProcessGroup(cmd, beforeStart, killProcessGroupFn)
}

// StartInSupervisedProcessGroup starts cmd inside a private owner-anchored
// process group paired with a pure-Go lifetime-pipe supervisor that directly
// parents the group owner. If the parent process exits abnormally (including
// SIGKILL), the supervisor tears down the entire process group (SIGTERM ->
// bounded grace -> SIGKILL) while holding the owner unreaped so the PGID cannot
// be recycled, then drains all entries inside cleanupDir (when non-empty and
// validated beneath os.TempDir()) strictly through a kernel-FD-pinned os.Root.
// Normal teardown through the returned wait function (plus the callback from
// DetachProcessGroupCleanup when claimed) disarms and reaps the supervisor.
func StartInSupervisedProcessGroup(cmd *exec.Cmd, cleanupDir string, beforeStart func(pgid int)) (int, func(beforeReap func()) error, error) {
	return startInProcessGroupInternal(cmd, true, cleanupDir, beforeStart, killProcessGroupFn)
}

func startInOwnedProcessGroup(cmd *exec.Cmd, beforeStart func(pgid int), killGroup func(int) error) (int, func(beforeReap func()) error, error) {
	return startInProcessGroupInternal(cmd, false, "", beforeStart, killGroup)
}

func startInProcessGroupInternal(cmd *exec.Cmd, supervised bool, cleanupDir string, beforeStart func(pgid int), killGroup func(int) error) (int, func(beforeReap func()) error, error) {
	if cmd == nil {
		return 0, nil, errors.New("nil subprocess")
	}
	var (
		validatedDir string
		dirFile      *os.File
	)
	if supervised && cleanupDir != "" {
		var err error
		validatedDir, dirFile, err = validateSupervisedCleanupDirFile(cleanupDir)
		if err != nil {
			return 0, nil, err
		}
	}
	closeDirFile := func() {
		if dirFile != nil {
			_ = dirFile.Close()
			dirFile = nil
		}
	}
	defer closeDirFile()
	originalAttr := cmd.SysProcAttr
	var attr syscall.SysProcAttr
	if originalAttr != nil {
		attr = *originalAttr
	}
	switch {
	case attr.Pgid != 0:
		return 0, nil, errors.New("private process group requires SysProcAttr.Pgid to be zero")
	case attr.Setsid || attr.Foreground || attr.Setctty:
		return 0, nil, errors.New("private process group is incompatible with SysProcAttr.Setsid, Foreground or Setctty")
	}
	var (
		owner    *exec.Cmd
		pw       *os.File
		sup      *groupSupervisor
		ownerPID int
		err      error
	)
	if supervised {
		sup, err = startGroupSupervisorFn(validatedDir, dirFile, supervisorTermGrace)
		closeDirFile()
		if err != nil {
			return 0, nil, errors.Join(errGroupSupervisorUnavailable, err)
		}
		if sup == nil || sup.ownerPID <= 0 {
			if sup != nil {
				sup.disarmAndWait()
			}
			return 0, nil, errGroupSupervisorUnavailable
		}
		ownerPID = sup.ownerPID
	} else {
		owner, pw, err = startGroupOwnerFn()
		if err != nil {
			return 0, nil, errors.Join(errGroupOwnerUnavailable, err)
		}
		ownerPID = owner.Process.Pid
	}
	attr.Setpgid = true
	attr.Pgid = ownerPID
	cmd.SysProcAttr = &attr
	if beforeStart != nil {
		beforeStart(ownerPID)
	}
	pipes, err := startGroupCommand(cmd)
	if err != nil {
		cmd.SysProcAttr = originalAttr
		if sup != nil {
			sup.disarmAndWait()
		} else {
			if pw != nil {
				_ = pw.Close()
			}
			_ = killGroup(ownerPID)
			_ = owner.Wait()
		}
		return 0, nil, err
	}
	// In unsupervised mode, closing pw lets owner exit and stay an unreaped
	// zombie owned by this process until waitFn reaps it. In supervised mode,
	// the supervisor directly parents the owner so ownerPID stays kernel-pinned
	// across parent SIGKILL, owner SIGKILL, and owner SIGSTOP.
	if pw != nil {
		_ = pw.Close()
	}
	if sup != nil && validatedDir != "" {
		supervisedCleanups.Store(cmd, sup)
	}
	copies := pipes.copy()
	var once sync.Once
	var waitErr error
	waitFn := func(beforeReap func()) error {
		once.Do(func() {
			observed := waitForGroupLeaderExitFn(cmd.Process.Pid)
			if observed {
				_ = killGroup(ownerPID)
			}
			// Our pipe copiers run independently of cmd.Wait. On the fallback
			// path, the unreaped owner still pins the PGID after cmd.Wait reaps
			// the helper, so we can close inherited pipes by killing the group.
			waitErr = cmd.Wait()
			if !observed {
				_ = killGroup(ownerPID)
			}
			if copyErr := pipes.wait(copies, cmd.WaitDelay); waitErr == nil {
				waitErr = copyErr
			}
			// Close cancellation on the owned PGID before reaping the owner
			// allows ownerPID to be recycled.
			if beforeReap != nil {
				beforeReap()
			}
			if sup != nil {
				// Disarm PGID signaling and reap the supervisor's direct owner
				// child. Pipe FIFO ordering guarantees the supervisor observes
				// "reaped" before any subsequent EOF.
				sup.markGroupReaped()
				if validatedDir != "" {
					supervisedCleanups.Delete(cmd)
				}
				sup.disarmIfNotDetached()
			} else {
				_ = owner.Wait()
			}
		})
		return waitErr
	}
	return ownerPID, waitFn, nil
}

// RunInProcessGroup runs a media helper in a private process group. The group
// is always anchored by a separate unreaped owner so
// cancellation and teardown can kill descendants safely without risking a
// recycled PID, and so group ownership never depends on a runtime exit
// observer. If that owner cannot be established, the helper is not started.
func RunInProcessGroup(cmd *exec.Cmd) error {
	if cmd == nil {
		return errors.New("nil subprocess")
	}
	var mu sync.Mutex
	var ownerPGID int
	var killed, reaping bool
	killGroup := func(pgid int) error {
		mu.Lock()
		defer mu.Unlock()
		if reaping {
			return os.ErrProcessDone
		}
		if killed {
			return nil
		}
		err := killProcessGroupFn(pgid)
		killed = err == nil || errors.Is(err, syscall.ESRCH)
		return err
	}
	origCancel := cmd.Cancel
	if origCancel != nil {
		cmd.Cancel = func() error {
			if cmd.Process == nil || cmd.Process.Pid <= 0 {
				return nil
			}
			cancelErr := origCancel()
			if errors.Is(cancelErr, os.ErrProcessDone) {
				return cancelErr
			}
			groupErr := killGroup(ownerPGID)
			if errors.Is(groupErr, os.ErrProcessDone) {
				if cancelErr != nil {
					return cancelErr
				}
				return cmd.Process.Kill()
			}
			if groupErr != nil && !errors.Is(groupErr, syscall.ESRCH) {
				// Keep the direct-child fallback if group signaling fails.
				if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
					return errors.Join(cancelErr, err)
				}
			}
			return cancelErr
		}
	}
	_, waitFn, err := startInOwnedProcessGroup(cmd, func(pgid int) {
		ownerPGID = pgid
	}, killGroup)
	if err != nil {
		cmd.Cancel = origCancel
		return err
	}
	return waitFn(func() {
		mu.Lock()
		reaping = true
		mu.Unlock()
	})
}

// WaitInProcessGroup stops descendants in cmd's private process group once the
// group leader exits (while pid is still unreaped and cannot be recycled),
// before cmd.Wait joins os/exec pipe copiers and reaps the child. If leader
// exit cannot be observed without reaping, it falls back to cmd.Wait without
// signaling a reaped PID. Commands started through StartInProcessGroup never
// reach that fallback: they carry an unreaped owner as their PGID and their
// wait function tears the group down itself. Callers that start a grouped
// command directly should prefer StartInProcessGroup, which guarantees that
// ownership at start time.
func WaitInProcessGroup(cmd *exec.Cmd) error {
	return WaitInProcessGroupBeforeWait(cmd, nil)
}

// WaitInProcessGroupBeforeWait is WaitInProcessGroup with beforeWait invoked
// after the process-group teardown and immediately before cmd.Wait reaps the
// leader. A caller whose cancellation callback signals the process group uses
// it to close the window in which os/exec could cancel after the leader was
// reaped and signal a recycled process-group ID.
func WaitInProcessGroupBeforeWait(cmd *exec.Cmd, beforeWait func()) error {
	if cmd == nil {
		return errors.New("nil subprocess")
	}
	// Wait already reaped the leader. Observing or signaling the process group
	// now could reach a recycled PID, so report the duplicate call through
	// cmd.Wait without touching the group.
	if cmd.ProcessState != nil {
		return cmd.Wait()
	}
	if cmd.Process != nil && cmd.Process.Pid > 0 &&
		cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid && cmd.SysProcAttr.Pgid == 0 {
		pid := cmd.Process.Pid
		if waitForGroupLeaderExitFn(pid) {
			_ = killProcessGroupFn(pid)
		}
	}
	if beforeWait != nil {
		beforeWait()
	}
	return cmd.Wait()
}

// ProcessIsAlive reports whether pid may still be running.
func ProcessIsAlive(pid int) bool {
	return pid > 0 && syscall.Kill(pid, 0) != syscall.ESRCH
}
