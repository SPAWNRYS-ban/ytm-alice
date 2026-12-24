#!/usr/bin/env python3
"""Local Kuyase instances, with isolated /data and loopback-only ports."""
import argparse
import contextlib
import fcntl
import hashlib
import json
import socket
import struct
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time
import urllib.request
import uuid

from process_backend import (CycleDeadlineExceeded, ForegroundVM, SupervisorInterrupted,
                             board_locked, cleanup_signals, cycle_deadline, exclusive_board,
                             global_profile_locked, profile_operation, profile_owned)

REPO = Path(__file__).resolve().parents[2]
LAB = Path(os.environ.get('YTM_KUYASE_HOME', REPO/'.build/kuyase-lab')).resolve()
RUNTIME = LAB/'runtime'
MODELS = json.loads(Path(__file__).with_name('models.json').read_text())
VERSION = '1.4.0'
BASE = f'https://github.com/vypivshiy/kuyase/releases/download/{VERSION}'
APP = '/data/ytm-lab'
ENV = f'YTM_ALICE_DATA={APP}/data YAM_ROOT={APP} YTM_ALICE_CAST=0'
BACKEND = os.environ.get('YTM_KUYASE_BACKEND', 'systemd')
PROCESSES = {}
PROCESS_LEASES = {}


def kuyase_command(*args):
    loader = os.environ.get('YTM_KUYASE_LOADER')
    library_path = os.environ.get('YTM_KUYASE_LIB_PATH')
    if bool(loader) != bool(library_path):
        raise RuntimeError('Set both YTM_KUYASE_LOADER and YTM_KUYASE_LIB_PATH or neither')
    prefix = [loader, '--library-path', library_path] if loader else []
    return [*prefix, str(RUNTIME/'kuyase'), *args]


def emulator_env():
    # A narrow environment: no host proxy credentials or personal tokens.
    env = {name: os.environ[name] for name in
           ('PATH', 'HOME', 'LANG', 'LC_ALL', 'TMPDIR', 'TZ', 'ADB_SERVER_SOCKET', 'LD_LIBRARY_PATH')
           if name in os.environ}
    env.update(KUYASE_SMP='2', KUYASE_MEM='512M', KUYASE_BIND_ALL='0', KUYASE_LAN_TAP='')
    return env


def claim_backend():
    """Prevent a local systemd process and a cloud cycle sharing one disk."""
    LAB.mkdir(mode=0o700, parents=True, exist_ok=True)
    marker = LAB/'.backend'
    with exclusive_board(LAB/'.backend-claim.lock'):
        if marker.exists():
            selected = marker.read_text().strip()
            if selected != BACKEND:
                raise RuntimeError(f'Lab directory belongs to {selected}; choose a separate YTM_KUYASE_HOME for {BACKEND}')
        else:
            if BACKEND == 'process' and any((RUNTIME/'work').glob('*.ext4')):
                raise RuntimeError('Existing unmarked images; use a new YTM_KUYASE_HOME for process mode')
            with marker.open('x') as out:
                out.write(BACKEND+'\n')


def run(*args, **kw):
    if BACKEND == 'process':
        kw.setdefault('timeout', 300)
    return subprocess.run(list(map(str, args)), check=True, **kw)


def capture(*args, **kw):
    if BACKEND == 'process':
        kw.setdefault('timeout', 300)
    return subprocess.check_output(list(map(str, args)), text=True, **kw).strip()


def download_public(url, target):
    if BACKEND != 'process':
        urllib.request.urlretrieve(url, target)
        return
    deadline = time.monotonic()+180
    try:
        with urllib.request.urlopen(url, timeout=30) as src, open(target, 'wb') as dest:
            while chunk := src.read(65536):
                if time.monotonic() > deadline:
                    raise TimeoutError('Public download exceeded 180 seconds')
                dest.write(chunk)
    except BaseException:
        Path(target).unlink(missing_ok=True)
        raise


def unit(board):
    return f'ytm-kuyase-{board}.service'


def systemd_view(board):
    """Authoritative service identity; never infer ownership from a LAB receipt."""
    try:
        result = subprocess.run(['systemctl', '--user', 'show', unit(board), '--no-pager',
                                 '-p', 'LoadState', '-p', 'ActiveState', '-p', 'WorkingDirectory', '-p', 'InvocationID'],
                                capture_output=True, text=True, timeout=15)
    except (OSError, subprocess.SubprocessError):
        return {'status': 'unavailable', 'active': False, 'invocation_id': None}
    values = {}
    for line in result.stdout.splitlines():
        key, sep, value = line.partition('=')
        if sep:
            if key in values:
                return {'status': 'unknown', 'active': False, 'invocation_id': None}
            values[key] = value
    state, load = values.get('ActiveState'), values.get('LoadState')
    if state == 'inactive' and load == 'not-found':
        # systemctl may return nonzero for a missing transient unit, but only
        # trust an explicit manager reply with both properties.
        return {'status': 'inactive', 'active': False, 'invocation_id': None}
    if result.returncode != 0 or not state or not load:
        return {'status': 'unavailable', 'active': False, 'invocation_id': None}
    if state not in ('inactive', 'failed', 'active', 'activating', 'deactivating', 'reloading', 'refreshing') or load != 'loaded':
        return {'status': 'unknown', 'active': False, 'invocation_id': None}
    invocation = values.get('InvocationID', '')
    wd = values.get('WorkingDirectory', '')
    inactive = state in ('inactive', 'failed')
    if (not wd.startswith('/') or (not inactive and (len(invocation) != 32 or
            not set(invocation) <= set('0123456789abcdef') or invocation == '0'*32))):
        return {'status': 'unknown', 'active': False, 'invocation_id': None}
    # A reported alias/symlink must not be reinterpreted as the owner after
    # it has changed. Our start passes the canonical runtime directory.
    try:
        expected = RUNTIME.resolve(strict=True)
        reported = Path(wd)
        owned = RUNTIME == expected and reported == expected and reported.resolve(strict=True) == reported
    except (OSError, RuntimeError):
        owned = False
    if not owned:
        return {'status': 'foreign', 'active': False, 'invocation_id': None}
    if inactive:
        return {'status': 'inactive', 'active': False, 'invocation_id': None}
    return {'status': 'owned' if state == 'active' else 'transitioning',
            'active': state == 'active', 'invocation_id': invocation}


def require_systemd_owner(board, require_active=False, allow_transition=False, invocation=None):
    view = systemd_view(board)
    status = view['status']
    if status not in ('owned', 'inactive') and not (allow_transition and status == 'transitioning'):
        raise RuntimeError(f'Systemd profile {board}: {status}; refusing operation without verified runtime ownership')
    if require_active and status != 'owned' and not (allow_transition and status == 'transitioning'):
        raise RuntimeError(f'Systemd profile {board}: not running in this LAB')
    if invocation is not None and view['invocation_id'] != invocation:
        raise RuntimeError(f'Systemd invocation changed for {board}; refusing operation')
    return view


def owns_process_vm(board):
    vm = PROCESSES.get(board)
    if vm is None:
        return False
    try:
        return Path(vm.cwd) == RUNTIME and RUNTIME.resolve(strict=True) == RUNTIME
    except (OSError, RuntimeError):
        return False


def active(board):
    if BACKEND == 'process':
        return owns_process_vm(board) and PROCESSES[board].running
    return systemd_view(board)['active']


