"""Concurrent publication regressions, no network/VM/firmware."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import patch

import lab

BOARD = 'yandexmicro'
CHILD = '''
import json, sys, time
from pathlib import Path
sys.path.insert(0, sys.argv[1])
import lab
import process_backend as backend
lab.LAB = Path(sys.argv[2]); lab.BACKEND = 'systemd'
# Use the same private coordination area as the parent even if a future
# regression exercises real operation locks from this subprocess.
backend.coordination_path = lambda: lab.LAB/'coord'
board = 'yandexmicro'
role = sys.argv[3]
record = lab.begin_run(board, kind='smoke', known_sha=('a' if role == 'older' else 'b')*64)
(home := lab.LAB).joinpath(role+'-record.json').write_text(json.dumps(record))
if role == 'older':
    deadline = time.monotonic()+10
    while not (home/'release-older').exists():
        if time.monotonic()>deadline: raise RuntimeError('test barrier timed out')
        time.sleep(.025)
smoke = dict(record, status='passed', ok=True, checks={'native_aac_alsa': {'ok': True}})
published = lab.publish_smoke(record, smoke)
finished = lab.finish_run(record, True)
(home/(role+'-result.json')).write_text(json.dumps({'published': published, 'finished': finished}))
'''


class ReportConcurrencyTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        for context in (patch.object(lab, 'LAB', self.home), patch.object(lab, 'BACKEND', 'systemd'),
                        patch.object(lab, 'active', return_value=False),
                        patch.object(lab, 'systemd_view', return_value={'status':'owned','active':True,'invocation_id':'a'*32}),
                        patch('process_backend.coordination_path', return_value=self.home/'coord')):
            context.start(); self.addCleanup(context.stop)

    def latest(self):
        lab.report_matrix()
        return lab.read_json(self.home/'reports'/'summary.json')[BOARD]

    def test_owner_supplied_out_of_order_finish(self):
        older=lab.begin_run(BOARD,kind='smoke',known_sha='a'*64)
        newer=lab.begin_run(BOARD,kind='deploy',known_sha='b'*64)
        lab.finish_run(newer,False,failure='new deployment failed')
        smoke=dict(older,status='passed',ok=True,checks={'native_aac_alsa':{'ok':True}})
        lab.atomic_json(lab.LAB/'reports'/f'{BOARD}.json',smoke)
        lab.finish_run(older,True)
        latest=self.latest()
        self.assertEqual((latest['ok'],latest['run_id']),(False,newer['run_id']))
        self.assertTrue(latest['historical']['smoke']['stale'])
        historical=lab.read_json(self.home/'reports'/'history'/BOARD/f"cycle-{older['run_id']}.json")
        self.assertTrue(historical['ok']); self.assertTrue(historical['stale'])
        self.assertTrue(historical['superseded'])

    def run_child(self, role):
        p = subprocess.Popen([sys.executable,'-B','-c',CHILD,str(Path(lab.__file__).parent),str(self.home),role],
                             stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        self.addCleanup(self.terminate, p)
        return p

    @staticmethod
    def terminate(p):
        if p.poll() is None:
            p.kill()
        p.communicate(timeout=5)

    def wait_ready(self, name):
        deadline = time.monotonic()+10
        path = self.home/name
        while time.monotonic()<deadline:
            if path.exists():
                return
            time.sleep(.025)
        self.fail(f'Test child did not reach {name}')

    def check_exit(self, child):
        out, err = child.communicate(timeout=15)
        self.assertEqual(child.returncode, 0, out+'\n'+err)

    def test_real_parallel_processes_cannot_replace_newer_smoke(self):
        older = self.run_child('older')
        self.wait_ready('older-record.json')
        newer = self.run_child('newer')
        self.check_exit(newer)
        (self.home/'release-older').touch()
        self.check_exit(older)
        older_record = lab.read_json(self.home/'older-record.json')
        newer_record = lab.read_json(self.home/'newer-record.json')
        self.assertNotEqual(older_record['run_id'], newer_record['run_id'])
        self.assertEqual(lab.read_json(self.home/'older-result.json'), {'published':False, 'finished':False})
        self.assertEqual(lab.read_json(self.home/'newer-result.json'), {'published':True, 'finished':True})
        latest = self.latest()
        self.assertEqual(latest['run_id'], newer_record['run_id'])
        self.assertTrue(latest['ok']); self.assertTrue(latest['native_audio_ok'])
        self.assertEqual(lab.read_json(self.home/'reports'/f'{BOARD}.json')['run_id'], newer_record['run_id'])
        older_smoke = lab.read_json(self.home/'reports'/'history'/BOARD/f"smoke-{older_record['run_id']}.json")
        self.assertTrue(older_smoke['stale']); self.assertTrue(older_smoke['ok'])
        self.assertEqual(older_smoke['package_sha256'], 'a'*64)

    def test_receipt_not_replaced_by_superseded_deployment(self):
        with patch.object(lab,'invocation_id', return_value='service-a'):
            older = lab.begin_run(BOARD, kind='deploy', known_sha='a'*64)
            newer = lab.begin_run(BOARD, kind='deploy', known_sha='b'*64)
            self.assertTrue(lab.publish_systemd_deployment(newer, 'service-a'))
            self.assertFalse(lab.publish_systemd_deployment(older, 'service-a'))
            self.assertEqual(lab.systemd_deployment_sha(BOARD), 'b'*64)
            failure = lab.begin_run(BOARD, kind='deploy', known_sha='c'*64)
            lab.finish_run(failure, False, 'failed')
            self.assertIsNone(lab.systemd_deployment_sha(BOARD))
            self.assertFalse(lab.publish_systemd_deployment(newer,'service-a'))
            self.assertIsNone(lab.systemd_deployment_sha(BOARD))

    def test_invocation_change_cannot_issue_receipt(self):
        deploy = lab.begin_run(BOARD, kind='deploy', known_sha='a'*64)
        with patch.object(lab, 'invocation_id', return_value='service-b'):
            with self.assertRaisesRegex(RuntimeError,'invocation or package identity changed'):
                lab.publish_systemd_deployment(deploy, 'service-a')
            self.assertIsNone(lab.systemd_deployment_sha(BOARD))

    def test_same_profile_systemd_operations_are_serialized(self):
        with lab.systemd_operation(BOARD):
            with self.assertRaisesRegex(RuntimeError, 'Another lab cycle'):
                with lab.systemd_operation(BOARD):
                    self.fail('double ownership')
            with lab.systemd_operation('yandexmini2'):
                pass
        with lab.systemd_operation(BOARD):
            pass
