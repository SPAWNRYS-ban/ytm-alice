"""Synthetic same-UID/two-LAB concurrency and systemd ownership regressions."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import time
import unittest
import uuid
from unittest import mock

import lab
import process_backend as backend

BOARD = 'yandexmicro'
INV = 'a'*32


def manager_reply(runtime, state='active', load='loaded', invocation=INV, rc=0):
    return subprocess.CompletedProcess([], rc, stdout=(f'LoadState={load}\nActiveState={state}\n'
                 f'WorkingDirectory={runtime}\nInvocationID={invocation}\n'), stderr='')


CHILD = '''
import json, os, sys, time
from pathlib import Path
from unittest.mock import patch
sys.path.insert(0,sys.argv[1]); import lab; import process_backend as backend
shared, label, action, board, mode = Path(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5], sys.argv[6]
lab.LAB = shared/label; lab.RUNTIME = lab.LAB/'runtime'; lab.BACKEND = mode
os.environ['HOME'] = str(shared/('home-'+label))
backend.coordination_path = lambda: shared/'coord'
# Synthetic authoritative manager: only A/yandexmicro has the active service.
def manager(cmd, **kwargs):
    import subprocess
    if 'ytm-kuyase-yandexmicro.service' in cmd:
        out = 'LoadState=loaded\\nActiveState=active\\nWorkingDirectory='+str(shared/'A'/'runtime')+'\\nInvocationID='+'a'*32+'\\n'
    else:
        out = 'LoadState=not-found\\nActiveState=inactive\\nWorkingDirectory=\\nInvocationID=\\n'
    return subprocess.CompletedProcess(cmd,0,stdout=out,stderr='')
try:
    with patch.object(lab.subprocess,'run',side_effect=manager):
        lock = lab.systemd_operation(board, require_active=(board=='yandexmicro')) if mode=='systemd' else backend.profile_operation(board)
        with lock:
            if action=='hold':
                (shared/'holder-ready').touch()
                deadline=time.monotonic()+10
                while not (shared/'release-holder').exists():
                    if time.monotonic()>deadline: raise RuntimeError('test barrier timed out')
                    time.sleep(.025)
            elif mode=='systemd' and board=='yandexmicro':
                # The guest operation is stubbed only; it must never be reached
                # by B and must be reachable by the verified owner A.
                with patch.object(lab,'adb',return_value='owner-hostname\\n__YTM_LAB_EXIT=0'):
                    print(lab.shell(board,'hostname'))
    print('OPERATION_OK')
except RuntimeError as exc:
    print('OPERATION_REFUSED:',str(exc)); sys.exit(3)
'''


class HostOwnershipTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.a = self.home/'A'; self.b = self.home/'B'
        for path in (self.a, self.b):
            (path/'runtime').mkdir(parents=True)
        for context in (mock.patch.object(lab,'LAB',self.a), mock.patch.object(lab,'RUNTIME',self.a/'runtime'),
                        mock.patch.object(lab,'BACKEND','systemd'),
                        mock.patch.object(backend,'coordination_path',return_value=self.home/'coord')):
            context.start(); self.addCleanup(context.stop)

    def child(self,label,action,board=BOARD,mode='systemd'):
        return subprocess.Popen([sys.executable,'-B','-c',CHILD,str(Path(lab.__file__).parent),str(self.home),label,action,board,mode],
                                stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)

    @staticmethod
    def reap(child):
        if child.poll() is None: child.kill()
        child.communicate(timeout=5)

    def check_child(self, label, action, expected, needle, board=BOARD, mode='systemd'):
        p=self.child(label,action,board,mode)
        try:
            out,err=p.communicate(timeout=10)
            self.assertEqual(p.returncode,expected,out+'\n'+err)
            self.assertIn(needle,out)
            if expected:
                self.assertNotIn('owner-hostname',out)
        finally:
            self.reap(p)

    def test_two_lab_independent_processes_and_modes(self):
        holder=self.child('A','hold')
        self.addCleanup(self.reap,holder)
        deadline=time.monotonic()+5
        while not (self.home/'holder-ready').exists():
            if holder.poll() is not None or time.monotonic()>deadline:
                self.fail('Holder did not acquire global profile lock')
            time.sleep(.025)
        self.check_child('B','run',3,'global profile')
        self.check_child('B','run',3,'global profile',mode='process')
        self.check_child('B','run',0,'OPERATION_OK',board='yandexmini2')
        (self.home/'release-holder').touch()
        out,err=holder.communicate(timeout=10); self.assertEqual(holder.returncode,0,out+'\n'+err)
        # Global lock released, but the live unit remains owned by A.
        self.check_child('B','run',3,'foreign')
        self.check_child('A','run',0,'owner-hostname')

    def test_real_uid_coordination_path_does_not_depend_on_home_or_lab(self):
        # Inspect the real deterministic UID namespace in both children,
        # but exercise locks only in a shared temporary test directory.
        # Running the suite must never create or contend on working locks.
        board = 'regression-'+uuid.uuid4().hex
        code = """
