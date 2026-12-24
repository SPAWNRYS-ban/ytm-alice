from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import preflight


@patch('preflight.shutil.which', return_value='/bin/tool')
@patch('preflight.works', return_value=True)
class ProbeTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)

    def test_marker(self, *_):
        marker = preflight.probe(self.home, mark=True)['marker']
        self.assertTrue(preflight.probe(self.home, verify=marker)['marker_found'])
        self.assertFalse(preflight.probe(self.home / 'new', verify=marker)['ready_for_bootstrap'])

    def test_missing_service(self, works, _):
        works.side_effect = [True, False]
        self.assertFalse(preflight.probe(self.home)['ready_for_bootstrap'])

    def test_missing_tool(self, _, which):
        which.side_effect = lambda name: name != 'adb'
        result = preflight.probe(self.home)
        self.assertEqual(result['missing'], ['adb'])
        self.assertFalse(result['ready_for_bootstrap'])

    def test_bad_directory(self, *_):
        self.assertFalse(preflight.probe(Path(__file__))['ready_for_bootstrap'])


    @patch('preflight.tcp_loopback', return_value=True)
    @patch('preflight.process_session', return_value=True)
    def test_process_backend_does_not_require_systemd(self, session, tcp, works, which):
        which.side_effect = lambda name: None if name in preflight.SYSTEMD_TOOLS else '/bin/tool'
        result = preflight.probe(self.home, backend='process', mark=True)
        self.assertTrue(result['ready_for_bootstrap'])
        self.assertIsNone(result['user_service'])
        self.assertTrue(result['tcp_loopback'])
        self.assertTrue(result['process_session'])
        self.assertTrue(preflight.probe(self.home, backend='process', verify=result['marker'])['ready_for_bootstrap'])
        self.assertFalse(preflight.probe(self.home / 'different', backend='process', verify=result['marker'])['ready_for_bootstrap'])
        self.assertFalse(preflight.probe(self.home, backend='systemd')['ready_for_bootstrap'])

    @patch('preflight.tcp_loopback', return_value=False)
    @patch('preflight.process_session', return_value=True)
    def test_process_backend_requires_tcp(self, *_):
        self.assertFalse(preflight.probe(self.home, backend='process')['ready_for_bootstrap'])

    @patch('preflight.tcp_loopback', return_value=True)
    @patch('preflight.process_session', return_value=False)
    def test_process_backend_requires_session(self, *_):
        self.assertFalse(preflight.probe(self.home, backend='process')['ready_for_bootstrap'])