def ensure_process_profile_available(board):
    # A process lab does not require a working user manager. If a manager is
    # reachable, never launch a process backend over a live systemd unit.
    view = systemd_view(board)
    if view['status'] in ('owned', 'foreign', 'transitioning', 'unknown'):
        raise RuntimeError(f'Systemd profile {board}: {view["status"]}; refusing process launch')


def check_profile_ports(board):
    for port in (adb_port(board), 18090+MODELS[board]['offset'], 18091+MODELS[board]['offset']):
        try:
            with socket.socket() as test:
                test.bind(('127.0.0.1', port))
        except OSError as exc:
            raise RuntimeError(f'Host port {port} is already occupied') from exc


def adb_port(board):
    return 15555+MODELS[board]['offset']


def adb(board, *args, **kw):
    with profile_operation(board):
        return _adb(board, *args, **kw)


def _adb(board, *args, **kw):
    endpoint = f'127.0.0.1:{adb_port(board)}'
    opts = {}
    if BACKEND == 'process':
        if not os.environ.get('ADB_SERVER_SOCKET', '').startswith('tcp:127.0.0.1:'):
            raise RuntimeError('Process backend requires an isolated loopback ADB server')
        if not active(board):
            raise RuntimeError('Process backend has no owned running VM')
        opts['env'] = emulator_env()
        invocation = None
    else:
        invocation = require_systemd_owner(board, require_active=True)['invocation_id']
    state = subprocess.run(['adb', '-s', endpoint, 'get-state'], capture_output=True, text=True, timeout=10, **opts)
    if state.returncode != 0 or state.stdout.strip() != 'device':
        if BACKEND == 'systemd':
            require_systemd_owner(board, require_active=True, invocation=invocation)
        # The host ADB server may retain an offline transport after a VM reboot.
        subprocess.run(['adb', 'disconnect', endpoint], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10, **opts)
        if BACKEND == 'systemd':
            require_systemd_owner(board, require_active=True, invocation=invocation)
        run('adb', 'connect', endpoint, stdout=subprocess.DEVNULL, timeout=15, **opts)
        if BACKEND == 'systemd':
            require_systemd_owner(board, require_active=True, invocation=invocation)
        run('adb', '-s', endpoint, 'wait-for-device', timeout=20, **opts)
    if BACKEND == 'systemd':
        require_systemd_owner(board, require_active=True, invocation=invocation)
    output = capture('adb', '-s', endpoint, *args, **kw, **opts)
    if BACKEND == 'systemd':
        require_systemd_owner(board, require_active=True, invocation=invocation)
    return output


def shell(board, command, **kw):
    # Old firmware adbd lacks shell_v2 and otherwise hides guest exit codes.
    wrapped = '(\n'+command+'\n); __ytm_rc=$?; printf \"\\n__YTM_LAB_EXIT=%d\\n\" \"$__ytm_rc\"'
    flags = ('-x',) if BACKEND == 'process' else ()
    output = adb(board, 'shell', *flags, wrapped, **kw)
    clean, marker, code = output.rpartition('__YTM_LAB_EXIT=')
    if not marker or code.strip() != '0':
        raise RuntimeError(f'Guest command failed ({code.strip() if marker else "no exit marker"}): {clean.strip()}')
    return clean.strip()


def bootstrap():
    dependencies = ['qemu-system-aarch64', 'adb', 'mkfs.ext4', 'debugfs', 'e2fsck']
    if BACKEND == 'systemd':
        dependencies.append('systemd-run')
    for name in dependencies:
        if not shutil.which(name):
            raise RuntimeError(f'Missing dependency: {name}')
    downloads = LAB/'downloads'
    downloads.mkdir(parents=True, exist_ok=True)
    for name in ('SHA256SUMS.txt', 'kuyase-linux64-portable.tar.gz', 'kuyase-kernel-arm64.img'):
        path = downloads/name
        if not path.exists():
            print('Download:', name, flush=True)
            download_public(BASE+'/'+name, path.with_suffix(path.suffix+'.part'))
            path.with_suffix(path.suffix+'.part').replace(path)
    sums = dict((line.split()[1], line.split()[0]) for line in (downloads/'SHA256SUMS.txt').read_text().splitlines())
    for name in ('kuyase-linux64-portable.tar.gz', 'kuyase-kernel-arm64.img'):
        actual = hashlib.file_digest((downloads/name).open('rb'), 'sha256').hexdigest()
        if actual != sums[name]:
            raise RuntimeError(f'Checksum mismatch: {name}')
    RUNTIME.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=LAB) as staging:
        with tarfile.open(downloads/'kuyase-linux64-portable.tar.gz') as archive:
            archive.extractall(staging, filter='data')
        for source in Path(staging).rglob('*'):
            target = RUNTIME/source.relative_to(staging)
            if source.is_dir():
                target.mkdir(parents=True, exist_ok=True)
            else:
                temp = target.with_name(target.name+'.new')
                shutil.copy2(source, temp)
                temp.replace(target)
    (RUNTIME/'work').mkdir(exist_ok=True)
    (LAB/'reports').mkdir(exist_ok=True)
    print('Kuyase', VERSION, 'ready:', RUNTIME)


def import_image(board, path):
    if BACKEND == 'systemd':
        if profile_owned(board):
            require_systemd_owner(board)
            return _import_image(board, path)
        with systemd_operation(board):
            return _import_image(board, path)
    with profile_operation(board):
        ensure_process_profile_available(board)
        return _import_image(board, path)


def _import_image(board, path):
    if active(board):
        raise RuntimeError(f'Stop {board} before importing an image')
    destination = RUNTIME/'work'/f'{board}-system.ext4'
    if destination.exists():
        raise RuntimeError(f'Image already exists: {destination}')
    def copy_sparse(source, target):
        while block := source.read(1024*1024):
            if block.count(0) == len(block):
                target.seek(len(block), 1)
            else:
                target.write(block)
        target.truncate()

    fd, temporary = tempfile.mkstemp(prefix=f'{board}-system-', suffix='.part', dir=destination.parent)
    temp = Path(temporary)
    try:
        with os.fdopen(fd, 'wb') as target:
            if path.suffix == '.ext4':
                with path.open('rb') as source:
                    copy_sparse(source, target)
            else:
                with tarfile.open(path) as archive:
                    members = [m for m in archive if m.isfile() and m.name.endswith('.ext4') and 'data' not in Path(m.name).name]
                    if len(members) != 1:
                        raise RuntimeError('Expected exactly one system .ext4. For raw dumps use kuyase prepare first.')
                    with archive.extractfile(members[0]) as source:
                        copy_sparse(source, target)
        result = subprocess.run(['e2fsck', '-fn', str(temp)], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, timeout=180)
        if result.returncode != 0:
            raise RuntimeError('Invalid ext4 image: '+result.stdout[-2000:])
        with path.open('rb') as source:
            sha = hashlib.file_digest(source, 'sha256').hexdigest()
        with temp.open('rb') as source:
            system_sha = hashlib.file_digest(source, 'sha256').hexdigest()
        temp.replace(destination)
    finally:
        temp.unlink(missing_ok=True)
    manifest_path = LAB/'images.json'
    manifest = json.loads(manifest_path.read_text()) if manifest_path.exists() else {}
    manifest[board] = {'archive': str(path), 'sha256': sha, 'system_sha256': system_sha, 'source': f'https://t.me/c/4457409211/{MODELS[board]["message"]}', 'image': str(destination)}
    fd, name = tempfile.mkstemp(prefix='images-', suffix='.json', dir=LAB)
    try:
        with os.fdopen(fd, 'w') as out:
            out.write(json.dumps(manifest, ensure_ascii=False, indent=2)+'\n')
        Path(name).replace(manifest_path)
    finally:
        Path(name).unlink(missing_ok=True)
    print(destination)


