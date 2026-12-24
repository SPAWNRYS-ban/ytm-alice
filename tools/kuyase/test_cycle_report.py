"""Run from the repository root with Python 3.11+. No VM or firmware needed."""
import contextlib
import json
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path.cwd() / 'tools/kuyase'))
import lab
import process_backend as backend


class LatestCycleReport(unittest.TestCase):
    def test_failed_boot_does_not_inherit_previous_success(self):
        board = 'yandexmicro'
        with tempfile.TemporaryDirectory() as tmp, \
                patch.object(lab, 'LAB', Path(tmp)), \
                patch.object(lab, 'BACKEND', 'process'), \
                patch.object(backend, 'coordination_path', return_value=Path(tmp) / 'coord'), \
                patch.object(lab, 'isolated_adb', lambda _: contextlib.nullcontext()), \
                patch.object(lab, 'start', side_effect=RuntimeError('boot failed')), \
                patch.object(lab, 'stop'):
            reports = Path(tmp) / 'reports'
            reports.mkdir()
            names = ('version', 'status', 'web_info', 'web_state', 'native_aac_alsa')
            previous = {'time': '2026-01-01T00:00:00+0000', 'ok': True,
                        'checks': {name: {'ok': True} for name in names}}
            (reports / f'{board}.json').write_text(json.dumps(previous))
            with self.assertRaisesRegex(RuntimeError, 'boot failed'):
                lab.cycle(board, Path(tmp) / 'demo.yampkg')
            outcome = json.loads((reports / f'{board}-cycle.json').read_text())
            self.assertFalse(outcome['ok'])
            self.assertEqual(outcome['stage'], 'start')
            lab.report_matrix()
            latest = json.loads((reports / 'summary.json').read_text())[board]
            for key in ('app_ok', 'native_audio_ok'):
                with self.subTest(field=key):
                    self.assertIsNot(latest[key], True, 'stale PASS after failed boot')


if __name__ == '__main__':
    unittest.main()
