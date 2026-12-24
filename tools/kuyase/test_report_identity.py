"""Synthetic regression tests for latest-run report identity; no VM or firmware."""
import contextlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest import mock

import lab

BOARD = 'yandexmicro'


class ReportIdentityTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.package = self.home/'package.yampkg'
        self.package.write_bytes(b'local synthetic package fixture')
        for patch in (mock.patch.object(lab, 'LAB', self.home), mock.patch.object(lab, 'BACKEND', 'process'),
                      mock.patch.object(lab, 'active', return_value=False),
                      mock.patch.object(lab, 'systemd_view', return_value={'status':'owned','active':True,'invocation_id':'a'*32}),
                      mock.patch('process_backend.coordination_path', return_value=self.home/'coord')):
            patch.start(); self.addCleanup(patch.stop)

    def report(self, record, **override):
        result = {'board': BOARD, 'backend': record['backend'], 'run_id': record['run_id'],
                  'package_sha256': record['package_sha256'], 'status': 'passed', 'ok': True,
                  'checks': {key: {'ok': True} for key in ('version', 'status', 'web_info', 'web_state', 'native_aac_alsa')}}
        result.update(override)
        lab.atomic_json(lab.LAB/'reports'/f'{BOARD}.json', result)
        return result

    def latest(self):
        lab.report_matrix()
        return json.loads((self.home/'reports/summary.json').read_text())[BOARD]

    def test_exact_identity_success(self):
        run = lab.begin_run(BOARD, self.package)
        lab.publish_run(run, stage='smoke')
        self.report(run)
        self.assertTrue(lab.finish_run(run, True))
        latest = self.latest()
        self.assertTrue(latest['ok']); self.assertTrue(latest['native_audio_ok']); self.assertTrue(latest['app_ok'])
        self.assertEqual(latest['run_id'], run['run_id'])
        self.assertEqual(latest['package_sha256'], lab.package_sha256(self.package))
        self.assertTrue(latest['started_at']); self.assertTrue(latest['finished_at'])

    def test_mismatch_identity_never_passes(self):
        for override in ({'run_id': 'older'}, {'package_sha256': 'c'*64}, {'board': 'yandexmini2'}, {'backend': 'systemd'}):
            with self.subTest(override=override):
                run = lab.begin_run(BOARD, self.package)
                lab.publish_run(run, stage='smoke')
                self.report(run, **override)
                lab.finish_run(run, True)
                latest = self.latest()
                self.assertIsNot(latest['ok'], True); self.assertIsNone(latest['native_audio_ok'])
                self.assertTrue(latest['historical']['smoke']['stale'])

    def test_failed_cleanup_partials_are_current_but_total_fails(self):
        run = lab.begin_run(BOARD, self.package)
        lab.publish_run(run, stage='smoke')
        self.report(run)
        lab.finish_run(run, True, cleanup_failure='stop failed')
        latest = self.latest()
        self.assertFalse(latest['ok']); self.assertTrue(latest['app_ok']); self.assertTrue(latest['native_audio_ok'])
        self.assertEqual(latest['cleanup_error'], 'stop failed')

    def test_incomplete_latest_overrides_prior_success_immediately(self):
        prior = lab.begin_run(BOARD, self.package)
        lab.publish_run(prior, stage='smoke'); self.report(prior); lab.finish_run(prior, True)
        self.assertTrue(self.latest()['ok'])
        new = lab.begin_run(BOARD, self.package)
        self.assertNotEqual(prior['run_id'], new['run_id'])
        raw = json.loads((self.home/'reports/summary.json').read_text())[BOARD]
        self.assertIsNone(raw['ok']); self.assertIsNot(raw['native_audio_ok'], True)
        with lab.exclusive_board(self.home/'locks'/f'{BOARD}.lock'):
            latest = self.latest()
            self.assertEqual(latest['outcome'], 'in_progress'); self.assertIsNone(latest['ok'])
        latest = self.latest()
        self.assertEqual(latest['outcome'], 'interrupted'); self.assertFalse(latest['ok'])
        self.assertIsNone(latest['app_ok']); self.assertTrue(latest['historical']['smoke']['stale'])

    def test_pending_summary_after_interruption_win_over_old_state(self):
        old = lab.begin_run(BOARD, self.package)
        lab.publish_run(old, stage='smoke'); self.report(old); lab.finish_run(old, True)
        old_state = dict(old)
        new = lab.begin_run(BOARD, self.package)
        lab.atomic_json(lab.run_path(BOARD), old_state)  # fault between two atomic publications
        latest = self.latest()
        self.assertEqual(latest['run_id'], new['run_id'])
        self.assertFalse(latest['ok']); self.assertIsNone(latest['native_audio_ok'])
        self.assertEqual(self.latest()['run_id'], new['run_id'])  # never resurrect the old state

    def test_unknown_sha_cannot_be_reported_as_pass(self):
        run = lab.begin_run(BOARD, self.home/'missing.yampkg')
        self.assertIsNone(run['package_sha256'])
        lab.publish_run(run, stage='smoke'); self.report(run)
        self.assertFalse(lab.finish_run(run, True))
        latest = self.latest()
        self.assertFalse(latest['ok']); self.assertIsNone(latest['app_ok'])

    def test_cycle_stop_failure_and_missing_smoke(self):
        def bound_smoke(board, long_playback=False, run=None):
            self.report(run)
            return True
        with mock.patch.object(lab, 'isolated_adb', lambda _: contextlib.nullcontext()), \
             mock.patch.object(lab, 'start'), mock.patch.object(lab, 'deploy'), \
             mock.patch.object(lab, 'smoke', side_effect=bound_smoke), \
             mock.patch.object(lab, 'stop', side_effect=RuntimeError('stop failed')):
            with self.assertRaisesRegex(RuntimeError, 'stop failed'):
                lab.cycle(BOARD, self.package)
        latest = self.latest()
        self.assertFalse(latest['ok']); self.assertTrue(latest['native_audio_ok'])
        with mock.patch.object(lab, 'isolated_adb', lambda _: contextlib.nullcontext()), \
             mock.patch.object(lab, 'start'), mock.patch.object(lab, 'deploy'), \
             mock.patch.object(lab, 'smoke', return_value=True), mock.patch.object(lab, 'stop'):
            self.assertFalse(lab.cycle(BOARD, self.package))
        self.assertIsNone(self.latest()['native_audio_ok'])

    def test_systemd_receipt_requires_same_invocation(self):
        with mock.patch.object(lab, 'BACKEND', 'systemd'), mock.patch.object(lab, 'invocation_id', return_value='service-a'), mock.patch.object(lab, 'deploy'):
            lab.systemd_deploy(BOARD, self.package)
            self.assertEqual(lab.systemd_deployment_sha(BOARD), lab.package_sha256(self.package))
            run = lab.begin_run(BOARD, kind='smoke', known_sha=lab.systemd_deployment_sha(BOARD))
            self.report(run); lab.finish_run(run, True)
            self.assertTrue(self.latest()['ok'])
        with mock.patch.object(lab, 'BACKEND', 'systemd'), mock.patch.object(lab, 'invocation_id', return_value='service-b'):
            self.assertIsNone(lab.systemd_deployment_sha(BOARD))
            run = lab.begin_run(BOARD, kind='smoke', known_sha=lab.systemd_deployment_sha(BOARD))
            self.report(run); lab.finish_run(run, True)
            self.assertFalse(self.latest()['ok'])
