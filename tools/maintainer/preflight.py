"""Probe the Kuyase host without importing images or reading credentials."""
import argparse
import json
import os
from pathlib import Path
import secrets
import shutil
import socket
import subprocess
import sys
import tarfile
import tempfile

TOOLS = ('qemu-system-aarch64', 'adb', 'mkfs.ext4', 'debugfs', 'e2fsck',
         'tar', 'zstd', 'ffmpeg')
SYSTEMD_TOOLS = ('systemd-run', 'systemctl')


def works(*args):
    try:
        return subprocess.run(args, timeout=15, stdin=subprocess.DEVNULL,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0
    except (OSError, subprocess.TimeoutExpired):
        return False


def tcp_loopback():
    try:
        with socket.socket() as listener:
            listener.bind(('127.0.0.1', 0))
            listener.listen(1)
            listener.settimeout(3)
            with socket.create_connection(listener.getsockname(), timeout=3) as client:
                with listener.accept()[0] as peer:
                    peer.settimeout(3)
                    client.sendall(b'probe')
                    return peer.recv(5) == b'probe'
    except OSError:
        return False


def process_session():
    try:
        code = 'import os, sys; sys.exit(0 if os.getpid() == os.getsid(0) == os.getpgrp() else 1)'
        return subprocess.run([sys.executable, '-c', code], start_new_session=True, timeout=15,
                              stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                              stderr=subprocess.DEVNULL).returncode == 0
    except (OSError, subprocess.TimeoutExpired):
        return False


def probe(home, mark=False, verify=None, backend='systemd'):
    if backend not in ('systemd', 'process'):
        raise ValueError('Unknown backend')
    tools = TOOLS + SYSTEMD_TOOLS if backend == 'systemd' else TOOLS
    checks = {
        'backend': backend,
        'linux': sys.platform == 'linux',
        'python': sys.version_info >= (3, 11) and hasattr(tarfile, 'data_filter'),
        'missing': [tool for tool in tools if not shutil.which(tool)],
        'qemu': works('qemu-system-aarch64', '--version'),
        'user_service': works('systemd-run', '--user', '--wait', '--collect', 'true') if backend == 'systemd' else None,
        'tcp_loopback': tcp_loopback() if backend == 'process' else None,
        'process_session': process_session() if backend == 'process' else None,
        'writable': False,
    }
    try:
        home.mkdir(mode=0o700, parents=True, exist_ok=True)
        with tempfile.TemporaryFile(dir=home) as tmp:
            tmp.write(b'probe')
            tmp.flush()
        checks['free_mib'] = shutil.disk_usage(home).free // (1024 * 1024)
        checks['writable'] = True
        if mark:
            marker = secrets.token_hex(16)
            (home / ('.probe-' + marker)).touch(mode=0o600, exist_ok=False)
            checks['marker'] = marker
        if verify is not None:
            marker_file = home / ('.probe-' + verify)
            checks['marker_found'] = marker_file.is_file() and not marker_file.is_symlink()
    except OSError as exc:
        checks['storage_error'] = type(exc).__name__
    checks['ready_for_bootstrap'] = (
        all(checks[k] for k in ('linux', 'python', 'qemu', 'writable'))
        and (checks['user_service'] is True if backend == 'systemd' else
             checks['tcp_loopback'] is True and checks['process_session'] is True)
        and not checks['missing'] and 'storage_error' not in checks
        and checks.get('marker_found', True))
    return checks


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--backend', choices=['systemd', 'process'], default='systemd')
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--mark', action='store_true')
    mode.add_argument('--verify')
    args = parser.parse_args()
    if args.verify is not None and (len(args.verify) != 32 or
                                    not set(args.verify) <= set('0123456789abcdef')):
        parser.error('Expected 32 lowercase hex characters')
    default = Path(__file__).resolve().parents[2] / '.build/kuyase-lab'
    result = probe(Path(os.environ.get('YTM_KUYASE_HOME', default)), args.mark, args.verify, args.backend)
    print(json.dumps(result, indent=2))
    sys.exit(0 if result['ready_for_bootstrap'] else 1)