def start(board, clean=False):
    if BACKEND == 'systemd':
        if profile_owned(board):
            require_systemd_owner(board)
            return _start(board, clean)
        with systemd_operation(board):
            return _start(board, clean)
    if board in PROCESSES and not owns_process_vm(board):
        raise RuntimeError(f'Another LAB owns process profile {board}')
    if profile_owned(board):
        return _start(board, clean)
    lease = profile_operation(board)
    lease.__enter__()
    try:
        result = _start(board, clean)
    except BaseException:
        lease.__exit__(*sys.exc_info())
        raise
    PROCESS_LEASES[board] = lease
    return result


def _start(board, clean=False):
    if active(board):
        print(board, 'already running')
        return
    image = RUNTIME/'work'/f'{board}-system.ext4'
    if not image.exists():
        raise RuntimeError(f'Import image first: {board}')
    command = kuyase_command('run', '--headless', '--board', board, '--mode', 'stub', '--snapshot', '--keep-alive', '--port-offset', str(MODELS[board]['offset']), '--no-persist-data' if clean else '--persist-data')
    if BACKEND == 'process':
        if RUNTIME.resolve(strict=True) != RUNTIME:
            raise RuntimeError('Process runtime path must be canonical, not a symlink')
        run('e2fsck', '-fn', image, stdout=subprocess.DEVNULL, timeout=180)
        ensure_process_profile_available(board)
        check_profile_ports(board)
        log = LAB/'logs'/f'{board}.log'
        serial_log = RUNTIME/'work'/f'{board}-serial.log'
        if serial_log.exists():
            archive = log.parent/f'{board}-serial-{time.time_ns()}.log'
            archive.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            serial_log.replace(archive)

        def qemu_failure():
            if not serial_log.exists():
                return None
            with serial_log.open('rb') as source:
                source.seek(max(0, serial_log.stat().st_size-65536))
                for line in source.read().decode(errors='replace').splitlines():
                    if line.startswith('[stderr] qemu-system-aarch64:'):
                        return 'QEMU startup failed: '+line[:500]
            return None
        vm = ForegroundVM(command, RUNTIME, log, emulator_env())
        PROCESSES[board] = vm
        try:
            vm.start()
            vm.wait_ready(f"Headless VM '{board}' READY", failure_check=qemu_failure)
            shell(board, 'test ! -x /data/ytm-lab-start.sh || sh /data/ytm-lab-start.sh', timeout=45)
            print(board, 'ready')
            return
        except BaseException:
            try:
                vm.close()
            finally:
                PROCESSES.pop(board, None)
            raise
    require_systemd_owner(board)
    if RUNTIME.resolve(strict=True) != RUNTIME:
        raise RuntimeError('Systemd runtime path must be canonical, not a symlink')
    check_profile_ports(board)
    subprocess.run(['systemctl', '--user', 'reset-failed', unit(board)], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    require_systemd_owner(board)
    run('systemd-run', '--user', '--collect', '--unit', unit(board), '--property', f'WorkingDirectory={RUNTIME.resolve(strict=True)}', '--property', 'KillMode=control-group', '--property', 'TimeoutStopSec=15', '--setenv', 'KUYASE_SMP=2', '--setenv', 'KUYASE_MEM=512M', '--setenv', 'KUYASE_BIND_ALL=0', '--setenv', 'KUYASE_LAN_TAP=', *command)
    invocation = require_systemd_owner(board, require_active=True, allow_transition=True)['invocation_id']
    deadline = time.monotonic()+200
    while time.monotonic() < deadline:
        view = require_systemd_owner(board, require_active=True, allow_transition=True, invocation=invocation)
        if not view['active']:
            time.sleep(1)
            continue
        logs = capture('journalctl', '--user', f'_SYSTEMD_INVOCATION_ID={invocation}', '-n', '8', '--no-pager', '-o', 'cat')
        if f"Headless VM '{board}' READY" in logs:
            # Firmware rootfs is a snapshot: /data hooks are persistent, but
            # stock init does not discover them. Start the lab payload here.
            shell(board, 'test ! -x /data/ytm-lab-start.sh || sh /data/ytm-lab-start.sh', timeout=45)
            print(board, 'ready')
            return
        time.sleep(1)
    raise RuntimeError('Boot timeout: '+board)


def stop(board):
    if BACKEND == 'systemd':
        if profile_owned(board):
            require_systemd_owner(board, allow_transition=True)
            return _stop(board)
        with systemd_operation(board, allow_transition=True):
            return _stop(board)
    if board in PROCESSES and not owns_process_vm(board):
        raise RuntimeError(f'Another LAB owns process profile {board}')
    with profile_operation(board):
        try:
            return _stop(board)
        finally:
            lease = PROCESS_LEASES.pop(board, None)
            if lease is not None:
                lease.__exit__(None, None, None)


def _stop(board):
    if BACKEND == 'process':
        vm = PROCESSES.get(board)
        if vm is not None:
            try:
                if vm.running:
                    shell(board, 'sync', timeout=30)
            finally:
                try:
                    vm.close()
                finally:
                    PROCESSES.pop(board, None)
        return
    view = require_systemd_owner(board, allow_transition=True)
    if view['status'] in ('owned', 'transitioning'):
        invocation = view['invocation_id']
        # QEMU termination cannot flush the guest kernel's dirty page cache.
        # Explicitly commit /data before stopping the service's process group.
        if view['active']:
            shell(board, 'sync', timeout=30)
        require_systemd_owner(board, require_active=True, allow_transition=True, invocation=invocation)
        run('systemctl', '--user', 'stop', unit(board))


def deploy(board, package):
    if BACKEND == 'systemd':
        if profile_owned(board):
            require_systemd_owner(board, require_active=True)
            return _deploy(board, package)
        with systemd_operation(board, require_active=True):
            return _deploy(board, package)
    with profile_operation(board):
        return _deploy(board, package)


def _deploy(board, package):
    if not active(board):
        raise RuntimeError('Start model first: '+board)
    payload = LAB/'payload'/board
    payload.mkdir(parents=True, exist_ok=True)
    # Package format is zstd tar. Extract only its application binaries;
    # package target compatibility and YAM lifecycle are separate tests.
    names = ['ytm-alice', 'ytm-alice-player', 'ytm-alice-resolver']
    members = set(capture('tar', '--zstd', '-tf', package).splitlines())
    native = ['ytm-alice-player-armhf', 'ytm-alice-player-arm64']
    available = [name for name in native if 'files/bin/'+name in members]
    if available and len(available) != len(native):
        raise RuntimeError('Incomplete dual-ABI player payload')
    names.extend(available)
    run('tar', '--zstd', '-xf', package, '-C', payload, *('files/bin/'+name for name in names))
    print(board, 'deploy: prepare guest directory', flush=True)
    shell(board, f'mkdir -p {APP}/bin {APP}/data; {ENV} {APP}/bin/ytm-alice daemon stop 2>/dev/null || true')
    for name in names:
        path = payload/'files/bin'/name
        print(board, 'deploy: push and verify', name, flush=True)
        adb(board, 'push', path, f'{APP}/bin/{name}.new', timeout=90)
        actual = shell(board, f'sha256sum {APP}/bin/{name}.new').split()[0]
        if actual != hashlib.file_digest(path.open('rb'), 'sha256').hexdigest():
            raise RuntimeError('Guest checksum mismatch: '+name)
    shell(board, ' && '.join(f'chmod 755 {APP}/bin/{name}.new && mv {APP}/bin/{name}.new {APP}/bin/{name}' for name in names))
    settings = json.dumps({'web_addr': ':8090', 'radio': False, 'announce_text': '', 'announce_errors': False, 'playback_led': False}, separators=(',', ':'))
    print(board, 'deploy: start app daemon', flush=True)
    print(shell(board, f'chmod 755 {APP}/bin/*; test -f {APP}/data/settings.json || printf %s {shlex.quote(settings)} > {APP}/data/settings.json; {ENV} {APP}/bin/ytm-alice daemon start', timeout=45))
    # Launch app from persistent /data after each guest boot; the base image stays clean.
    init = f'#!/bin/sh\n{ENV} {APP}/bin/ytm-alice daemon start >>/tmp/ytm-lab-boot.log 2>&1\n'
    shell(board, f'printf %s {shlex.quote(init)} > /data/ytm-lab-start.sh; chmod 755 /data/ytm-lab-start.sh; sync')
    print(shell(board, f'{ENV} {APP}/bin/ytm-alice --version'))
    print('Panel:', f'http://127.0.0.1:{18090+MODELS[board]["offset"]}')


def bridge_state(board):
    with profile_operation(board):
        return _bridge_state(board)


def _bridge_state(board):
    if BACKEND == 'systemd':
        require_systemd_owner(board, require_active=True)
    elif not active(board):
        raise RuntimeError('Process backend has no owned running VM')
    def receive(stream, count):
        data = bytearray()
        while len(data) < count:
            chunk = stream.recv(count-len(data))
            if not chunk:
                raise RuntimeError('Hardware bridge disconnected')
            data.extend(chunk)
        return data
    with socket.create_connection(('127.0.0.1', 18091+MODELS[board]['offset']), timeout=10) as stream:
        kind, length = struct.unpack('<BI', receive(stream, 5))
        if kind != 1 or length > 16*1024*1024:
            raise RuntimeError('Invalid bridge StateSnapshot')
        return json.loads(receive(stream, length))


def native_audio(board, long_playback=False):
    fixture = LAB/'tone.m4a'
    if not fixture.exists():
        run('ffmpeg', '-hide_banner', '-loglevel', 'error', '-f', 'lavfi', '-i', 'sine=frequency=440:duration=4', '-c:a', 'aac', '-b:a', '48k', '-movflags', '+faststart', '-y', fixture)
    # Repeat only the existing local diagnostic signal, not external music.
    stop_after, minimum_position = 8, 1
    if long_playback:
        longer = LAB/'tone-60s.m4a'
        if not longer.exists():
            run('ffmpeg', '-hide_banner', '-loglevel', 'error', '-stream_loop', '15', '-i', fixture,
                '-t', '60', '-c', 'copy', '-movflags', '+faststart', '-y', longer)
        fixture = longer
        stop_after, minimum_position = 55, 45001
    # Some stock images lack inetd/httpd. Use the same static helper everywhere
    # so fixture delivery is independent of firmware applets and libc versions.
    helper = LAB/'downloads/busybox-armv7l'
    helper_sha = 'cd04052b8b6885f75f50b2a280bfcbf849d8710c8e61d369c533acf307eda064'
    if not helper.exists():
        temporary = helper.with_suffix('.part')
        download_public('https://busybox.net/downloads/binaries/1.31.0-defconfig-multiarch-musl/busybox-armv7l', temporary)
        if hashlib.file_digest(temporary.open('rb'), 'sha256').hexdigest() != helper_sha:
            temporary.unlink()
            raise RuntimeError('Fixture HTTP helper checksum mismatch')
        temporary.replace(helper)
    if hashlib.file_digest(helper.open('rb'), 'sha256').hexdigest() != helper_sha:
        raise RuntimeError('Fixture HTTP helper checksum mismatch')
    shell(board, 'mkdir -p /tmp/ytm-fixture/www', timeout=15)
    adb(board, 'push', fixture, '/tmp/ytm-fixture/www/tone.m4a', timeout=20)
    adb(board, 'push', helper, '/tmp/ytm-fixture/busybox', timeout=20)
    shell(board, 'chmod 755 /tmp/ytm-fixture/busybox; setsid /tmp/ytm-fixture/busybox httpd -f -p 127.0.0.1:18884 -h /tmp/ytm-fixture/www </dev/null >/tmp/ytm-fixture/http.log 2>&1 & echo $! > /tmp/ytm-fixture/http.pid; sleep 1; kill -0 "$(cat /tmp/ytm-fixture/http.pid)"', timeout=15)
    try:
        command = f'(sleep {stop_after}; echo stop) | LD_LIBRARY_PATH=/system/vendor/quasar:/system/vendor/quasar/libs {APP}/bin/ytm-alice-player http://127.0.0.1:18884/tone.m4a'
        output = shell(board, command, timeout=stop_after+25)
        events = [json.loads(line) for line in output.splitlines() if line.startswith('{')]
        if not any(e.get('event') == 'playing' for e in events) or not any(e.get('event') == 'position' and e.get('position_ms', 0) >= minimum_position for e in events):
            raise RuntimeError('Native player did not play the AAC fixture: '+output)
        return events
    finally:
        shell(board, 'test ! -f /tmp/ytm-fixture/http.pid || kill \"$(cat /tmp/ytm-fixture/http.pid)\"; rm -f /tmp/ytm-fixture/http.pid', timeout=10)



def timestamp():
    return time.strftime('%Y-%m-%dT%H:%M:%S%z')


def atomic_text(path, data):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd, name = tempfile.mkstemp(prefix=path.name+'-', suffix='.part', dir=path.parent)
    try:
        with os.fdopen(fd, 'w') as stream:
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        Path(name).replace(path)
    finally:
        Path(name).unlink(missing_ok=True)


def atomic_json(path, value):
    atomic_text(path, json.dumps(value, ensure_ascii=False, indent=2)+'\n')


def read_json(path):
    try:
        value = json.loads(path.read_text())
        return value if isinstance(value, dict) else {}
    except (OSError, ValueError):
        return {}


def run_path(board):
    return LAB/'reports'/f'{board}-cycle.json'


def valid_sha(value):
    return isinstance(value, str) and len(value) == 64 and set(value) <= set('0123456789abcdef')


def package_sha256(package):
    if package is None:
        return None
    try:
        with Path(package).open('rb') as source:
            return hashlib.file_digest(source, 'sha256').hexdigest()
    except OSError:
        return None


def archive_previous(path, kind, board, previous=None):
    if previous is None:
        previous = read_json(path)
    if previous:
        # Never use an identifier from a report as a filesystem path.
        previous['stale'] = True
        atomic_json(LAB/'reports'/'history'/board/f'{kind}-{uuid.uuid4().hex}.json', previous)


@contextlib.contextmanager
def report_lock():
    reports = LAB/'reports'
    reports.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (reports/'.summary.lock').open('a+b') as handle:
        fcntl.flock(handle, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(handle, fcntl.LOCK_UN)


@contextlib.contextmanager
def profile_report_lock(board):
    """Serialize publications for a profile across independent processes."""
    locks = LAB/'reports'/'locks'
    locks.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (locks/f'{board}.lock').open('a+b') as handle:
        fcntl.flock(handle, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(handle, fcntl.LOCK_UN)


def latest_run_locked(board):
    """Called with report_lock; recover a pending identity after power loss."""
    record = read_json(run_path(board))
    pending = read_json(LAB/'reports'/'summary.json').get(board, {})
    if pending.get('needs_refresh') and pending.get('run_id') != record.get('run_id'):
        record = dict(pending, board=board, ok=False, status='interrupted', outcome='interrupted',
                      error='Interrupted while publishing latest run identity')
        atomic_json(run_path(board), record)
    return record


def archive_superseded(kind, record, board=None):
    """Preserve the final historical outcome without touching latest state."""
    board = board or record['board']
    if board not in MODELS:
        raise ValueError('Unknown profile for historical report')
    historical = dict(record, stale=True, superseded=True)
    ident = record.get('run_id')
    if not isinstance(ident, str) or len(ident) != 32 or not set(ident) <= set('0123456789abcdef'):
        ident = uuid.uuid4().hex
    atomic_json(LAB/'reports'/'history'/board/f'{kind}-{ident}.json', historical)


def _publish_latest_locked(record):
    board = record['board']
    summary_path = LAB/'reports'/'summary.json'
    summary = read_json(summary_path)
    # Invalidate derived results before the authoritative latest state is
    # replaced. A hard interruption cannot preserve an obsolete PASS.
    summary[board] = {'name': MODELS[board]['name'], 'run_id': record['run_id'],
                      'package_sha256': record['package_sha256'], 'backend': record['backend'],
                      'stage': record['stage'], 'outcome': record['outcome'],
                      'started_at': record.get('started_at'), 'finished_at': record.get('finished_at'),
                      'ok': False if record['ok'] is False else None,
                      'app_ok': None, 'native_audio_ok': None, 'tts_ok': None,
                      'lifecycle_ok': None, 'emulator_test_ok': None, 'checks': {},
                      'error': record.get('error'), 'cleanup_error': record.get('cleanup_error'),
                      'needs_refresh': True}
    atomic_json(summary_path, summary)
    atomic_text(LAB/'reports'/'matrix.md', '# Матрица требует обновления\n\nЗапустите lab.py report.\n')
    atomic_json(run_path(board), record)


def same_run(current, record):
    return bool(record.get('run_id') and current.get('run_id') == record.get('run_id')
                and current.get('board') == record.get('board')
                and current.get('backend') == record.get('backend'))


def publish_run(record, **updates):
    record.update(updates, updated_at=timestamp())
    record['time'] = record['updated_at']
    board = record['board']
    # All writers take locks in profile -> summary order. The matrix reader
    # takes only summary, so it cannot deadlock with a profile writer.
    with profile_report_lock(board), report_lock():
        current = latest_run_locked(board)
        if not same_run(current, record):
            archive_superseded('cycle', record)
            return False
        _publish_latest_locked(record)
        return True


def begin_run(board, package=None, kind='cycle', known_sha=None):
    record = {'run_id': uuid.uuid4().hex, 'board': board, 'backend': BACKEND,
              'kind': kind, 'package_sha256': None, 'stage': 'adb' if kind == 'cycle' else kind,
              'status': 'in_progress', 'outcome': 'in_progress', 'ok': None,
              'started_at': timestamp(), 'finished_at': None, 'error': None, 'cleanup_error': None}
    # Only begin_run is allowed to replace a different run identity. Save
    # this before hashing, boot or deployment; all later writes use CAS.
    record.update(updated_at=timestamp(), time=timestamp())
    with profile_report_lock(board), report_lock():
        previous = latest_run_locked(board)
        if BACKEND == 'systemd' and kind in ('start', 'deploy'):
            atomic_json(LAB/'reports'/f'{board}-deployment.json', {})
        _publish_latest_locked(record)
        archive_previous(run_path(board), 'cycle', board, previous=previous)
    digest = package_sha256(package) if package is not None else known_sha
    publish_run(record, package_sha256=digest if valid_sha(digest) else None)
    return record


def finish_run(record, success, failure=None, cleanup_failure=None, interrupted=False):
    ok = bool(success and not failure and not cleanup_failure and valid_sha(record.get('package_sha256')))
    outcome = 'passed' if ok else 'interrupted' if interrupted else 'failed'
    if success and not ok and not failure and not cleanup_failure:
        failure = 'Package SHA256 is not verified'
    latest = publish_run(record, ok=ok, status=outcome, outcome=outcome,
                         error=failure, cleanup_error=cleanup_failure, finished_at=timestamp())
    return ok and latest


def report_matches(record, report, board):
    return bool(record.get('run_id') and report.get('run_id') == record.get('run_id')
                and record.get('board') == board == report.get('board')
                and valid_sha(record.get('package_sha256'))
                and report.get('package_sha256') == record.get('package_sha256')
                and record.get('backend') == report.get('backend'))


def invocation_id(board):
    view = systemd_view(board)
    return view.get('invocation_id') if view['status'] == 'owned' else None


def systemd_deployment_sha(board):
    # Called inside the systemd operation lock when smoke starts. Use the same
    # publication locks as deploy receipts to avoid reading half of a change.
    with profile_report_lock(board), report_lock():
        receipt = read_json(LAB/'reports'/f'{board}-deployment.json')
        current = latest_run_locked(board)
        if current.get('kind') in ('start', 'deploy') and (
                current.get('kind') != 'deploy' or current.get('status') != 'deployed'
                or current.get('run_id') != receipt.get('run_id')):
            return None
        invocation = invocation_id(board)
        if receipt.get('board') == board and invocation and receipt.get('invocation_id') == invocation:
            digest = receipt.get('package_sha256')
            return digest if valid_sha(digest) else None
        return None


def publish_systemd_deployment(record, invocation):
    """Publish the receipt and completion only if this deploy is still latest."""
    board = record['board']
    with profile_report_lock(board), report_lock():
        current = latest_run_locked(board)
        if not same_run(current, record):
            record.update(status='interrupted', outcome='interrupted', ok=False,
                          error='Deployment superseded', finished_at=timestamp())
            archive_superseded('cycle', record)
            return False
        if (not valid_sha(record.get('package_sha256')) or current.get('package_sha256') != record['package_sha256']
                or not invocation or invocation_id(board) != invocation):
            raise RuntimeError('Systemd invocation or package identity changed or was not verified during deployment')
        atomic_json(LAB/'reports'/f'{board}-deployment.json', {
            'board': board, 'invocation_id': invocation, 'package_sha256': record['package_sha256'],
            'run_id': record['run_id'], 'time': timestamp()})
        record.update(status='deployed', outcome='not_tested', ok=None, finished_at=timestamp(),
                      updated_at=timestamp(), time=timestamp())
        _publish_latest_locked(record)
        return True


@contextlib.contextmanager
def systemd_operation(board, require_active=False, allow_transition=False):
    if profile_owned(board):
        raise RuntimeError(f'Another lab cycle owns global profile {board}')
    with profile_operation(board), exclusive_board(LAB/'locks'/f'{board}-systemd-operation.lock'):
        require_systemd_owner(board, require_active=require_active, allow_transition=allow_transition)
        yield


def systemd_start(board, clean=False):
    with systemd_operation(board):
        record = begin_run(board, kind='start')
        try:
            start(board, clean)
            if not clean:
                print(shell(board, 'test ! -x /data/ytm-lab-start.sh || /data/ytm-lab-start.sh', timeout=45))
        except BaseException as exc:
            finish_run(record, False, f'{type(exc).__name__}: {exc}', interrupted=not isinstance(exc, Exception))
            raise
        publish_run(record, status='started', outcome='not_tested', ok=None, finished_at=timestamp())


def systemd_deploy(board, package):
    with systemd_operation(board, require_active=True):
        record = begin_run(board, package, kind='deploy')
        try:
            invocation = invocation_id(board)
            if not valid_sha(record['package_sha256']):
                raise RuntimeError('Package SHA256 is not verified')
            deploy(board, package)
            if package_sha256(package) != record['package_sha256']:
                raise RuntimeError('Package changed during deployment')
            if not publish_systemd_deployment(record, invocation):
                raise RuntimeError('Deployment superseded by newer run')
        except BaseException as exc:
            finish_run(record, False, f'{type(exc).__name__}: {exc}', interrupted=not isinstance(exc, Exception))
            raise


def publish_smoke(run, report):
    """A superseded smoke remains historical, never replacing latest smoke."""
    board = run['board']
    with profile_report_lock(board), report_lock():
        current = latest_run_locked(board)
        if not same_run(current, run) or not same_run(current, report) or current.get('package_sha256') != report.get('package_sha256'):
            archive_superseded('smoke', report, board=board)
            return False
        path = LAB/'reports'/f'{board}.json'
        previous = read_json(path)
        if previous and not same_run(previous, report):
            archive_previous(path, 'smoke', board, previous=previous)
        atomic_json(path, report)
        return True


def smoke(board, long_playback=False, run=None):
    if BACKEND == 'systemd':
        if profile_owned(board):
            require_systemd_owner(board, require_active=True)
            return _smoke(board, long_playback, run)
        with systemd_operation(board, require_active=True):
            return _smoke(board, long_playback, run)
    with profile_operation(board):
        if BACKEND == 'process' and not active(board):
            raise RuntimeError('Process backend has no owned running VM')
        return _smoke(board, long_playback, run)


def _smoke(board, long_playback=False, run=None):
    standalone = run is None
    starting_invocation = invocation_id(board) if standalone and BACKEND == 'systemd' else None
    if standalone:
        digest = systemd_deployment_sha(board) if BACKEND == 'systemd' else None
        run = begin_run(board, kind='smoke', known_sha=digest)
    report = {'board': board, 'backend': BACKEND, 'run_id': run['run_id'],
              'package_sha256': run['package_sha256'], 'started_at': timestamp(),
              'time': timestamp(), 'finished_at': None, 'status': 'in_progress',
              'ok': None, 'checks': {}}
    publish_smoke(run, report)
    def check(name, fn):
        try:
            report['checks'][name] = {'ok': True, 'output': fn()}
        except Exception as error:
            report['checks'][name] = {'ok': False, 'error': str(error)}
        report['time'] = timestamp()
        publish_smoke(run, report)
    try:
        check('firmware', lambda: shell(board, 'uname -m; echo busybox_ELF_class; od -An -tu1 -j4 -N1 /bin/busybox; echo maind_ELF_class; od -An -tu1 -j4 -N1 /system/vendor/quasar/maind; cat /proc/device-tree/model; cat /proc/asound/cards', timeout=20))
        check('version', lambda: shell(board, f'{ENV} {APP}/bin/ytm-alice --version', timeout=20))
        check('status', lambda: shell(board, f'{ENV} {APP}/bin/ytm-alice status', timeout=20))
        for endpoint in ('info', 'state'):
            def http_get(endpoint=endpoint):
                if BACKEND == 'systemd':
                    require_systemd_owner(board, require_active=True, invocation=starting_invocation)
                elif not active(board):
                    raise RuntimeError('Process backend has no owned running VM')
                opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
                with opener.open(f'http://127.0.0.1:{18090+MODELS[board]["offset"]}/api/{endpoint}', timeout=20) as response:
                    return json.load(response)
            check('web_'+endpoint, http_get)
        def bridge():
            state = bridge_state(board)
            if state.get('board_slug') != board or state.get('ipc_error_count') != 0 or state.get('led_trigger_conflict_count') != 0:
                raise RuntimeError(json.dumps(state))
            return state
        check('native_aac_alsa', lambda: native_audio(board))
        if long_playback:
            check('native_aac_alsa_45s', lambda: native_audio(board, long_playback=True))
        check('tts_ipc', lambda: shell(board, f'{ENV} {APP}/bin/ytm-alice say Тест', timeout=25))
        check('hardware_bridge', bridge)
    except BaseException as exc:
        report.update(status='interrupted' if not isinstance(exc, Exception) else 'failed',
                      ok=False, error=f'{type(exc).__name__}: {exc}', finished_at=timestamp(), time=timestamp())
        publish_smoke(run, report)
        if standalone:
            finish_run(run, False, report['error'], interrupted=not isinstance(exc, Exception))
        raise
    if standalone and BACKEND == 'systemd' and valid_sha(run['package_sha256']):
        if not starting_invocation or invocation_id(board) != starting_invocation or systemd_deployment_sha(board) != run['package_sha256']:
            report['checks']['deployment_identity'] = {'ok': False, 'error': 'Systemd invocation or deployment changed during smoke'}
    diagnostics_ok = bool(report['checks']) and all(c['ok'] for c in report['checks'].values())
    report['diagnostics_ok'] = diagnostics_ok
    report['ok'] = diagnostics_ok and valid_sha(report['package_sha256'])
    report.update(status='passed' if report['ok'] else 'failed', finished_at=timestamp(), time=timestamp())
    published = publish_smoke(run, report)
    for name, value in report['checks'].items():
        print(board, name, 'PASS' if value['ok'] else 'FAIL', value.get('error', ''))
    if standalone:
        finish_run(run, diagnostics_ok, None if diagnostics_ok else 'Smoke reported a failed check')
        # Keep the diagnostic CLI exit compatible even for legacy unbound
        # deployments, but the latest package-specific report is not PASS.
    return diagnostics_ok and published


@contextlib.contextmanager
def isolated_adb(board):
    """Use a per-cycle, loopback-only ADB server and disposable keys."""
    (LAB/'logs').mkdir(mode=0o700, parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix='adb-', dir=LAB) as home:
        with socket.socket() as reserve:
            reserve.bind(('127.0.0.1', 0))
            port = reserve.getsockname()[1]
        endpoint = f'tcp:127.0.0.1:{port}'
        env = {name: os.environ[name] for name in ('PATH', 'LANG', 'LC_ALL', 'TMPDIR', 'TZ', 'LD_LIBRARY_PATH') if name in os.environ}
        env['HOME'] = home
        server = ForegroundVM(['adb', '-P', str(port), 'nodaemon', 'server'], LAB,
                              LAB/'logs'/f'{board}-adb.log', env)
        saved = {name: os.environ.get(name) for name in ('HOME', 'ADB_SERVER_SOCKET', 'ADB_VENDOR_KEYS')}
        try:
            server.start()
            deadline = time.monotonic()+15
            while time.monotonic() < deadline and server.running:
                try:
                    with socket.create_connection(('127.0.0.1', port), timeout=.5):
                        break
                except OSError:
                    time.sleep(.15)
            else:
                raise RuntimeError('Isolated ADB server failed: '+server.tail())
            os.environ.update(HOME=home, ADB_SERVER_SOCKET=endpoint)
            os.environ.pop('ADB_VENDOR_KEYS', None)
            yield
        finally:
            try:
                server.close()
            finally:
                for name, value in saved.items():
                    if value is None:
                        os.environ.pop(name, None)
                    else:
                        os.environ[name] = value


def cycle(board, package, clean=True, long_playback=False):
    """Start, deploy, smoke and cleanup in one foreground session."""
    with profile_operation(board), exclusive_board(LAB/'locks'/'cloud-foreground.lock'), exclusive_board(LAB/'locks'/f'{board}.lock'), cleanup_signals(), cycle_deadline(900):
        record = begin_run(board, package)
        failure = cleanup_failure = None
        success = interrupted = False
        try:
            with isolated_adb(board):
                try:
                    publish_run(record, stage='start')
                    start(board, clean)
                    publish_run(record, stage='deploy')
                    # Missing packages must not mask a boot failure; verify
                    # once boot has actually succeeded, before installation.
                    if not valid_sha(record['package_sha256']) or package_sha256(package) != record['package_sha256']:
                        raise RuntimeError('Package SHA256 is missing or changed before deployment')
                    deploy(board, package)
                    if package_sha256(package) != record['package_sha256']:
                        raise RuntimeError('Package changed during deployment')
                    publish_run(record, stage='smoke')
                    success = smoke(board, long_playback=long_playback, run=record)
                    current = read_json(LAB/'reports'/f'{board}.json')
                    if not report_matches(record, current, board) or current.get('status') != 'passed' or current.get('ok') is not True:
                        success = False
                    if not success:
                        failure = 'Smoke reported a failed or unbound check'
                except BaseException as exc:
                    interrupted = not isinstance(exc, Exception)
                    failure = f'{type(exc).__name__}: {exc}'
                    raise
                finally:
                    try:
                        stop(board)
                    except BaseException as exc:
                        cleanup_failure = f'{type(exc).__name__}: {exc}'
                        interrupted = interrupted or not isinstance(exc, Exception)
                        if failure is None:
                            raise
        except BaseException as exc:
            interrupted = interrupted or not isinstance(exc, Exception)
            if failure is None:
                failure = f'{type(exc).__name__}: {exc}'
            raise
        finally:
            success = finish_run(record, success, failure, cleanup_failure, interrupted)
        return success


def report_matrix():
    with report_lock():
        return _report_matrix_locked()


def _report_matrix_locked():
    reports = LAB/'reports'
    reports.mkdir(parents=True, exist_ok=True)
    lifecycle = read_json(reports/'lifecycle.json')
    expansion = read_json(reports/'expansion.json')
    legacy_logs = {'yandexmicro': 'micro', 'yandexmini2': 'mini2'}
    summary = {}
    rows = ['# Матрица стенда kuyase', '', f'Сформировано: {timestamp()}. Kuyase {VERSION}.', '',
            'Актуальные проверки принадлежат только последнему run_id и SHA256 пакета. Исторические результаты не считаются PASS.', '',
            '| Модель | Профиль | ВМ | Последний прогон | CLI / HTTP | AAC → ALSA | TTS | Панель |',
            '| --- | --- | --- | --- | --- | --- | --- | --- |']
    def label(value):
        return 'OK' if value is True else 'ошибка' if value is False else '—'
    for board, model in MODELS.items():
        record = latest_run_locked(board)
        result = read_json(reports/f'{board}.json')
        # A writer could start a new cycle between reads. Never combine
        # reports from different atomic snapshots; read the latest state again.
        # report_lock excludes concurrent publish_run writers.
        matched = report_matches(record, result, board)
        checks = result.get('checks', {}) if matched and record.get('stage') == 'smoke' else {}
        app_checks = [checks.get(k, {}).get('ok') for k in ('version', 'status', 'web_info', 'web_state')]
        app_ok = False if False in app_checks else True if all(v is True for v in app_checks) else None
        view = systemd_view(board)
        running = view['active'] if BACKEND == 'systemd' else active(board)
        unit_status = view['status']
        if BACKEND == 'process' and unit_status == 'owned':
            unit_status = 'foreign'  # The process backend does not own systemd services.
        lock_name = f'{board}-systemd-operation.lock' if record.get('backend') == 'systemd' else f'{board}.lock'
        local_locked = board_locked(LAB/'locks'/lock_name)
        locked = global_profile_locked(board) or local_locked
        outcome = record.get('outcome', 'not_tested')
        if outcome == 'in_progress' and record.get('backend') in ('process', 'systemd') and not local_locked:
            outcome = 'interrupted'
        current_ok = (True if matched and record.get('ok') is True and outcome == 'passed'
                      and result.get('status') == 'passed' and result.get('ok') is True
                      else False if outcome in ('passed', 'failed', 'interrupted') else None)
        historical = {}
        if result and not (matched and record.get('stage') == 'smoke'):
            historical['smoke'] = {'stale': True, 'run_id': result.get('run_id'),
                'package_sha256': result.get('package_sha256'), 'time': result.get('time'),
                'checks': {k: v.get('ok') for k, v in result.get('checks', {}).items()}}
        lifecycle_ok = expansion.get(board, {}).get('lifecycle_ok', lifecycle.get(board, {}).get('ok'))
        test_log = LAB/f'test-{board if BACKEND == "process" else legacy_logs.get(board, board)}.log'
        text = test_log.read_text() if test_log.exists() else ''
        emulator_ok = True if 'ALL KUYASE STANDALONE EMULATOR TESTS PASSED' in text else False if 'FAILED' in text else None
        if lifecycle_ok is not None or emulator_ok is not None:
            historical['unbound'] = {'stale': True, 'lifecycle_ok': lifecycle_ok, 'emulator_test_ok': emulator_ok}
        url = f'http://127.0.0.1:{18090+model["offset"]}'
        if (not running and unit_status in ('foreign', 'unknown', 'unavailable', 'transitioning')) or (locked and not local_locked and not running):
            url = None  # Do not advertise a different LAB's forwarded port.
        summary[board] = {'name': model['name'], 'running': running, 'cycle_locked': locked, 'local_cycle_locked': local_locked, 'unit_status': unit_status, 'url': url,
                          'run_id': record.get('run_id'), 'package_sha256': record.get('package_sha256'),
                          'backend': record.get('backend'), 'stage': record.get('stage'), 'outcome': outcome,
                          'started_at': record.get('started_at'), 'finished_at': record.get('finished_at'),
                          'check_time': result.get('time') if matched else None, 'ok': current_ok,
                          'error': record.get('error'), 'cleanup_error': record.get('cleanup_error'),
                          'app_ok': app_ok, 'native_audio_ok': checks.get('native_aac_alsa', {}).get('ok'),
                          'native_audio_45s_ok': checks.get('native_aac_alsa_45s', {}).get('ok'),
                          'tts_ok': checks.get('tts_ipc', {}).get('ok'), 'lifecycle_ok': None, 'emulator_test_ok': None,
                          'checks': {k: v.get('ok') for k, v in checks.items()}, 'historical': historical}
        row = summary[board]
        state = ('работает' if running else 'чужая ВМ' if unit_status == 'foreign' else 'владелец неизвестен' if unit_status == 'unknown' or (BACKEND == 'systemd' and unit_status == 'unavailable')
                 else 'переход' if unit_status == 'transitioning' else 'цикл занят' if locked else 'остановлена')
        panel = f'[открыть]({url})' if url else '—'
        rows.append(f'| {model["name"]} | `{board}` | {state} | {outcome} / {label(current_ok)} | {label(app_ok)} | {label(row["native_audio_ok"])} | {label(row["tts_ok"])} | {panel} |')
    rows.extend(['', 'Исторические или непривязанные проверки отмечены отдельно в summary.json; архивы — reports/history/.', ''])
    atomic_json(reports/'summary.json', summary)
    atomic_text(reports/'matrix.md', '\n'.join(rows))
    print(reports/'matrix.md')


def main():
    global BACKEND
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=['bootstrap', 'list', 'import', 'start', 'stop', 'status', 'shell', 'deploy', 'smoke', 'test', 'logs', 'report', 'cycle'])
    parser.add_argument('--backend', choices=['systemd', 'process'], default=BACKEND)
    parser.add_argument('board', nargs='?', choices=[*MODELS, 'all'])
    parser.add_argument('arguments', nargs='*')
    storage = parser.add_mutually_exclusive_group()
    storage.add_argument('--clean', action='store_true', help='Temporary /data; writes disappear when VM stops')
    storage.add_argument('--persistent', action='store_true', help='Explicitly preserve /data for a process cycle')
    parser.add_argument('--long-playback', action='store_true', help='Also verify a local AAC diagnostic fixture past 45 seconds')
    args = parser.parse_args()
    BACKEND = args.backend
    if BACKEND not in ('systemd', 'process'):
        parser.error('Invalid YTM_KUYASE_BACKEND value')
    if BACKEND == 'process' and args.action in ('start', 'stop', 'shell', 'deploy', 'smoke'):
        parser.error('Process backend uses one foreground cycle; use cycle BOARD PACKAGE (cancel the supervising process to stop).')
    if args.action not in ('list', 'status', 'report', 'logs'):
        claim_backend()
    if args.action == 'bootstrap':
        if BACKEND == 'process':
            with exclusive_board(LAB/'locks'/'cloud-foreground.lock'):
                bootstrap()
        else:
            bootstrap()
        return
    if args.action == 'report':
        report_matrix()
        return
    if args.action in ('list', 'status'):
        for board, model in MODELS.items():
            ready = (RUNTIME/'work'/f'{board}-system.ext4').exists()
            locked = global_profile_locked(board)
            view = systemd_view(board)
            if BACKEND == 'systemd':
                state = (view['status'] if view['status'] not in ('owned', 'inactive') else
                         'running' if view['active'] else 'busy' if locked else 'stopped')
            else:
                state = ('running' if active(board) else 'foreign' if view['status'] in ('owned', 'foreign', 'transitioning') else
                         'unknown' if view['status'] == 'unknown' else 'busy' if locked else 'stopped')
            if ready or args.action == 'list' or state != 'stopped':
                print(f'{board:16} {state:12} {"image" if ready else "missing":7} adb=127.0.0.1:{adb_port(board)} web=http://127.0.0.1:{18090+model["offset"]}  {model["name"]}')
        return
    if args.board is None:
        parser.error('board required')
    boards = [b for b in MODELS if (RUNTIME/'work'/f'{b}-system.ext4').exists()] if args.board == 'all' else [args.board]
    if not boards:
        raise RuntimeError('No imported images')
    success = True
    for board in boards:
        if args.action == 'cycle':
            if BACKEND != 'process' or args.board == 'all' or len(args.arguments) != 1:
                parser.error('cycle requires --backend process, one board and one .yampkg path')
            success = cycle(board, Path(args.arguments[0]).resolve(), not args.persistent, args.long_playback) and success
        elif args.action == 'start':
            systemd_start(board, args.clean)
        elif args.action == 'stop':
            with systemd_operation(board, allow_transition=True):
                stop(board)
        elif args.action == 'import':
            if args.board == 'all' or len(args.arguments) != 1:
                parser.error('import requires one board and one archive path')
            if BACKEND == 'process':
                with profile_operation(board), exclusive_board(LAB/'locks'/'cloud-foreground.lock'), exclusive_board(LAB/'locks'/f'{board}.lock'):
                    import_image(board, Path(args.arguments[0]).resolve())
            else:
                with systemd_operation(board):
                    import_image(board, Path(args.arguments[0]).resolve())
        elif args.action == 'shell':
            if len(args.arguments) != 1:
                parser.error('shell requires one quoted command')
            with systemd_operation(board, require_active=True):
                print(shell(board, args.arguments[0], timeout=300))
        elif args.action == 'deploy':
            if len(args.arguments) != 1:
                parser.error('deploy requires a .yampkg path')
            systemd_deploy(board, Path(args.arguments[0]).resolve())
        elif args.action == 'smoke':
            success = smoke(board, long_playback=args.long_playback) and success
        elif args.action == 'test':
            if active(board):
                raise RuntimeError('Stop model before the emulator self-test: '+board)
            command = kuyase_command('test', '--board', board, '--snapshot', '--port-offset', str(MODELS[board]['offset']))
            if BACKEND == 'process':
                with profile_operation(board), exclusive_board(LAB/'locks'/'cloud-foreground.lock'), exclusive_board(LAB/'locks'/f'{board}.lock'), cleanup_signals(), isolated_adb(board):
                    ensure_process_profile_available(board)
                    check_profile_ports(board)
                    vm = ForegroundVM(command, RUNTIME, LAB/f'test-{board}.log', emulator_env())
                    try:
                        vm.start()
                        code = vm.process.wait(timeout=600)
                        print(vm.tail())
                        if code:
                            raise RuntimeError(f'Kuyase self-test exited {code}')
                    finally:
                        vm.close()
            else:
                with systemd_operation(board):
                    if active(board):
                        raise RuntimeError('Stop model before the emulator self-test: '+board)
                    check_profile_ports(board)
                    run(*command, cwd=RUNTIME.resolve(strict=True))
        elif args.action == 'logs':
            if BACKEND == 'process':
                path = LAB/'logs'/f'{board}.log'
                if path.exists():
                    print('\n'.join(path.read_text(errors='replace').splitlines()[-60:]))
            else:
                with systemd_operation(board, require_active=True, allow_transition=True):
                    invocation = require_systemd_owner(board, require_active=True, allow_transition=True)['invocation_id']
                    run('journalctl', '--user', f'_SYSTEMD_INVOCATION_ID={invocation}', '-n', '60', '--no-pager')
    if not success:
        raise SystemExit(1)


if __name__ == '__main__':
    try:
        main()
    except (RuntimeError, OSError, subprocess.SubprocessError, SupervisorInterrupted, CycleDeadlineExceeded) as error:
        sys.exit(str(error))