import os,sys,time
from pathlib import Path
sys.path.insert(0,sys.argv[1]);import process_backend as backend
root=Path(sys.argv[2]);role=sys.argv[3];board=sys.argv[4]
os.environ['HOME']=str(root/('home-'+role));os.environ['YTM_KUYASE_HOME']=str(root/role)
real_path=backend.coordination_path()
backend.coordination_path=lambda:root/'uid-coord'
try:
    with backend.profile_operation(board):
        print(real_path,flush=True)
        if role=='holder':
            (root/'real-holder-ready').touch()
            deadline=time.monotonic()+8
            while not (root/'real-release-holder').exists():
                if time.monotonic()>deadline: raise RuntimeError('barrier timed out')
                time.sleep(.025)
except RuntimeError as err:
    print(str(err));sys.exit(3)
"""
        def spawn(role):
            return subprocess.Popen([sys.executable,'-B','-c',code,str(Path(lab.__file__).parent),str(self.home),role,board],
                                    stdout=subprocess.PIPE,stderr=subprocess.PIPE,text=True)
        holder=spawn('holder'); self.addCleanup(self.reap,holder)
        deadline=time.monotonic()+5
        while not (self.home/'real-holder-ready').exists():
            if holder.poll() is not None or time.monotonic()>deadline:
                self.fail('Actual UID namespace holder failed')
            time.sleep(.025)
        denied=spawn('other'); self.addCleanup(self.reap,denied)
        out,err=denied.communicate(timeout=10)
        self.assertEqual(denied.returncode,3,out+'\n'+err);self.assertIn('global profile',out)
        (self.home/'real-release-holder').touch()
        first,err=holder.communicate(timeout=10);self.assertEqual(holder.returncode,0,first+'\n'+err)
        later=spawn('other');self.addCleanup(self.reap,later)
        second,err=later.communicate(timeout=10);self.assertEqual(later.returncode,0,second+'\n'+err)
        self.assertEqual(first.strip(),second.strip())
        self.assertRegex(first.strip(),r'^/tmp/gpt-tainer-kuyase-[0-9]+$')
        # Child locks are removed with the shared TemporaryDirectory, not the
        # production per-UID coordination directory.

    def test_foreign_cli_refused_without_guest_or_stop_operations(self):
        with mock.patch.object(lab,'LAB',self.b), mock.patch.object(lab,'RUNTIME',self.b/'runtime'), \
             mock.patch.object(lab.subprocess,'run',return_value=manager_reply(self.a/'runtime')), \
             mock.patch.object(lab,'claim_backend'), mock.patch.object(lab,'global_profile_locked',return_value=False):
            for action,args,target in [('start',[], 'start'),('stop',[],'_stop'),('deploy',['/no-package'],'deploy'),
                                       ('smoke',[],'_smoke'),('import',['/no-image'],'import_image'),('test',[],'run'),
                                       ('shell',['hostname'],'shell'),('logs',[],'run')]:
                with self.subTest(action=action),mock.patch.object(sys,'argv',['lab.py','--backend','systemd',action,BOARD,*args]),mock.patch.object(lab,target) as operation:
                    with self.assertRaisesRegex(RuntimeError,'foreign'):
                        lab.main()
                    operation.assert_not_called()
            with mock.patch.object(lab,'shell') as shell,mock.patch.object(lab,'run') as command:
                with self.assertRaisesRegex(RuntimeError,'foreign'):
                    lab.stop(BOARD)
                shell.assert_not_called(); command.assert_not_called()
            self.assertFalse(lab.active(BOARD))
            with mock.patch.object(sys,'argv',['lab.py','--backend','systemd','status']),mock.patch('builtins.print') as printer:
                lab.main()
                self.assertTrue(any(BOARD in str(call) and 'foreign' in str(call) for call in printer.call_args_list))
            lab.report_matrix()
            entry=lab.read_json(self.b/'reports'/'summary.json')[BOARD]
            self.assertFalse(entry['running']);self.assertEqual(entry['unit_status'],'foreign')

    def test_owned_stop_checks_invocation_again_after_sync(self):
        with mock.patch.object(lab,'systemd_view',side_effect=[
                {'status':'owned','active':True,'invocation_id':INV},
                {'status':'owned','active':True,'invocation_id':INV},
                {'status':'foreign','active':False,'invocation_id':None}]), \
             mock.patch.object(lab,'shell') as shell,mock.patch.object(lab,'run') as command:
            with self.assertRaisesRegex(RuntimeError,'foreign'):
                lab.stop(BOARD)
            shell.assert_called_once_with(BOARD,'sync',timeout=30);command.assert_not_called()
        with mock.patch.object(lab,'systemd_view',return_value={'status':'owned','active':True,'invocation_id':INV}), \
             mock.patch.object(lab,'shell') as shell,mock.patch.object(lab,'run') as command:
            lab.stop(BOARD)
            command.assert_called_once_with('systemctl','--user','stop',lab.unit(BOARD))

    def test_process_api_never_reuses_foreign_local_supervisor(self):
        foreign = mock.Mock(cwd=self.a/'runtime', running=True)
        with mock.patch.object(lab, 'BACKEND', 'process'), mock.patch.object(lab, 'LAB', self.b), \
             mock.patch.object(lab, 'RUNTIME', self.b/'runtime'), mock.patch.object(lab, 'PROCESSES', {BOARD:foreign}):
            self.assertFalse(lab.active(BOARD))
            with self.assertRaisesRegex(RuntimeError,'Another LAB owns process'):
                lab.start(BOARD)
            with self.assertRaisesRegex(RuntimeError,'Another LAB owns process'):
                lab.stop(BOARD)
            foreign.close.assert_not_called()

    def test_manager_missing_explicit_vs_unavailable(self):
        with mock.patch.object(lab.subprocess,'run',return_value=manager_reply('',state='inactive',load='not-found',invocation='',rc=1)):
            self.assertEqual(lab.systemd_view(BOARD)['status'],'inactive')
            with lab.systemd_operation(BOARD): pass
        with mock.patch.object(lab.subprocess,'run',return_value=subprocess.CompletedProcess([],1,stdout='',stderr='not connected')):
            self.assertEqual(lab.systemd_view(BOARD)['status'],'unavailable')
            self.assertFalse(lab.active(BOARD))
            with self.assertRaisesRegex(RuntimeError,'unavailable'):
                with lab.systemd_operation(BOARD): pass
        with mock.patch.object(lab.subprocess,'run',return_value=manager_reply(self.a/'runtime',invocation='')):
            self.assertEqual(lab.systemd_view(BOARD)['status'],'unknown')

    def test_runtime_alias_or_symlink_does_not_claim_foreign_service(self):
        link=self.home/'alias';link.symlink_to(self.a/'runtime',target_is_directory=True)
        with mock.patch.object(lab.subprocess,'run',return_value=manager_reply(link)):
            self.assertEqual(lab.systemd_view(BOARD)['status'],'foreign')
        with mock.patch.object(lab,'RUNTIME',link),mock.patch.object(lab.subprocess,'run',return_value=manager_reply(self.a/'runtime')):
            self.assertEqual(lab.systemd_view(BOARD)['status'],'foreign')

    def test_global_coordination_rejects_unsafe_directory_and_lockfile(self):
        root=self.home/'coord'; root.mkdir()
        root.chmod(0o755)  # Make the intentionally unsafe fixture independent of umask.
        with self.assertRaisesRegex(RuntimeError,'Unsafe owner or permissions'):
            with backend.profile_operation('test-private'): pass
        root.chmod(0o700)
        target=self.home/'other';target.touch();target.chmod(0o600)
        (root/'test-private.lock').symlink_to(target)
        with self.assertRaisesRegex(RuntimeError,'Unsafe per-user Kuyase profile lock'):
            with backend.profile_operation('test-private'): pass
        (root/'test-private.lock').unlink();root.rmdir()
        root.symlink_to(self.a,target_is_directory=True)
        with self.assertRaisesRegex(RuntimeError,'Unsafe per-user Kuyase coordination directory'):
            with backend.profile_operation('test-private'): pass
