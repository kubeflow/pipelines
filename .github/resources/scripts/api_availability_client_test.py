"""Protocol checks for the bounded in-cluster API availability client."""

import importlib.util
import io
import json
import struct
import subprocess
import sys
import unittest
from contextlib import redirect_stdout
from itertools import pairwise
from pathlib import Path
from types import SimpleNamespace
from unittest import mock

CLIENT_PATH = Path(__file__).with_name('api-availability-client.py')
SPEC = importlib.util.spec_from_file_location(
    'api_availability_client', CLIENT_PATH
)
CLIENT = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(CLIENT)


class ListAvailabilityTest(unittest.TestCase):
    def test_ready_polls_cover_short_intervals_and_detect_failures(self):
        now_ms = 0
        starts = []

        def sleep(seconds):
            nonlocal now_ms
            now_ms += round(seconds * 1000)

        def list_pipelines(_):
            starts.append(now_ms)
            return 200 if len(starts) <= 8 else 503

        clock = SimpleNamespace(
            monotonic=lambda: now_ms / 1000,
            time_ns=lambda: now_ms * 1_000_000,
            sleep=sleep,
        )
        output = io.StringIO()
        with (
            mock.patch('builtins.open', mock.mock_open()),
            mock.patch.object(CLIENT, 'time', clock),
            mock.patch.object(CLIENT, 'benign_request', list_pipelines),
            redirect_stdout(output),
        ):
            result = CLIENT.run_benign()

        self.assertIn('READY ', output.getvalue())
        self.assertEqual(result, 1)
        self.assertIn('post_ready_failures=2 successes=8', output.getvalue())
        # A 40 ms response could fit between polls after the fifth success.
        for previous, current in pairwise(starts[4:]):
            self.assertLess(current - previous, 40)


class RecordingConnection:
    def __init__(self):
        self.path = None
        self.headers = {}
        self.parts = []

    def putrequest(self, method, path):
        self.path = (method, path)

    def putheader(self, key, value):
        self.headers[key.lower()] = value

    def endheaders(self):
        pass

    def send(self, data):
        self.parts.append(bytes(data))

    def getresponse(self):
        return SimpleNamespace(status=400, read=lambda size: b'invalid')

    def close(self):
        pass


class AvailabilityClientTest(unittest.TestCase):
    def test_multipart_request_sends_one_complete_file_part(self):
        connection = RecordingConnection()
        with mock.patch.object(
            CLIENT.http.client, 'HTTPConnection', return_value=connection
        ):
            status, response = CLIENT.multipart_request(b'dummy', 'small.yaml')
        body = b''.join(connection.parts)
        self.assertEqual(status, 400)
        self.assertEqual(response, b'invalid')
        self.assertEqual(
            connection.path,
            ('POST', '/apis/v2/pipelines/upload?namespace=kfp-audit-attacker'),
        )
        self.assertEqual(int(connection.headers['content-length']), len(body))
        self.assertIn(b'name="uploadfile"; filename="small.yaml"', body)
        self.assertIn(b'\r\n\r\ndummy\r\n', body)
        self.assertTrue(body.endswith(b'--kfp-audit-boundary--\r\n'))

    def test_zip_fixture_fits_application_limit(self):
        fixture = CLIENT.zip_directory_fixture()
        self.assertEqual(len(fixture), 33_554_400)
        self.assertLessEqual(len(fixture), 32 << 20)
        self.assertEqual(fixture[:4], b'PK\x01\x02')
        end = len(fixture) - 22
        self.assertEqual(fixture[end : end + 4], b'PK\x05\x06')
        self.assertEqual(struct.unpack_from('<I', fixture, end + 12)[0], end)

    def test_report_uses_gateway_workflow_field(self):
        with mock.patch.object(
            CLIENT, 'request_status', return_value=(400, b'error')
        ) as request:
            self.assertEqual(CLIENT.report_request(), (400, b'error'))
        path, body, content_type = request.call_args.args
        self.assertEqual(path, '/apis/v2/workflows')
        self.assertEqual(content_type, 'application/json')
        workflow = json.loads(body)
        self.assertTrue(workflow.startswith('{"kind": "Workflow"'))
        self.assertIn(
            '"metadata": {"namespace": "kfp-audit-attacker"', workflow
        )
        self.assertEqual(body.count(b'x'), 16 << 20)

    def test_zip_rejection_requires_directory_scan_evidence(self):
        for log in (
            '',
            'Failed to read a pipeline spec file: zip: not a valid zip file',
            'Failed to read a pipeline spec file: read: input/output error',
        ):
            with self.subTest(log=log), redirect_stdout(io.StringIO()):
                self.assertEqual(CLIENT.verify_zip_evidence(log), 1)
        with redirect_stdout(io.StringIO()):
            self.assertEqual(
                CLIENT.verify_zip_evidence(
                    'Failed to read a pipeline spec file: Error extracting pipeline '
                    'from the zip file. Expecting a pipeline.yaml file inside the zip. Got: '
                ),
                0,
            )

    def test_zip_evidence_cli_bounds_logs_and_does_not_print_them(self):
        marker = (
            'Failed to read a pipeline spec file: '
            'Expecting a pipeline.yaml file inside the zip'
        )
        for log, code in [(marker, 0), ('x' * 65536 + marker, 1)]:
            with self.subTest(code=code):
                result = subprocess.run(
                    [sys.executable, str(CLIENT_PATH), 'verify-zip'],
                    input=log,
                    text=True,
                    capture_output=True,
                    check=False,
                )
                self.assertEqual(result.returncode, code, result.stderr)
                self.assertNotIn(marker, result.stdout)
                self.assertIn('ZIP_EVIDENCE', result.stdout)

    def test_zip_public_error_is_only_a_handler_candidate(self):
        output = io.StringIO()
        with (
            redirect_stdout(output),
            mock.patch.object(
                CLIENT,
                'zip_request',
                return_value=(400, b'Failed to read a pipeline spec file'),
            ),
        ):
            self.assertEqual(CLIENT.run_attack('zip'), 0)
        self.assertIn('outcome=handler_candidate', output.getvalue())
        self.assertNotIn('outcome=handler_rejected', output.getvalue())

    def test_attack_needs_handler_marker_or_explicit_boundary(self):
        with redirect_stdout(io.StringIO()):
            with mock.patch.object(
                CLIENT,
                'report_request',
                return_value=(400, b'The workflow must have a name'),
            ):
                self.assertEqual(CLIENT.run_attack('report'), 0)
            with mock.patch.object(
                CLIENT, 'report_request', return_value=(403, b'denied')
            ):
                self.assertEqual(CLIENT.run_attack('report'), 0)
            with mock.patch.object(
                CLIENT, 'report_request', return_value=(500, b'gateway error')
            ):
                self.assertEqual(CLIENT.run_attack('report'), 1)
            with mock.patch.object(
                CLIENT,
                'oversized_multipart_request',
                return_value=(413, b'{"error_message":"File size too large"}'),
            ):
                self.assertEqual(CLIENT.run_attack('multipart'), 0)


if __name__ == '__main__':
    unittest.main()
