"""Foreground VM ownership for environments that kill detached jobs.

Only the supervising Python process manages its own child process group; no
stale PID files and no daemon are needed.
"""
import contextlib
import fcntl
import os
from pathlib import Path
import signal
import stat
import threading
import re
import subprocess
import time


class SupervisorInterrupted(BaseException):
    """An owner/supervisor cancellation must not be swallowed by a smoke check."""


class CycleDeadlineExceeded(BaseException):
    """A whole-cycle deadline, not a single assertion timeout."""


@contextlib.contextmanager
def exclusive_board(path):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    with path.open('a+b') as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise RuntimeError(f'Another lab cycle owns {path.stem}') from exc
        try:
            yield
        finally:
            fcntl.flock(handle, fcntl.LOCK_UN)


def board_locked(path):
    """Report ownership without treating another process's lock as a VM PID."""
    if not path.exists():
        return False
    with path.open('rb') as handle:
        try:
            fcntl.flock(handle, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return True
        fcntl.flock(handle, fcntl.LOCK_UN)
        return False


# All LAB directories under the same OS user share unit names and ports.
# HOME, XDG_RUNTIME_DIR, and cwd may differ between independent sessions.
# The deterministic, private UID-scoped /tmp namespace is common to clients
# on this host. Never follow symlinks or accept another owner's files.
_PROFILE_LOCKS = threading.local()


def coordination_path():
    return Path('/tmp')/f'gpt-tainer-kuyase-{os.getuid()}'


@contextlib.contextmanager
def _profile_lock_file(board):
    if not re.fullmatch(r'[A-Za-z0-9_-]+', board):
        raise ValueError('Invalid profile lock name')
    root = coordination_path()
    try:
        root.mkdir(mode=0o700)
    except FileExistsError:
        pass
    try:
        directory = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC)
    except OSError as exc:
        raise RuntimeError('Unsafe per-user Kuyase coordination directory') from exc
    try:
        info = os.fstat(directory)
        if info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o700:
            raise RuntimeError('Unsafe owner or permissions on per-user Kuyase coordination directory')
        try:
            fd = os.open(f'{board}.lock', os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW | os.O_CLOEXEC,
                         0o600, dir_fd=directory)
        except OSError as exc:
            raise RuntimeError('Unsafe per-user Kuyase profile lock') from exc
        try:
            info = os.fstat(fd)
            if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid()
                    or stat.S_IMODE(info.st_mode) != 0o600 or info.st_nlink != 1):
                raise RuntimeError('Unsafe type, owner or permissions on per-user Kuyase profile lock')
            yield fd
        finally:
            os.close(fd)
    finally:
        os.close(directory)


def _owned_profiles():
    # Do not mistake fork-inherited Python bookkeeping for lock ownership.
    if getattr(_PROFILE_LOCKS, 'pid', None) != os.getpid():
        _PROFILE_LOCKS.pid = os.getpid()
        _PROFILE_LOCKS.boards = set()
    return _PROFILE_LOCKS.boards


def profile_owned(board):
    return board in _owned_profiles()


@contextlib.contextmanager
def profile_operation(board):
    """One host-wide operation per UID/profile, reentrant in the owner thread."""
    owned = _owned_profiles()
    if board in owned:
        yield
        return
    with _profile_lock_file(board) as fd:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as exc:
            raise RuntimeError(f'Another lab cycle owns global profile {board}') from exc
        owned.add(board)
        try:
            yield
        finally:
            owned.remove(board)
            fcntl.flock(fd, fcntl.LOCK_UN)


def global_profile_locked(board):
    if profile_owned(board):
        return True
    with _profile_lock_file(board) as fd:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            return True
        fcntl.flock(fd, fcntl.LOCK_UN)
        return False


class ForegroundVM:
    def __init__(self, command, cwd, log_path, env):
        self.command = list(map(str, command))
        self.cwd = cwd
        self.log_path = Path(log_path)
        self.env = env
        self.process = None
        self.closed = False

    @property
    def running(self):
        return self.process is not None and self.process.poll() is None

    def start(self):
        if self.process is not None:
            raise RuntimeError('VM supervisor already started')
        self.log_path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        fd = os.open(self.log_path, os.O_CREAT | os.O_TRUNC | os.O_WRONLY, 0o600)
        with os.fdopen(fd, 'wb') as log:
            self.process = subprocess.Popen(self.command, cwd=self.cwd, env=self.env,
                                            stdin=subprocess.DEVNULL, stdout=log,
                                            stderr=subprocess.STDOUT, start_new_session=True)

    def tail(self, limit=65536):
        if not self.log_path.exists():
            return ''
        with self.log_path.open('rb') as log:
            log.seek(max(0, self.log_path.stat().st_size-limit))
            return log.read().decode('utf-8', errors='replace')

    def wait_ready(self, marker, timeout=200, interval=.25, failure_check=None):
        deadline = time.monotonic()+timeout
        token = marker.encode()
        overlap = b''
        with self.log_path.open('rb') as log:
            while time.monotonic() < deadline:
                if failure_check is not None:
                    error = failure_check()
                    if error:
                        raise RuntimeError(error)
                if not self.running:
                    raise RuntimeError(f'VM exited ({self.process.returncode}): {self.tail()}')
                while chunk := log.read(65536):
                    data = overlap+chunk
                    if token in data:
                        return
                    overlap = data[-max(1, len(token)-1):]
                time.sleep(interval)
        raise RuntimeError(f'Boot timeout: {marker}: {self.tail()}')

    def close(self, grace=15):
        if self.process is None or self.closed:
            return
        p = self.process
        old_mask = signal.pthread_sigmask(signal.SIG_BLOCK, {signal.SIGTERM, signal.SIGHUP, signal.SIGINT, signal.SIGALRM})
        try:
            try:
                try:
                    os.killpg(p.pid, signal.SIGTERM)
                except ProcessLookupError:
                    pass
                try:
                    p.wait(timeout=grace)
                except subprocess.TimeoutExpired:
                    pass
            finally:
                try:
                    os.killpg(p.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                p.wait(timeout=5)
                self.closed = True
        finally:
            signal.pthread_sigmask(signal.SIG_SETMASK, old_mask)


@contextlib.contextmanager
def cleanup_signals():
    def interrupted(signum, _frame):
        raise SupervisorInterrupted(f'Lab interrupted by signal {signum}')
    tracked = [signal.SIGTERM, signal.SIGHUP]
    old = {sig: signal.signal(sig, interrupted) for sig in tracked}
    try:
        yield
    finally:
        for sig, previous in old.items():
            signal.signal(sig, previous)


@contextlib.contextmanager
def cycle_deadline(seconds):
    def expired(_signum, _frame):
        raise CycleDeadlineExceeded(f'Foreground cycle exceeded {seconds} seconds')
    previous = signal.signal(signal.SIGALRM, expired)
    old_timer = signal.setitimer(signal.ITIMER_REAL, seconds)
    try:
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, *old_timer)
        signal.signal(signal.SIGALRM, previous)
