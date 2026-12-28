#!/usr/bin/env python3
"""Test the production report gate in child processes, including ENOSPC."""
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

os.environ['ZFRP_SOAK_RUN'] = 'a' * 32
spec = importlib.util.spec_from_file_location('soak', Path(__file__).with_name('soak.py'))
soak = importlib.util.module_from_spec(spec)
spec.loader.exec_module(soak)


def child(mode, root):
    root = Path(root)
    gate = soak.ReportGate()
    def cleanup(): (root / 'cleanup-marker').write_text('deleted')
    try:
        if mode in ('fail', 'fail_after_rename'):
            failure = OSError(28, 'simulated ENOSPC')
            effect = failure if mode == 'fail' else [None, failure]
            with mock.patch.object(soak.os, 'fsync', side_effect=effect):
                gate.publish(root / 'result.json', {'execution_status': 'passed'})
        else:
            gate.publish(root / 'result.json', {'execution_status': 'passed'})
    finally:
        gate.cleanup_if_published(cleanup)


class ReportGateTest(unittest.TestCase):
    def run_child(self, mode):
        with tempfile.TemporaryDirectory() as root:
            result = subprocess.run([sys.executable, __file__, mode, root], capture_output=True, text=True, timeout=15)
            root = Path(root)
            if mode in ('fail', 'fail_after_rename'):
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('simulated ENOSPC', result.stderr)
                self.assertFalse((root / 'cleanup-marker').exists())
                self.assertEqual((root / 'result.json').exists(), mode == 'fail_after_rename')
                self.assertEqual(len(list(root.glob('.result.json.*.tmp'))), 1 if mode == 'fail' else 0)
            else:
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual(json.loads((root / 'result.json').read_text())['execution_status'], 'passed')
                self.assertEqual((root / 'cleanup-marker').read_text(), 'deleted')
                self.assertFalse(list(root.glob('.result.json.*.tmp')))

    def test_failed_write_retains_fixture(self): self.run_child('fail')
    def test_directory_sync_failure_retains_fixture(self): self.run_child('fail_after_rename')
    def test_successful_write_allows_cleanup(self): self.run_child('success')


if __name__ == '__main__':
    if len(sys.argv) == 3: child(sys.argv[1], sys.argv[2])
    else: unittest.main()
