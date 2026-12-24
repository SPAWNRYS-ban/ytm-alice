import contextlib
import json
import os
from pathlib import Path
import signal
import sys
import tempfile
import unittest
from unittest import mock

import lab
from process_backend import (CycleDeadlineExceeded, ForegroundVM, SupervisorInterrupted,
                             board_locked, cleanup_signals, cycle_deadline, exclusive_board)


class ProcessBackendTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        lock_patch = mock.patch('process_backend.coordination_path', return_value=self.root/'coord')
        lock_patch.start(); self.addCleanup(lock_patch.stop)

    def vm(self, code):
        vm = ForegroundVM([sys.executable, '-u', '-c', code], self.root,
                          self.root/'vm.log', {'PATH': os.environ['PATH']})
        self.addCleanup(vm.close)
        vm.start()
        return vm

    def test_ready_in_large_log_and_stop(self):
        vm = self.vm("import time; print('READY'); print('x'*150000); time.sleep(20)")
        vm.wait_ready('READY', timeout=3, interval=.05)
        self.assertTrue(vm.running)
        vm.close(grace=1)
        self.assertFalse(vm.running)
        self.assertIsNotNone(vm.process.returncode)
        vm.close()

    def test_startup_error_is_visible(self):
        vm = self.vm("import sys; print('intentional boot failure'); sys.exit(7)")
        with self.assertRaisesRegex(RuntimeError, 'intentional boot failure'):
            vm.wait_ready('READY', timeout=3, interval=.05)

    def test_timeout_and_stop(self):
        vm = self.vm('import time; time.sleep(20)')
        with self.assertRaisesRegex(RuntimeError, 'Boot timeout'):
            vm.wait_ready('READY', timeout=.15, interval=.03)
        vm.close(grace=1)
        self.assertFalse(vm.running)

    def test_external_qemu_startup_failure(self):
        vm = self.vm('import time; time.sleep(20)')
        with self.assertRaisesRegex(RuntimeError, 'missing ROM'):
            vm.wait_ready('READY', timeout=3, interval=.05, failure_check=lambda: 'missing ROM')
        vm.close(grace=1)

    def test_board_lock_and_reacquire(self):
        lock = self.root/'locks'/'board.lock'
        self.assertFalse(board_locked(lock))
        with exclusive_board(lock):
            self.assertTrue(board_locked(lock))
            with self.assertRaisesRegex(RuntimeError, 'Another lab cycle'):
                with exclusive_board(lock):
                    self.fail('double ownership')
        with exclusive_board(lock):
            pass
        self.assertFalse(board_locked(lock))

    def test_signal_is_converted_and_restored(self):
        prior = signal.getsignal(signal.SIGTERM)
        with self.assertRaises(SupervisorInterrupted):
            with cleanup_signals():
                os.kill(os.getpid(), signal.SIGTERM)
        self.assertIs(signal.getsignal(signal.SIGTERM), prior)

    def test_close_reaps_even_if_grace_wait_interrupted(self):
        vm = ForegroundVM([], self.root, self.root/'mock.log', {})
        vm.process = mock.Mock(pid=12345)
        vm.process.wait.side_effect = [InterruptedError('second signal'), 0]
        with mock.patch('process_backend.os.killpg') as killpg:
            with self.assertRaises(InterruptedError):
                vm.close()
            self.assertTrue(vm.closed)
            self.assertEqual(killpg.call_args_list, [mock.call(12345, signal.SIGTERM), mock.call(12345, signal.SIGKILL)])
            self.assertEqual(vm.process.wait.call_count, 2)

    def test_cycle_deadline(self):
        import time
        with self.assertRaises(CycleDeadlineExceeded):
            with cycle_deadline(.05):
                time.sleep(.2)

    def test_smoke_does_not_swallow_supervisor_cancellation(self):
        with mock.patch.object(lab, 'LAB', self.root), mock.patch.object(lab, 'BACKEND', 'process'), \
                mock.patch.object(lab, 'active', return_value=True), \
                mock.patch.object(lab, 'shell', side_effect=SupervisorInterrupted('stop')):
            with self.assertRaises(SupervisorInterrupted):
                lab.smoke('yandexmicro')

    def test_backend_ownership_and_legacy_images(self):
        with mock.patch.object(lab, 'LAB', self.root), mock.patch.object(lab, 'RUNTIME', self.root/'runtime'):
            work = self.root/'runtime/work'
            work.mkdir(parents=True)
            (work/'test-system.ext4').touch()
            with mock.patch.object(lab, 'BACKEND', 'process'):
                with self.assertRaisesRegex(RuntimeError, 'unmarked images'):
                    lab.claim_backend()
            (work/'test-system.ext4').unlink()
            with mock.patch.object(lab, 'BACKEND', 'process'):
                lab.claim_backend()
            with mock.patch.object(lab, 'BACKEND', 'systemd'):
                with self.assertRaisesRegex(RuntimeError, 'belongs to process'):
                    lab.claim_backend()

    def test_process_adb_fails_closed_without_dedicated_socket(self):
        with mock.patch.object(lab, 'BACKEND', 'process'), mock.patch.dict(os.environ, {}, clear=True):
            with self.assertRaisesRegex(RuntimeError, 'isolated loopback ADB'):
                lab.adb('yandexmicro', 'devices')

    def test_process_shell_uses_legacy_marker(self):
        with mock.patch.object(lab, 'BACKEND', 'process'), \
             mock.patch.object(lab, 'adb', return_value='ok\n__YTM_LAB_EXIT=0') as adb:
            self.assertEqual(lab.shell('yandexmicro', 'echo ok'), 'ok')
            self.assertEqual(adb.call_args.args[1:3], ('shell', '-x'))

    def test_bad_image_is_not_installed(self):
        runtime = self.root/'runtime'; (runtime/'work').mkdir(parents=True)
        source = self.root/'input.ext4'; source.write_bytes(b'bad image')
        with mock.patch.object(lab, 'LAB', self.root), mock.patch.object(lab, 'RUNTIME', runtime), \
                mock.patch.object(lab, 'BACKEND', 'process'), \
                mock.patch.object(lab, 'ensure_process_profile_available'), \
                mock.patch.object(lab.subprocess, 'run', return_value=mock.Mock(returncode=1, stdout='bad ext4')):
            with self.assertRaisesRegex(RuntimeError, 'Invalid ext4 image'):
                lab.import_image('yandexmicro', source)
        self.assertEqual(list((runtime/'work').iterdir()), [])

    def test_cycle_success_and_failure_always_stop(self):
        (self.root/'package').write_bytes(b'synthetic package')
        def smoke_success(board, long_playback=False, run=None):
            lab.atomic_json(lab.LAB/'reports'/f'{board}.json', {
                'board': board, 'backend': run['backend'], 'run_id': run['run_id'],
                'package_sha256': run['package_sha256'], 'status': 'passed', 'ok': True,
                'checks': {'version': {'ok': True}}})
            return True
        for fail in (False, True):
            with self.subTest(fail=fail), mock.patch.object(lab, 'LAB', self.root), \
                    mock.patch.object(lab, 'BACKEND', 'process'), \
                    mock.patch.object(lab, 'isolated_adb', lambda _: contextlib.nullcontext()), \
                    mock.patch.object(lab, 'start') as start, \
                    mock.patch.object(lab, 'deploy', side_effect=RuntimeError('deploy failed') if fail else None) as deploy, \
                    mock.patch.object(lab, 'smoke', side_effect=smoke_success) as smoke, \
                    mock.patch.object(lab, 'stop') as stop:
                if fail:
                    with self.assertRaisesRegex(RuntimeError, 'deploy failed'):
                        lab.cycle('yandexmicro', self.root/'package')
                else:
                    self.assertTrue(lab.cycle('yandexmicro', self.root/'package'))
                start.assert_called_once(); deploy.assert_called_once(); stop.assert_called_once()
                self.assertEqual(smoke.call_count, 0 if fail else 1)
                report=json.loads((self.root/'reports/yandexmicro-cycle.json').read_text())
                self.assertEqual(report['ok'], not fail)
                self.assertEqual(report['stage'], 'deploy' if fail else 'smoke')

    def test_loader_option_is_opt_in(self):
        with mock.patch.dict(os.environ, {}, clear=True):
            self.assertEqual(lab.kuyase_command('test')[0], str(lab.RUNTIME/'kuyase'))
        with mock.patch.dict(os.environ, {'YTM_KUYASE_LOADER':'/loader','YTM_KUYASE_LIB_PATH':'/libs'}, clear=True):
            self.assertEqual(lab.kuyase_command('test')[:3], ['/loader','--library-path','/libs'])
        with mock.patch.dict(os.environ, {'YTM_KUYASE_LOADER':'/loader'}, clear=True):
            with self.assertRaises(RuntimeError):lab.kuyase_command('test')


if __name__ == '__main__':
    unittest.main()
