"""Probe the Kuyase host without importing images or reading credentials."""
import argparse
import json
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tarfile
import tempfile

TOOLS = ('qemu-system-aarch64', 'adb', 'mkfs.ext4', 'debugfs', 'e2fsck',
         'systemd-run', 'systemctl', 'tar', 'zstd', 'ffmpeg')


def works(*args):
    try:
        return subprocess.run(args, timeout=15, stdin=subprocess.DEVNULL,
                              stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode == 0
    except (OSError, subprocess.TimeoutExpired):
        return False


def probe(home, mark=False, verify=None):
    checks = {
        'linux': sys.platform == 'linux',
        'python': sys.version_info >= (3, 11) and hasattr(tarfile, 'data_filter'),
        'missing': [tool for tool in TOOLS if not shutil.which(tool)],
        'qemu': works('qemu-system-aarch64', '--version'),
        'user_service': works('systemd-run', '--user', '--wait', '--collect', 'true'),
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
        all(checks[k] for k in ('linux', 'python', 'qemu', 'user_service', 'writable'))
        and not checks['missing'] and 'storage_error' not in checks
        and checks.get('marker_found', True))
    return checks


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument('--mark', action='store_true')
    mode.add_argument('--verify')
    args = parser.parse_args()
    if args.verify is not None and (len(args.verify) != 32 or
                                    not set(args.verify) <= set('0123456789abcdef')):
        parser.error('Expected 32 lowercase hex characters')
    default = Path(__file__).resolve().parents[2] / '.build/kuyase-lab'
    result = probe(Path(os.environ.get('YTM_KUYASE_HOME', default)), args.mark, args.verify)
    print(json.dumps(result, indent=2))
    sys.exit(0 if result['ready_for_bootstrap'] else 1)
