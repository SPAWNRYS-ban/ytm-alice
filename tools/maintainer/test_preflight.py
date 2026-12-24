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
