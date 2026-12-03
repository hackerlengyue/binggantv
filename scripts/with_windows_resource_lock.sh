#!/usr/bin/env bash
#
# with_windows_resource_lock.sh — run a command while holding the lock that
# serializes the Windows resource object.
#
# scripts/package_windows.ps1 writes rsrc_windows_<arch>.syso into the module
# root while it builds, and `go build` for windows picks that object up. A
# parallel `make -j build-all package-windows` must therefore not compile the
# windows target while the packager writes it.
#
# Both sides lock the SAME fixed repo-root file, build/windows-resource.lock,
# independent of BUILD_DIR, with an OS kernel file lock: flock when available,
# otherwise fcntl.flock through python3 or perl. The kernel ties the lock to the
# process that holds the descriptor and releases it when that process exits, so
# a crashed run can never leave a stale lock behind, and no age-based recovery
# ever deletes a lock another caller just acquired.
#
# Usage: ./scripts/with_windows_resource_lock.sh <command> [args...]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
lock="${WINDOWS_RESOURCE_LOCK:-$ROOT/build/windows-resource.lock}"
mkdir -p "$(dirname "$lock")"

timeout_seconds=600

if command -v flock >/dev/null 2>&1; then
	# util-linux flock: fd 9 stays open, and inherited by the command, until
	# this shell exits; the kernel drops the lock at that point.
	#
	# Opening the lock file itself can fail while a Windows packager holds it
	# without sharing (FileShare.None): retry transient open errors, fail
	# promptly on permanent errors (such as a directory path or non-directory
	# parent), and share a single deadline across open and lock acquisition.
	deadline=$((SECONDS + timeout_seconds))
	if [[ -d "$lock" ]]; then
		printf 'cannot open %s for locking: Is a directory\n' "$lock" >&2
		exit 1
	fi
	while ! { exec 9>>"$lock"; } 2>/dev/null; do
		if [[ -d "$lock" ]]; then
			printf 'cannot open %s for locking: Is a directory\n' "$lock" >&2
			exit 1
		fi
		open_err="$(LC_ALL=C sh -c ': >>"$1"' _ "$lock" 2>&1 || true)"
		case "$open_err" in
		"" | *"Permission denied"* | *"Device or resource busy"* | *"Resource temporarily unavailable"* | *"Text file busy"* | *"No such file or directory"*)
			;;
		*)
			printf 'cannot open %s for locking: %s\n' "$lock" "$open_err" >&2
			exit 1
			;;
		esac
		if (( SECONDS >= deadline )); then
			printf 'timed out opening %s for locking%s\n' "$lock" "${open_err:+ ($open_err)}" >&2
			exit 1
		fi
		sleep 0.2
	done
	remaining=$((deadline - SECONDS))
	if (( remaining <= 0 )); then
		if ! flock -n 9; then
			printf 'timed out waiting for %s\n' "$lock" >&2
			exit 1
		fi
	elif ! flock -w "$remaining" 9; then
		printf 'timed out waiting for %s\n' "$lock" >&2
		exit 1
	fi
	status=0
	"$@" || status=$?
	exit "$status"
fi

if command -v python3 >/dev/null 2>&1 && python3 -c 'import fcntl' >/dev/null 2>&1; then
	# fcntl.flock travels across exec, so the command itself holds the lock
	# and the kernel releases it when the command exits. Both the open and the
	# lock retry: a Windows holder that opened the file without sharing fails
	# the open with EACCES until it exits.
	exec python3 -c '
import errno, fcntl, os, sys, time
path, command = sys.argv[1], sys.argv[2:]
deadline = time.time() + 600
retry_errnos = (errno.EACCES, errno.EAGAIN, errno.EWOULDBLOCK, errno.EBUSY, errno.EPERM, errno.ENOENT)
fd = -1
while True:
    if fd < 0:
        try:
            fd = os.open(path, os.O_RDWR | os.O_CREAT, 0o644)
        except OSError as e:
            if e.errno not in retry_errnos:
                raise
    if fd >= 0:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            break
        except OSError as e:
            if e.errno not in retry_errnos:
                raise
    if time.time() >= deadline:
        sys.stderr.write("timed out waiting for %s\n" % path)
        sys.exit(1)
    time.sleep(0.5)
fcntl.fcntl(fd, fcntl.F_SETFD, 0)
os.execvp(command[0], command)
' "$lock" "$@"
fi

if command -v perl >/dev/null 2>&1; then
	# Windows file sharing violations surface on sysopen, not on flock: a holder
	# that opened the lock with FileShare.None makes even opening the file fail
	# with EACCES until it exits. Keep the open and the lock inside the deadline
	# loop, and close every descriptor that did not acquire the lock.
	exec perl -e '
use Fcntl qw(:flock :DEFAULT);
use Errno qw(EACCES ENOENT EBUSY EPERM);
my ($path, @command) = @ARGV;
$^F = 10000;
my $deadline = time + 600;
my $handle;
my $open_error = "";
while (1) {
    if (!sysopen($handle, $path, O_RDWR | O_CREAT)) {
        $open_error = "$!";
        my $errno = 0 + $!;
        if ($errno != EACCES && $errno != ENOENT && $errno != EBUSY && $errno != EPERM) {
            die "cannot open $path: $open_error\n";
        }
    } else {
        $open_error = "";
        last if flock($handle, LOCK_EX | LOCK_NB);
        close($handle);
    }
    if (time >= $deadline) {
        print STDERR "timed out waiting for $path";
        print STDERR " ($open_error)" if $open_error ne "";
        print STDERR "\n";
        exit 1;
    }
    select(undef, undef, undef, 0.5);
}
exec @command;
die "cannot run @command: $!\n";
' "$lock" "$@"
fi

printf 'error: need flock, python3, or perl to lock %s\n' "$lock" >&2
exit 1
