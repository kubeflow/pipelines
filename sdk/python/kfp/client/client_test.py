# Copyright 2022 The Kubeflow Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#      http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import json
import os
import socket
import sys
import tempfile
import textwrap
import threading
import time
import unittest
from logging import WARNING
from unittest.mock import MagicMock, Mock, patch

import kubernetes as k8s
import urllib3
import yaml
from absl.testing import parameterized
from google.protobuf import json_format

import kfp.server_api
from kfp.client import auth, client
from kfp.compiler import Compiler
from kfp.dsl import component, pipeline
from kfp.pipeline_spec import pipeline_spec_pb2


class TestRecurringRunAliases(parameterized.TestCase):
    @parameterized.parameters('delete', 'disable', 'enable')
    def test_job_alias_uses_recurring_run_service(self, operation):
        sdk_client = client.Client.__new__(client.Client)
        sdk_client._recurring_run_api = Mock(
            spec=kfp.server_api.RecurringRunServiceApi
        )
        service_method = getattr(
            sdk_client._recurring_run_api,
            f'recurring_run_service_{operation}_recurring_run',
        )
        with self.assertWarns(DeprecationWarning):
            result = getattr(sdk_client, f'{operation}_job')('run-id')
        service_method.assert_called_once_with(recurring_run_id='run-id')
        self.assertIs(result, service_method.return_value)

    def test_job_id_alias_uses_recurring_run_service(self):
        sdk_client = client.Client.__new__(client.Client)
        sdk_client._recurring_run_api = Mock(
            spec=kfp.server_api.RecurringRunServiceApi
        )
        with self.assertWarns(DeprecationWarning):
            sdk_client.get_recurring_run(recurring_run_id=None, job_id='run-id')
        sdk_client._recurring_run_api.recurring_run_service_get_recurring_run.assert_called_once_with(
            recurring_run_id='run-id'
        )

    def test_get_recurring_run_with_request_timeout(self):
        sdk_client = client.Client.__new__(client.Client)
        sdk_client._recurring_run_api = Mock(
            spec=kfp.server_api.RecurringRunServiceApi
        )
        sdk_client.get_recurring_run(
            recurring_run_id='run-id',
            _request_timeout=5,
        )
        call_kwargs = sdk_client._recurring_run_api.recurring_run_service_get_recurring_run.call_args[
            1
        ]
        self.assertEqual(call_kwargs['recurring_run_id'], 'run-id')
        self.assertEqual(call_kwargs['_request_timeout'], 5)

        sdk_client._recurring_run_api.reset_mock()
        sdk_client.get_recurring_run(
            recurring_run_id='run-id',
            _request_timeout=5.0,
        )
        call_kwargs = sdk_client._recurring_run_api.recurring_run_service_get_recurring_run.call_args[
            1
        ]
        self.assertEqual(call_kwargs['recurring_run_id'], 'run-id')
        self.assertEqual(call_kwargs['_request_timeout'], (5.0, 5.0))

        sdk_client._recurring_run_api.reset_mock()
        sdk_client.get_recurring_run(
            recurring_run_id='run-id',
            _request_timeout=client.DeadlineTimeout(
                deadline=time.monotonic() + 10.0
            ),
        )
        call_kwargs = sdk_client._recurring_run_api.recurring_run_service_get_recurring_run.call_args[
            1
        ]
        self.assertEqual(call_kwargs['recurring_run_id'], 'run-id')
        self.assertIsInstance(call_kwargs['_request_timeout'], tuple)
        self.assertEqual(len(call_kwargs['_request_timeout']), 2)
        self.assertAlmostEqual(
            call_kwargs['_request_timeout'][0], 10.0, delta=1.0
        )

        sdk_client._recurring_run_api.reset_mock()
        sdk_client.get_recurring_run(
            recurring_run_id='run-id',
            _request_timeout=(2.0, 8.0),
        )
        sdk_client._recurring_run_api.recurring_run_service_get_recurring_run.assert_called_once_with(
            recurring_run_id='run-id',
            _request_timeout=(2.0, 8.0),
        )

    def test_get_recurring_run_stalled_endpoint_elapsed_time(self):
        """Verify that get_recurring_run against a stalled endpoint bounds
        transport retries."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]
        accepted = threading.Event()

        def accept_and_stall():
            while True:
                try:
                    conn, _ = server_sock.accept()
                    accepted.set()
                except OSError:
                    break

        t = threading.Thread(target=accept_and_stall, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ) as ctx:
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=1,
                )
            elapsed = time.monotonic() - start
            self.assertTrue(
                accepted.is_set(), 'Expected socket connection to be accepted'
            )
            self.assertIn('Read timed out', str(ctx.exception))
            self.assertLess(
                elapsed,
                2.0,
                f'Expected timeout within deadline budget (< 2.0s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_deadline_retry_sleep_exceeding_deadline_raises(self):
        """Verify that DeadlineRetry.sleep aborts immediately when retry delay
        exceeds deadline."""
        retry_policy = client.DeadlineRetry(deadline=time.monotonic() + 1.0)
        fake_response = MagicMock()
        fake_response.headers = {'Retry-After': '30'}

        with self.assertRaises(urllib3.exceptions.MaxRetryError) as ctx:
            retry_policy.sleep(response=fake_response)

        self.assertIn('exceeds remaining deadline', str(ctx.exception))

    def test_get_recurring_run_connection_pool_isolation(self):
        """Verify that overlapping timed get_recurring_run calls do not leak
        deadline retry policies or mutate pool_manager.connection_pool_kw."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        call_a_entered = threading.Event()
        call_b_entered = threading.Event()
        release_b = threading.Event()
        release_a = threading.Event()

        def handle_conn(conn):
            try:
                req = conn.recv(4096)
                if b'/job-a' in req:
                    call_a_entered.set()
                    release_a.wait(timeout=2.0)
                    body = b'{"recurring_run_id": "job-a", "status": "ENABLED"}'
                else:
                    call_b_entered.set()
                    release_b.wait(timeout=2.0)
                    body = b'{"recurring_run_id": "job-b", "status": "ENABLED"}'
                conn.sendall(
                    f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                    + body
                )
            except OSError:
                pass
            finally:
                conn.close()

        def serve():
            while True:
                try:
                    conn, _ = server_sock.accept()
                    threading.Thread(
                        target=handle_conn, args=(conn,), daemon=True
                    ).start()
                except OSError:
                    break

        threading.Thread(target=serve, daemon=True).start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            orig_pm = sdk_client._recurring_run_api.api_client.rest_client.pool_manager
            orig_retries = orig_pm.connection_pool_kw.get('retries')
            self.assertIsNone(orig_retries)
            orig_pools_id = id(orig_pm.pools)

            results = {}
            errors = {}

            def run_a():
                try:
                    results['a'] = sdk_client.get_recurring_run(
                        recurring_run_id='job-a', _request_timeout=2.0
                    )
                except Exception as exc:
                    errors['a'] = exc

            def run_b():
                try:
                    results['b'] = sdk_client.get_recurring_run(
                        recurring_run_id='job-b', _request_timeout=3.0
                    )
                except Exception as exc:
                    errors['b'] = exc

            ta = threading.Thread(target=run_a, daemon=True)
            tb = threading.Thread(target=run_b, daemon=True)
            ta.start()
            self.assertTrue(call_a_entered.wait(timeout=2.0))
            # While A is in flight, shared connection_pool_kw must still be untouched.
            self.assertNotIn('retries', orig_pm.connection_pool_kw)

            tb.start()
            self.assertTrue(call_b_entered.wait(timeout=2.0))
            # While both A and B are in flight, shared connection_pool_kw must still be untouched.
            self.assertNotIn('retries', orig_pm.connection_pool_kw)

            release_a.set()
            ta.join(timeout=2.0)
            self.assertNotIn('retries', orig_pm.connection_pool_kw)

            release_b.set()
            tb.join(timeout=2.0)

            self.assertEqual(errors, {})
            self.assertEqual(results['a'].recurring_run_id, 'job-a')
            self.assertEqual(results['b'].recurring_run_id, 'job-b')
            self.assertEqual(
                orig_pm.connection_pool_kw.get('retries'), orig_retries
            )
            self.assertEqual(id(orig_pm.pools), orig_pools_id)
        finally:
            release_a.set()
            release_b.set()
            server_sock.close()

    def test_get_recurring_run_retry_bounded_by_dynamic_deadline(self):
        """Verify that a multi-attempt retry sequence dynamically shrinks
        subsequent attempt timeouts to remain within the total deadline."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        def accept_and_retry_sequence():
            try:
                conn1, _ = server_sock.accept()
                conn1.recv(1024)
                time.sleep(0.7)
                conn1.close()

                conn2, _ = server_sock.accept()
                conn2.recv(1024)
                time.sleep(5.0)
                conn2.close()
            except Exception:
                pass

        t = threading.Thread(target=accept_and_retry_sequence, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=1,
                )
            elapsed = time.monotonic() - start
            self.assertLess(
                elapsed,
                1.3,
                f'Expected multi-attempt retry to terminate within deadline budget (< 1.3s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_get_recurring_run_slow_streamed_body_bounded_by_deadline(self):
        """Verify that streaming a valid response body in small slow chunks is
        bounded by the overall deadline."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        def stream_slow_body():
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                try:
                    conn.recv(1024)
                    body = (
                        b'{"recurring_run_id": "test-job", "status": "ENABLED"}'
                    )
                    conn.sendall(
                        f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                    )
                    for i in range(0, len(body), 4):
                        time.sleep(0.65)
                        conn.sendall(body[i : i + 4])
                except OSError:
                    pass
                finally:
                    conn.close()

        t = threading.Thread(target=stream_slow_body, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=1,
                )
            elapsed = time.monotonic() - start
            self.assertLess(
                elapsed,
                1.4,
                f'Expected slow streamed body to abort at deadline (< 1.4s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_get_recurring_run_slow_chunked_body_bounded_by_deadline(self):
        """Verify that chunked transfer-encoding responses streamed in small
        slow chunks are bounded by the overall deadline."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        def stream_slow_chunked():
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                try:
                    conn.recv(1024)
                    body = (
                        b'{"recurring_run_id": "test-job", "status": "ENABLED"}'
                    )
                    conn.sendall(
                        b'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n'
                    )
                    for i in range(0, len(body), 4):
                        time.sleep(0.65)
                        piece = body[i : i + 4]
                        conn.sendall(
                            f'{len(piece):x}\r\n'.encode() + piece + b'\r\n'
                        )
                    conn.sendall(b'0\r\n\r\n')
                except OSError:
                    pass
                finally:
                    conn.close()

        t = threading.Thread(target=stream_slow_chunked, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=1,
                )
            elapsed = time.monotonic() - start
            self.assertLess(
                elapsed,
                1.4,
                f'Expected slow chunked body to abort at deadline (< 1.4s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_get_recurring_run_preserves_shorter_caller_read_timeout(self):
        """Verify that a stricter caller read timeout like (2, 0.1) is enforced
        even when the overall deadline is longer."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        def handle_delayed(conn, delay):
            try:
                conn.recv(1024)
                time.sleep(delay)
                body = b'{"recurring_run_id": "test-job", "status": "ENABLED"}'
                conn.sendall(
                    f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                    + body
                )
            except OSError:
                pass
            finally:
                conn.close()

        delay_holder = [1.2]

        def delayed_response():
            while True:
                try:
                    conn, _ = server_sock.accept()
                    threading.Thread(
                        target=handle_delayed,
                        args=(conn, delay_holder[0]),
                        daemon=True,
                    ).start()
                except OSError:
                    break

        t = threading.Thread(target=delayed_response, daemon=True)
        t.start()

        try:
            # With default retries, 4 attempts * 0.1s read timeout fails well before 1.2s delay.
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=(2, 0.1),
                )
            elapsed = time.monotonic() - start
            self.assertLess(
                elapsed,
                0.95,
                f'Expected shorter caller read timeout to reject 1.2s response (< 0.95s), got {elapsed:.2f}s',
            )

            # With retries disabled, a single 0.1s read timeout fails well before 0.6s delay.
            delay_holder[0] = 0.6
            sdk_client._recurring_run_api.api_client.rest_client.pool_manager.connection_pool_kw[
                'retries'
            ] = urllib3.Retry(total=0)
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=(2, 0.1),
                )
            elapsed = time.monotonic() - start
            self.assertLess(
                elapsed,
                0.4,
                f'Expected single-attempt read timeout to reject 600ms response (< 0.40s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_get_recurring_run_preserves_pool_retries_disabled(self):
        """Verify that Retry(total=0) configured on the pool manager prevents
        retries on timed get_recurring_run calls."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]
        request_count = 0

        def disconnect_first_then_succeed():
            nonlocal request_count
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                try:
                    conn.recv(1024)
                    request_count += 1
                    if request_count > 1:
                        body = b'{"recurring_run_id": "test-job", "status": "ENABLED"}'
                        conn.sendall(
                            f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                            + body
                        )
                except OSError:
                    pass
                finally:
                    conn.close()

        t = threading.Thread(target=disconnect_first_then_succeed, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            pm = sdk_client._recurring_run_api.api_client.rest_client.pool_manager
            pm.connection_pool_kw['retries'] = urllib3.Retry(total=0)

            with self.assertRaises(urllib3.exceptions.MaxRetryError):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=2,
                )
            self.assertEqual(request_count, 1)
        finally:
            server_sock.close()

    def test_get_recurring_run_fragmented_headers_bounded_by_deadline(self):
        """Verify that valid response headers arriving in small fragments are
        bounded by the overall deadline."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        def send_fragmented_headers():
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                try:
                    conn.recv(1024)
                    body = (
                        b'{"recurring_run_id": "test-job", "status": "ENABLED"}'
                    )
                    header_fragments = [
                        b'HTTP/1.1 200 OK\r\n',
                        b'Content-Type: application/json\r\n',
                        b'X-Slow-Header-1: one\r\n',
                        b'X-Slow-Header-2: two\r\n',
                        b'X-Slow-Header-3: three\r\n',
                        f'Content-Length: {len(body)}\r\n\r\n'.encode(),
                    ]
                    for idx, fragment in enumerate(header_fragments):
                        if idx > 0:
                            time.sleep(0.35)
                        conn.sendall(fragment)
                    conn.sendall(body)
                except OSError:
                    pass
                finally:
                    conn.close()

        t = threading.Thread(target=send_fragmented_headers, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=1,
                )
            elapsed = time.monotonic() - start
            self.assertLess(
                elapsed,
                1.35,
                f'Expected fragmented headers to abort at deadline (< 1.35s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_get_recurring_run_fragmented_chunk_header_bounded_by_deadline(
        self,
    ):
        """Verify that valid chunk-length headers and framing arriving in
        pieces are bounded by the overall deadline."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        def send_fragmented_chunk_headers():
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                try:
                    conn.recv(1024)
                    body = (
                        b'{"recurring_run_id": "test-job", "status": "ENABLED"}'
                    )
                    conn.sendall(
                        b'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n'
                    )
                    chunk_hex = f'{len(body):x}'.encode()
                    framing_fragments = [
                        chunk_hex[:1],
                        chunk_hex[1:],
                        b'\r',
                        b'\n',
                        body[:10],
                        body[10:],
                        b'\r\n',
                        b'0\r\n\r\n',
                    ]
                    for fragment in framing_fragments:
                        if fragment:
                            time.sleep(0.35)
                            conn.sendall(fragment)
                except OSError:
                    pass
                finally:
                    conn.close()

        t = threading.Thread(target=send_fragmented_chunk_headers, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=1,
                )
            elapsed = time.monotonic() - start
            self.assertLess(
                elapsed,
                1.35,
                f'Expected fragmented chunk headers to abort at deadline (< 1.35s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_get_recurring_run_preserves_pool_total_timeout(self):
        """Verify that a stricter connection-pool total timeout is enforced
        even when connect, read, and _request_timeout are larger."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]
        request_count = 0

        def delayed_response():
            nonlocal request_count
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                try:
                    conn.recv(1024)
                    request_count += 1
                    time.sleep(0.36)
                    body = (
                        b'{"recurring_run_id": "test-job", "status": "ENABLED"}'
                    )
                    conn.sendall(
                        f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                        + body
                    )
                except OSError:
                    pass
                finally:
                    conn.close()

        t = threading.Thread(target=delayed_response, daemon=True)
        t.start()

        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            pm = sdk_client._recurring_run_api.api_client.rest_client.pool_manager
            pm.connection_pool_kw['timeout'] = urllib3.Timeout(
                total=0.1, connect=1, read=1
            )
            pm.connection_pool_kw['retries'] = urllib3.Retry(total=0)

            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=1,
                )
            elapsed = time.monotonic() - start
            self.assertEqual(request_count, 1)
            self.assertLess(
                elapsed,
                0.3,
                f'Expected pool total=0.1s to abort 360ms response (< 0.30s), got {elapsed:.2f}s',
            )
        finally:
            server_sock.close()

    def test_get_recurring_run_https_proxy_connect_bounded_by_deadline(self):
        """Verify that HTTPS proxy CONNECT response header reads are bounded by
        the overall deadline even when headers arrive one byte at a time."""
        proxy_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        proxy_sock.bind(('127.0.0.1', 0))
        proxy_sock.listen(5)
        proxy_port = proxy_sock.getsockname()[1]
        saw_connect = threading.Event()
        stop_server = threading.Event()

        def serve_slow_proxy():
            while not stop_server.is_set():
                try:
                    conn, _ = proxy_sock.accept()
                except OSError:
                    break
                try:
                    req = conn.recv(1024)
                    if req.startswith(b'CONNECT '):
                        saw_connect.set()
                    headers = (
                        b'HTTP/1.1 200 Connection established\r\n'
                        b'Proxy-Agent: slow-test-proxy\r\n\r\n'
                    )
                    for i in range(len(headers)):
                        if stop_server.is_set():
                            break
                        conn.sendall(headers[i : i + 1])
                        time.sleep(0.07)
                except OSError:
                    pass
                finally:
                    conn.close()

        threading.Thread(target=serve_slow_proxy, daemon=True).start()

        proxy_pm = urllib3.ProxyManager(f'http://127.0.0.1:{proxy_port}')
        try:
            sdk_client = client.Client(
                host='https://127.0.0.1:8443', namespace='test-ns'
            )
            sdk_client._recurring_run_api.api_client.rest_client.pool_manager = proxy_pm

            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='test-job',
                    _request_timeout=0.18,
                )
            elapsed = time.monotonic() - start
            self.assertTrue(saw_connect.is_set())
            self.assertLess(
                elapsed,
                0.35,
                f'Expected CONNECT negotiation to abort near 180ms (< 0.35s), got {elapsed:.2f}s',
            )
        finally:
            stop_server.set()
            proxy_pm.clear()
            proxy_sock.close()

    def test_get_recurring_run_blocking_pool_checkout_bounded_by_deadline(
        self,
    ):
        """Verify that checking out a connection from an exhausted blocking
        pool respects the remaining deadline instead of blocking until
        release."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]

        first_in_flight = threading.Event()
        release_first = threading.Event()
        first_finished = threading.Event()

        def handle_conn(conn):
            try:
                req = conn.recv(4096)
                if b'/holder-job' in req:
                    first_in_flight.set()
                    release_first.wait(timeout=3.0)
                    body = b'{"recurring_run_id": "holder-job", "status": "ENABLED"}'
                else:
                    body = b'{"recurring_run_id": "after-job", "status": "ENABLED"}'
                conn.sendall(
                    f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                    + body
                )
            except OSError:
                pass
            finally:
                conn.close()

        def serve():
            while True:
                try:
                    conn, _ = server_sock.accept()
                    threading.Thread(
                        target=handle_conn, args=(conn,), daemon=True
                    ).start()
                except OSError:
                    break

        threading.Thread(target=serve, daemon=True).start()

        blocking_pm = urllib3.PoolManager(maxsize=1, block=True)
        try:
            sdk_client = client.Client(
                host=f'http://127.0.0.1:{port}', namespace='test-ns'
            )
            sdk_client._recurring_run_api.api_client.rest_client.pool_manager = blocking_pm

            holder_result = {}
            holder_errors = {}

            def run_holder():
                try:
                    holder_result['run'] = sdk_client.get_recurring_run(
                        recurring_run_id='holder-job', _request_timeout=3.0
                    )
                except Exception as exc:
                    holder_errors['err'] = exc
                finally:
                    first_finished.set()

            holder_thread = threading.Thread(target=run_holder, daemon=True)
            holder_thread.start()
            self.assertTrue(first_in_flight.wait(timeout=2.0))

            start = time.monotonic()
            with self.assertRaises(
                (
                    urllib3.exceptions.MaxRetryError,
                    urllib3.exceptions.TimeoutError,
                )
            ):
                sdk_client.get_recurring_run(
                    recurring_run_id='blocked-job',
                    _request_timeout=0.15,
                )
            elapsed = time.monotonic() - start

            self.assertFalse(
                first_finished.is_set(),
                'Timed call waited until the holder released the connection',
            )
            self.assertLess(
                elapsed,
                0.35,
                f'Expected pool checkout timeout near 150ms (< 0.35s), got {elapsed:.2f}s',
            )

            release_first.set()
            holder_thread.join(timeout=2.0)
            self.assertEqual(holder_errors, {})
            self.assertEqual(
                holder_result['run'].recurring_run_id, 'holder-job'
            )

            after = sdk_client.get_recurring_run(
                recurring_run_id='after-job', _request_timeout=1.0
            )
            self.assertEqual(after.recurring_run_id, 'after-job')
        finally:
            release_first.set()
            blocking_pm.clear()
            server_sock.close()


class TestValidatePipelineName(parameterized.TestCase):
    @parameterized.parameters(
        [
            'pipeline',
            'my-pipeline',
            'my-pipeline-1',
            '1pipeline',
            'pipeline1',
            'my_pipeline',
            "person's-pipeline",
            'my pipeline',
            'pipeline.yaml',
        ]
    )
    def test_valid(self, name: str):
        client.validate_pipeline_display_name(name)

    @parameterized.parameters(['', '   ', '\t'])
    def test_invalid(self, name: str):
        with self.assertRaisesRegex(
            ValueError,
            'Invalid pipeline name. Pipeline name cannot be empty or contain only whitespace.',
        ):
            client.validate_pipeline_display_name(name)


class TestRuntimeConfigEnableCaching(parameterized.TestCase):
    """The server treats an unset enable_caching differently from false."""

    @parameterized.parameters(
        (None, {}),
        (False, {'enable_caching': False}),
        (True, {'enable_caching': True}),
    )
    def test_serialization_keeps_false_and_omits_unset(
        self, enable_caching, expected
    ):
        config = kfp.server_api.V2RuntimeConfig(enable_caching=enable_caching)
        self.assertEqual(
            kfp.server_api.ApiClient().sanitize_for_serialization(config),
            expected,
        )


class TestOverrideCachingOptions(parameterized.TestCase):
    def test_override_caching_of_multiple_components(self):

        @component
        def hello_word(text: str) -> str:
            return text

        @component
        def to_lower(text: str) -> str:
            return text.lower()

        @pipeline(
            name='sample two-step pipeline',
            description='a minimal two-step pipeline',
        )
        def pipeline_with_two_component(text: str = 'hi there'):

            component_1 = hello_word(text=text).set_caching_options(True)
            component_2 = to_lower(text=component_1.output).set_caching_options(
                False
            )

        with tempfile.TemporaryDirectory() as tempdir:
            temp_filepath = os.path.join(tempdir, 'hello_world_pipeline.yaml')
            Compiler().compile(
                pipeline_func=pipeline_with_two_component,
                package_path=temp_filepath,
            )

            with open(temp_filepath, 'r') as f:
                pipeline_obj = yaml.safe_load(f)
                pipeline_spec = json_format.ParseDict(
                    pipeline_obj, pipeline_spec_pb2.PipelineSpec()
                )
                client._override_caching_options(pipeline_spec, True)
                pipeline_obj = json_format.MessageToDict(pipeline_spec)
                self.assertTrue(
                    pipeline_obj['root']['dag']['tasks']['hello-word'][
                        'cachingOptions'
                    ]['enableCache']
                )
                self.assertTrue(
                    pipeline_obj['root']['dag']['tasks']['to-lower'][
                        'cachingOptions'
                    ]['enableCache']
                )
                self.assertFalse(
                    'cacheKey'
                    in pipeline_obj['root']['dag']['tasks']['hello-word'][
                        'cachingOptions'
                    ]
                )
                self.assertFalse(
                    'cacheKey'
                    in pipeline_obj['root']['dag']['tasks']['to-lower'][
                        'cachingOptions'
                    ]
                )

    def test_override_cache_key(self):

        @component
        def hello_word(text: str) -> str:
            return text

        @component
        def to_lower(text: str) -> str:
            return text.lower()

        @pipeline(
            name='sample two-step pipeline',
            description='a minimal two-step pipeline',
        )
        def pipeline_with_two_component(text: str = 'hi there'):
            component_1 = hello_word(text=text).set_caching_options(True)
            component_2 = to_lower(text=component_1.output).set_caching_options(
                False
            )

        with tempfile.TemporaryDirectory() as tempdir:
            temp_filepath = os.path.join(tempdir, 'hello_world_pipeline.yaml')
            Compiler().compile(
                pipeline_func=pipeline_with_two_component,
                package_path=temp_filepath,
            )

            with open(temp_filepath, 'r') as f:
                pipeline_obj = yaml.safe_load(f)
                pipeline_spec = json_format.ParseDict(
                    pipeline_obj, pipeline_spec_pb2.PipelineSpec()
                )
                client._override_caching_options(
                    pipeline_spec, True, cache_key='OVERRIDE_KEY'
                )
                pipeline_obj = json_format.MessageToDict(pipeline_spec)
                self.assertTrue(
                    pipeline_obj['root']['dag']['tasks']['hello-word'][
                        'cachingOptions'
                    ]['enableCache']
                )
                self.assertEqual(
                    pipeline_obj['root']['dag']['tasks']['hello-word'][
                        'cachingOptions'
                    ]['cacheKey'],
                    'OVERRIDE_KEY',
                )
                self.assertTrue(
                    pipeline_obj['root']['dag']['tasks']['to-lower'][
                        'cachingOptions'
                    ]['enableCache']
                )
                self.assertEqual(
                    pipeline_obj['root']['dag']['tasks']['to-lower'][
                        'cachingOptions'
                    ]['cacheKey'],
                    'OVERRIDE_KEY',
                )

    @parameterized.parameters(True, False, None)
    def test_submitted_spec_overrides_tasks_in_nested_dags(
        self, enable_caching
    ):
        from kfp import dsl

        # Compile every task with the opposite of the override, so a task the
        # override misses keeps a detectably wrong value.
        compiled = not enable_caching if enable_caching is not None else False

        @component
        def echo(msg: str) -> str:
            return msg

        @pipeline
        def inner():
            echo(msg='inner').set_caching_options(compiled)

        @pipeline
        def middle():
            echo(msg='middle').set_caching_options(compiled)
            inner()

        @pipeline
        def nested(flag: str = 'yes'):
            exit_task = echo(msg='exit').set_caching_options(compiled)
            with dsl.ExitHandler(exit_task):
                echo(msg='root').set_caching_options(compiled)
                with dsl.If(flag == 'yes'):
                    echo(msg='if').set_caching_options(compiled)
                    with dsl.ParallelFor(['a', 'b']) as item:
                        echo(msg=item).set_caching_options(compiled)
                    inner()
                middle()

        with tempfile.TemporaryDirectory() as tempdir:
            package_path = os.path.join(tempdir, 'pipeline.yaml')
            Compiler().compile(pipeline_func=nested, package_path=package_path)
            compiled_spec = client._extract_pipeline_yaml(
                package_path
            ).to_dict()
            job_config = client.Client.__new__(
                client.Client
            )._create_job_config(
                params={},
                pipeline_package_path=package_path,
                pipeline_id=None,
                version_id=None,
                enable_caching=enable_caching,
                cache_key=None,
                pipeline_root=None,
            )

        if enable_caching is None:
            self.assertEqual(job_config.pipeline_spec, compiled_spec)
            return

        spec = json_format.ParseDict(
            job_config.pipeline_spec, pipeline_spec_pb2.PipelineSpec()
        )
        dags = {'root': spec.root.dag}
        dags.update(
            (name, comp.dag)
            for name, comp in spec.components.items()
            if comp.HasField('dag')
        )
        executor_tasks = []
        for dag_name, dag in dags.items():
            for task_name, task in dag.tasks.items():
                self.assertTrue(
                    task.HasField('caching_options'), f'{dag_name}/{task_name}'
                )
                self.assertEqual(
                    task.caching_options.enable_cache,
                    enable_caching,
                    f'{dag_name}/{task_name}',
                )
                if not spec.components[task.component_ref.name].HasField('dag'):
                    executor_tasks.append(f'{dag_name}/{task_name}')
        # Exit task, guarded root task, If, ParallelFor body, middle, and
        # inner twice (from If and from middle).
        self.assertLen(executor_tasks, 7)

    def test_override_visits_shared_dag_once_and_ignores_unreachable(self):
        spec = json_format.ParseDict(
            {
                'root': {
                    'dag': {
                        'tasks': {
                            'a': {'componentRef': {'name': 'comp-shared'}},
                            'b': {'componentRef': {'name': 'comp-shared'}},
                            'c': {'componentRef': {'name': 'comp-missing'}},
                        }
                    }
                },
                'components': {
                    'comp-shared': {
                        'dag': {
                            'tasks': {
                                'leaf': {
                                    'componentRef': {'name': 'comp-leaf'},
                                    'cachingOptions': {'enableCache': True},
                                }
                            }
                        }
                    },
                    'comp-leaf': {'executorLabel': 'exec-leaf'},
                    'comp-unused': {
                        'dag': {
                            'tasks': {
                                't': {
                                    'componentRef': {'name': 'comp-leaf'},
                                    'cachingOptions': {'enableCache': True},
                                }
                            }
                        }
                    },
                },
            },
            pipeline_spec_pb2.PipelineSpec(),
        )

        client._override_caching_options(spec, False)

        self.assertFalse(
            spec.components['comp-shared']
            .dag.tasks['leaf']
            .caching_options.enable_cache
        )
        self.assertTrue(
            spec.components['comp-unused']
            .dag.tasks['t']
            .caching_options.enable_cache
        )
        self.assertNotIn('comp-missing', spec.components)


class TestExtractPipelineYAML(parameterized.TestCase):
    def test_extract_pipeline_yaml_single_doc(self):

        with tempfile.TemporaryDirectory() as tempdir:
            temp_filepath = os.path.join(tempdir, 'single_doc_pipeline.yaml')
            with open(temp_filepath, 'w') as f:
                f.write(
                    textwrap.dedent("""
                        components:
                          comp-foo:
                            executorLabel: exec-foo
                        deploymentSpec:
                          executors:
                            exec-foo:
                              container:
                                command:
                                - sh
                                - -c
                                - cat /data/file.txt
                                image: alpine
                        pipelineInfo:
                          name: my-pipeline
                        root:
                          dag:
                            tasks:
                              foo:
                                componentRef:
                                  name: comp-foo
                                taskInfo:
                                  name: foo
                        schemaVersion: 2.1.0
                        sdkVersion: kfp-2.0.0-beta.13
                        """)
                )

            pipeline_dict = client._extract_pipeline_yaml(
                temp_filepath
            ).to_dict()
            self.assertEqual(
                'my-pipeline', pipeline_dict['pipelineInfo']['name']
            )

    def test_extract_pipeline_yaml_multiple_docs(self):

        with tempfile.TemporaryDirectory() as tempdir:
            temp_filepath = os.path.join(tempdir, 'multi_docs_pipeline.yaml')
            with open(temp_filepath, 'w') as f:
                f.write(
                    textwrap.dedent("""
                        components:
                          comp-foo:
                            executorLabel: exec-foo
                        deploymentSpec:
                          executors:
                            exec-foo:
                              container:
                                command:
                                - sh
                                - -c
                                - cat /data/file.txt
                                image: alpine
                        pipelineInfo:
                          name: my-pipeline
                        root:
                          dag:
                            tasks:
                              foo:
                                componentRef:
                                  name: comp-foo
                                taskInfo:
                                  name: foo
                        schemaVersion: 2.1.0
                        sdkVersion: kfp-2.0.0-beta.13
                        ---
                        platforms:
                          kubernetes:
                            deploymentSpec:
                              executors:
                                exec-foo:
                                  pvcMount:
                                  - mountPath: /data
                                    constant: my-pvc
                        """)
                )

            pipeline_dict = client._extract_pipeline_yaml(
                temp_filepath
            ).to_dict()
            self.assertEqual(
                'my-pipeline',
                pipeline_dict['pipeline_spec']['pipelineInfo']['name'],
            )
            self.assertEqual(
                'my-pvc',
                pipeline_dict['platform_spec']['platforms']['kubernetes'][
                    'deploymentSpec'
                ]['executors']['exec-foo']['pvcMount'][0]['constant'],
            )


class TestClient(parameterized.TestCase):
    def setUp(self):
        self.client = client.Client(namespace='ns1')

    def test_wait_for_run_completion_invalid_token_should_raise_error(self):
        with self.assertRaises(kfp.server_api.ApiException):
            with patch.object(
                self.client._run_api,
                'run_service_get_run',
                side_effect=kfp.server_api.ApiException,
            ) as mock_get_run:
                self.client.wait_for_run_completion(
                    run_id='foo', timeout=1, sleep_duration=0
                )
                mock_get_run.assert_called_once()

    def test_wait_for_run_completion_expired_access_token(self):
        with patch.object(
            self.client._run_api, 'run_service_get_run'
        ) as mock_get_run:
            # We need to iterate through multiple side effects in order to test this logic.
            mock_get_run.side_effect = [
                Mock(state='unknown state'),
                kfp.server_api.ApiException(status=401),
                Mock(state='succeeded'),
            ]

            with patch.object(
                self.client, '_refresh_api_client_token', return_value=True
            ) as mock_refresh_api_client_token:
                self.client.wait_for_run_completion(
                    run_id='foo', timeout=1, sleep_duration=0
                )
                mock_get_run.assert_called_with(run_id='foo')
                mock_refresh_api_client_token.assert_called_once()

    def test_wait_for_run_completion_valid_token(self):
        with patch.object(
            self.client._run_api, 'run_service_get_run'
        ) as mock_get_run:
            mock_get_run.return_value = Mock(state='succeeded')
            response = self.client.wait_for_run_completion(
                run_id='foo', timeout=1, sleep_duration=0
            )
            mock_get_run.assert_called_once_with(run_id='foo')
            assert response == mock_get_run.return_value

    def test_wait_for_run_completion_canceled_run(self):
        with patch.object(
            self.client._run_api, 'run_service_get_run'
        ) as mock_get_run:
            mock_get_run.return_value = Mock(state='CANCELED')
            response = self.client.wait_for_run_completion(
                run_id='foo', timeout=1, sleep_duration=0
            )
            mock_get_run.assert_called_once_with(run_id='foo')
            assert response == mock_get_run.return_value

    def test_wait_for_run_completion_run_timeout_should_raise_error(self):
        with self.assertRaises(TimeoutError):
            with patch.object(
                self.client._run_api, 'run_service_get_run'
            ) as mock_get_run:
                mock_get_run.return_value = Mock(run=Mock(status='foo'))
                self.client.wait_for_run_completion(
                    run_id='foo', timeout=1, sleep_duration=0
                )
                mock_get_run.assert_called_once_with(run_id='foo')

    @parameterized.parameters(None, 'test-ns')
    def test_get_pipeline_id_passes_namespace(self, namespace):
        with patch.object(
            self.client._pipelines_api, 'pipeline_service_list_pipelines'
        ) as mock_list_pipelines:
            mock_list_pipelines.return_value = Mock(
                pipelines=[Mock(pipeline_id='pipeline-id')]
            )

            pipeline_id = self.client.get_pipeline_id(
                'test-pipeline', namespace=namespace
            )

            self.assertEqual(pipeline_id, 'pipeline-id')
            mock_list_pipelines.assert_called_once()
            self.assertEqual(
                mock_list_pipelines.call_args.kwargs['namespace'], namespace
            )
            pipeline_filter = json.loads(
                mock_list_pipelines.call_args.kwargs['filter']
            )
            self.assertEqual(
                pipeline_filter['predicates'][0]['stringValue'], 'test-pipeline'
            )

    def test_get_pipeline_id_returns_none_when_not_found(self):
        with patch.object(
            self.client._pipelines_api, 'pipeline_service_list_pipelines'
        ) as mock_list_pipelines:
            mock_list_pipelines.return_value = Mock(pipelines=None)

            self.assertIsNone(
                self.client.get_pipeline_id(
                    'test-pipeline', namespace='test-ns'
                )
            )

    def test_get_pipeline_id_raises_when_name_is_not_unique(self):
        with patch.object(
            self.client._pipelines_api, 'pipeline_service_list_pipelines'
        ) as mock_list_pipelines:
            mock_list_pipelines.return_value = Mock(
                pipelines=[Mock(pipeline_id='a'), Mock(pipeline_id='b')]
            )

            with self.assertRaisesRegex(ValueError, 'Multiple pipelines'):
                self.client.get_pipeline_id(
                    'test-pipeline', namespace='test-ns'
                )

    def test_run_pipeline_sends_namespace_without_experiment(self):
        # The server resolves the namespace's default experiment when
        # experiment_id is omitted, so both fields must reach the request.
        with patch.object(
            self.client._run_api, 'run_service_create_run'
        ) as mock_create:
            self.client.run_pipeline(
                job_name='run1',
                namespace='ns1',
                pipeline_id='p1',
            )

            run = mock_create.call_args.kwargs['run']
            self.assertEqual(run.namespace, 'ns1')
            self.assertIsNone(run.experiment_id)

    def test_run_pipeline_keeps_positional_experiment_id(self):
        # experiment_id stays the first parameter, so existing positional
        # callers are unaffected.
        with patch.object(
            self.client._run_api, 'run_service_create_run'
        ) as mock_create:
            self.client.run_pipeline('exp1', 'run1', pipeline_id='p1')

            run = mock_create.call_args.kwargs['run']
            self.assertEqual(run.experiment_id, 'exp1')
            self.assertIsNone(run.namespace)

    def test_run_pipeline_keeps_later_positional_arguments(self):
        # namespace is appended rather than inserted, so a caller passing
        # pipeline_root positionally still sets the pipeline root.
        with patch.object(
            self.client._run_api, 'run_service_create_run'
        ) as mock_create:
            self.client.run_pipeline(
                'exp1', 'run1', None, {}, 'p1', 'v1', 'gs://bucket/root'
            )

            run = mock_create.call_args.kwargs['run']
            self.assertEqual(
                run.runtime_config.pipeline_root, 'gs://bucket/root'
            )
            self.assertIsNone(run.namespace)

    def test_create_recurring_run_keeps_later_positional_arguments(self):
        # The same for recurring runs: interval_second must not shift onto
        # another parameter.
        with patch.object(
            self.client._recurring_run_api,
            'recurring_run_service_create_recurring_run',
        ) as mock_create:
            self.client.create_recurring_run(
                'exp1', 'recurring1', None, None, None, 3600, pipeline_id='p1'
            )

            recurring_run = mock_create.call_args.kwargs['recurring_run']
            self.assertEqual(
                recurring_run.trigger.periodic_schedule.interval_second, 3600
            )
            self.assertIsNone(recurring_run.namespace)

    def test_create_recurring_run_sends_namespace_without_experiment(self):
        with patch.object(
            self.client._recurring_run_api,
            'recurring_run_service_create_recurring_run',
        ) as mock_create:
            self.client.create_recurring_run(
                job_name='recurring1',
                namespace='ns1',
                pipeline_id='p1',
                interval_second=3600,
            )

            recurring_run = mock_create.call_args.kwargs['recurring_run']
            self.assertEqual(recurring_run.namespace, 'ns1')
            self.assertIsNone(recurring_run.experiment_id)

    def test_run_pipeline_requires_job_name(self):
        # job_name only defaults to None because experiment_id precedes it;
        # an empty name reaches the server as a 500, so reject it locally.
        with patch.object(
            self.client._run_api, 'run_service_create_run'
        ) as mock_create:
            for job_name in (None, ''):
                with self.assertRaisesRegex(
                    ValueError, 'job_name is required.'
                ):
                    self.client.run_pipeline(
                        job_name=job_name,
                        namespace='ns1',
                        pipeline_id='p1',
                    )

            mock_create.assert_not_called()

    def test_create_recurring_run_requires_job_name(self):
        with patch.object(
            self.client._recurring_run_api,
            'recurring_run_service_create_recurring_run',
        ) as mock_create:
            for job_name in (None, ''):
                with self.assertRaisesRegex(
                    ValueError, 'job_name is required.'
                ):
                    self.client.create_recurring_run(
                        job_name=job_name,
                        namespace='ns1',
                        pipeline_id='p1',
                        interval_second=3600,
                    )

            mock_create.assert_not_called()

    def test_run_pipeline_sends_plugins_input(self):
        plugins_input = {'mlflow': {'experiment_name': 'exp'}}
        with patch.object(
            self.client._run_api, 'run_service_create_run'
        ) as mock_create:
            self.client.run_pipeline(
                job_name='run1',
                pipeline_id='p1',
                plugins_input=plugins_input,
            )

            run = mock_create.call_args.kwargs['run']
            self.assertEqual(run.plugins_input, plugins_input)

    def test_run_pipeline_omits_plugins_input_by_default(self):
        with patch.object(
            self.client._run_api, 'run_service_create_run'
        ) as mock_create:
            self.client.run_pipeline(job_name='run1', pipeline_id='p1')

            run = mock_create.call_args.kwargs['run']
            self.assertIsNone(run.plugins_input)

    def test_create_recurring_run_sends_plugins_input(self):
        plugins_input = {'mlflow': {'experiment_name': 'exp'}}
        with patch.object(
            self.client._recurring_run_api,
            'recurring_run_service_create_recurring_run',
        ) as mock_create:
            self.client.create_recurring_run(
                job_name='recurring1',
                pipeline_id='p1',
                interval_second=3600,
                plugins_input=plugins_input,
            )

            recurring_run = mock_create.call_args.kwargs['recurring_run']
            self.assertEqual(recurring_run.plugins_input, plugins_input)

    def test_create_run_from_pipeline_func_sends_plugins_input(self):
        @component
        def return_bool(boolean: bool) -> bool:
            return boolean

        @pipeline(name='test-plugins-input')
        def pipeline_with_plugins_input(boolean: bool = True):
            return_bool(boolean=boolean)

        plugins_input = {'mlflow': {'experiment_name': 'exp'}}
        with patch.object(
            self.client._run_api, 'run_service_create_run'
        ) as mock_create:
            with patch.object(auth, 'is_ipython', return_value=False):
                self.client.create_run_from_pipeline_func(
                    pipeline_with_plugins_input,
                    experiment_id='exp1',
                    plugins_input=plugins_input,
                )

            run = mock_create.call_args.kwargs['run']
            self.assertEqual(run.plugins_input, plugins_input)

    @patch('kfp.Client.get_user_namespace', return_value='ns2')
    def test_list_recurring_runs_uses_user_namespace_when_not_provided(
        self, mock_get_user_namespace
    ):
        with patch.object(
            self.client._recurring_run_api,
            'recurring_run_service_list_recurring_runs',
        ) as mock_list:
            self.client.list_recurring_runs()
            mock_get_user_namespace.assert_called_once()
            mock_list.assert_called_once_with(
                page_token='',
                page_size=10,
                sort_by='',
                namespace='ns2',
                filter=None,
            )

    @patch('kfp.Client.get_experiment', side_effect=ValueError)
    def test_create_experiment_no_experiment_should_raise_error(
        self, mock_get_experiment
    ):
        with self.assertRaises(ValueError):
            self.client.create_experiment(name='foo', namespace='ns1')
            mock_get_experiment.assert_called_once_with(
                name='foo', onamespace='ns1'
            )

    @patch('kfp.Client.get_experiment', return_value=Mock(id='foo'))
    @patch('kfp.Client._get_url_prefix', return_value='/pipeline')
    def test_create_experiment_existing_experiment(
        self, mock_get_url_prefix, mock_get_experiment
    ):
        self.client.create_experiment(name='foo')
        mock_get_experiment.assert_called_once_with(
            experiment_name='foo', namespace='ns1'
        )
        mock_get_url_prefix.assert_called_once()

    @patch('kfp.server_api.V2Experiment')
    @patch(
        'kfp.Client.get_experiment',
        side_effect=ValueError('No experiment is found with name'),
    )
    @patch('kfp.Client._get_url_prefix', return_value='/pipeline')
    def test__create_experiment_name_not_found(
        self, mock_get_url_prefix, mock_get_experiment, mock_api_experiment
    ):
        # experiment with the specified name is not found, so a new experiment
        # is created.
        with patch.object(
            self.client._experiment_api,
            'experiment_service_create_experiment',
            return_value=Mock(experiment_id='foo'),
        ) as mock_create_experiment:
            self.client.create_experiment(name='foo')
            mock_get_experiment.assert_called_once_with(
                experiment_name='foo', namespace='ns1'
            )
            mock_api_experiment.assert_called_once()
            mock_create_experiment.assert_called_once()
            mock_get_url_prefix.assert_called_once()

    def test_get_experiment_no_experiment_id_or_name_should_raise_error(self):
        with self.assertRaises(ValueError):
            self.client.get_experiment()

    @patch('kfp.Client.get_user_namespace', return_value=None)
    def test_get_experiment_does_not_exist_should_raise_error(
        self, mock_get_user_namespace
    ):
        with self.assertRaises(ValueError):
            with patch.object(
                self.client._experiment_api,
                'experiment_service_list_experiments',
                return_value=Mock(experiments=None),
            ) as mock_list_experiments:
                self.client.get_experiment(experiment_name='foo')
                mock_list_experiments.assert_called_once()
                mock_get_user_namespace.assert_called_once()

    @patch('kfp.Client.get_user_namespace', return_value=None)
    def test_get_experiment_multiple_experiments_with_name_should_raise_error(
        self, mock_get_user_namespace
    ):
        with self.assertRaises(ValueError):
            with patch.object(
                self.client._experiment_api,
                'experiment_service_list_experiments',
                return_value=Mock(experiments=['foo', 'foo']),
            ) as mock_list_experiments:
                self.client.get_experiment(experiment_name='foo')
                mock_list_experiments.assert_called_once()
                mock_get_user_namespace.assert_called_once()

    def test_get_experiment_with_experiment_id(self):
        with patch.object(
            self.client._experiment_api, 'experiment_service_get_experiment'
        ) as mock_get_experiment:
            self.client.get_experiment(experiment_id='foo')
            mock_get_experiment.assert_called_once_with(experiment_id='foo')

    def test_get_experiment_with_experiment_name_and_namespace(self):
        with patch.object(
            self.client._experiment_api, 'experiment_service_list_experiments'
        ) as mock_list_experiments:
            self.client.get_experiment(experiment_name='foo', namespace='ns1')
            mock_list_experiments.assert_called_once()

    @patch('kfp.Client.get_user_namespace', return_value=None)
    def test_get_experiment_with_experiment_name_and_no_namespace(
        self, mock_get_user_namespace
    ):
        with patch.object(
            self.client._experiment_api, 'experiment_service_list_experiments'
        ) as mock_list_experiments:
            self.client.get_experiment(experiment_name='foo')
            mock_list_experiments.assert_called_once()
            mock_get_user_namespace.assert_called_once()

    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_get_kfp_healthz(self, mock_get_kfp_healthz):
        mock_get_kfp_healthz.return_value = json.dumps([{'foo': 'bar'}])
        response = self.client.get_kfp_healthz()
        mock_get_kfp_healthz.assert_called_once()
        assert response == mock_get_kfp_healthz.return_value

    @patch(
        'kfp.server_api.HealthzServiceApi.healthz_service_get_healthz',
        side_effect=kfp.server_api.ApiException,
    )
    def test_get_kfp_healthz_should_raise_error(self, mock_get_kfp_healthz):
        with self.assertRaises(TimeoutError):
            self.client.get_kfp_healthz(sleep_duration=0)
            mock_get_kfp_healthz.assert_called()

    @patch('kfp.client.client.time.sleep')
    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_healthz_missing_api_fails_without_retry(self, get_healthz, sleep):
        get_healthz.side_effect = kfp.server_api.ApiException(status=404)
        with self.assertRaisesRegex(
            RuntimeError,
            r'/apis/v2beta1/healthz.*Verify the client host/base path',
        ):
            self.client.get_kfp_healthz()
        get_healthz.assert_called_once()
        sleep.assert_not_called()

    @patch('kfp.client.client.time.sleep')
    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_healthz_transient_failure_still_retries(self, get_healthz, sleep):
        response = kfp.server_api.V2GetHealthzResponse(multi_user=False)
        get_healthz.side_effect = [
            kfp.server_api.ApiException(status=503),
            response,
        ]
        self.assertIs(self.client.get_kfp_healthz(), response)
        self.assertEqual(get_healthz.call_count, 2)
        sleep.assert_called_once_with(5)

    @patch('kfp.client.client.time.sleep')
    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_healthz_default_makes_five_attempts(self, get_healthz, sleep):
        get_healthz.side_effect = kfp.server_api.ApiException(status=503)
        with self.assertRaisesRegex(TimeoutError, 'after 5 attempts'):
            self.client.get_kfp_healthz()
        self.assertEqual(get_healthz.call_count, 5)
        # No sleep after the last attempt.
        self.assertEqual(sleep.call_count, 4)

    @parameterized.parameters(1, 3, 8)
    @patch('kfp.client.client.time.sleep')
    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_healthz_max_attempts_limits_attempts(
        self, max_attempts, get_healthz, sleep
    ):
        get_healthz.side_effect = kfp.server_api.ApiException(status=503)
        with self.assertRaisesRegex(
            TimeoutError, f'after {max_attempts} attempts'
        ):
            self.client.get_kfp_healthz(max_attempts=max_attempts)
        self.assertEqual(get_healthz.call_count, max_attempts)
        self.assertEqual(sleep.call_count, max_attempts - 1)

    @parameterized.parameters(0, -1, 1.5, '3', True)
    def test_healthz_invalid_max_attempts_raises(self, max_attempts):
        with patch.object(
            self.client._healthz_api, 'healthz_service_get_healthz'
        ) as get_healthz:
            with self.assertRaisesRegex(
                ValueError, 'max_attempts must be an integer >= 1'
            ):
                self.client.get_kfp_healthz(max_attempts=max_attempts)
        get_healthz.assert_not_called()

    def test_upload_pipeline_without_name(self):

        @component
        def return_bool(boolean: bool) -> bool:
            return boolean

        @pipeline(name='test-upload-without-name', description='description')
        def pipeline_test_upload_without_name(boolean: bool = True):
            return_bool(boolean=boolean)

        with patch.object(
            self.client._upload_api, 'upload_pipeline'
        ) as mock_upload_pipeline:
            with patch.object(auth, 'is_ipython', return_value=False):
                with tempfile.TemporaryDirectory() as tmp_path:
                    pipeline_test_path = os.path.join(tmp_path, 'test.yaml')
                    Compiler().compile(
                        pipeline_func=pipeline_test_upload_without_name,
                        package_path=pipeline_test_path,
                    )
                    self.client.upload_pipeline(
                        pipeline_package_path=pipeline_test_path,
                        description='description',
                        namespace='ns1',
                    )
                    mock_upload_pipeline.assert_called_once_with(
                        pipeline_test_path,
                        name='test-upload-without-name',
                        description='description',
                        namespace='ns1',
                    )

    @parameterized.parameters(None, 'tenant-ns')
    def test_upload_namespace_is_explicit(self, upload_namespace):
        # setUp configures the client default namespace as ns1. An omitted
        # upload namespace must still mean shared, not silently change scope.
        with patch.object(
            self.client._upload_api, 'upload_pipeline'
        ) as mock_upload:
            with patch.object(auth, 'is_ipython', return_value=False):
                self.client.upload_pipeline(
                    'fake.yaml',
                    pipeline_name='migration-test',
                    namespace=upload_namespace,
                )
        mock_upload.assert_called_once_with(
            'fake.yaml',
            name='migration-test',
            description=None,
            namespace=upload_namespace,
        )

    def test_upload_pipeline_from_pipeline_func(self):

        @component
        def return_bool(boolean: bool) -> bool:
            return boolean

        @pipeline(name='test-upload', description='description')
        def pipeline_test_upload_without_name(boolean: bool = True):
            return_bool(boolean=boolean)

        fake_tmpdir = '/fake/tmp'
        fake_pipeline_path = os.path.join(fake_tmpdir, 'pipeline.yaml')
        expected_result = MagicMock()

        with (
            patch('tempfile.TemporaryDirectory') as mock_tempdir,
            patch('kfp.compiler.Compiler.compile') as mock_compile,
            patch.object(
                self.client, 'upload_pipeline', return_value=expected_result
            ) as mock_upload,
        ):
            mock_tempdir.return_value.__enter__.return_value = fake_tmpdir

            result = self.client.upload_pipeline_from_pipeline_func(
                pipeline_func=pipeline_test_upload_without_name,
                pipeline_name='test-pipeline',
                description='A test pipeline',
                namespace='test-ns',
            )

            mock_compile.assert_called_once_with(
                pipeline_func=pipeline_test_upload_without_name,
                package_path=fake_pipeline_path,
            )

            mock_upload.assert_called_once_with(
                pipeline_package_path=fake_pipeline_path,
                pipeline_name='test-pipeline',
                description='A test pipeline',
                namespace='test-ns',
            )

            self.assertEqual(result, expected_result)

    @parameterized.parameters(
        [
            'pipeline',
            'my-pipeline',
            'my-pipeline-1',
            '1pipeline',
            'pipeline1',
            'my_pipeline',
            "person's-pipeline",
            'my pipeline',
            'pipeline.yaml',
        ]
    )
    def test_upload_pipeline_with_name(self, pipeline_name):
        with patch.object(
            self.client._upload_api, 'upload_pipeline'
        ) as mock_upload_pipeline:
            with patch.object(auth, 'is_ipython', return_value=False):
                self.client.upload_pipeline(
                    pipeline_package_path='fake.yaml',
                    pipeline_name=pipeline_name,
                    description='description',
                    namespace='ns1',
                )
                mock_upload_pipeline.assert_called_once_with(
                    'fake.yaml',
                    name=pipeline_name,
                    description='description',
                    namespace='ns1',
                )

    @parameterized.parameters(
        [
            '',
            '   ',
            '\t',
        ]
    )
    def test_upload_pipeline_with_name_invalid(self, pipeline_name):
        with patch.object(
            self.client._upload_api, 'upload_pipeline'
        ) as mock_upload_pipeline:
            with patch.object(auth, 'is_ipython', return_value=False):
                with self.assertRaisesRegex(
                    ValueError,
                    'Invalid pipeline name. Pipeline name cannot be empty or contain only whitespace.',
                ):
                    self.client.upload_pipeline(
                        pipeline_package_path='fake.yaml',
                        pipeline_name=pipeline_name,
                        description='description',
                        namespace='ns1',
                    )

    def test_upload_pipeline_version_from_pipeline_func(self):

        @component
        def return_bool(boolean: bool) -> bool:
            return boolean

        @pipeline(name='test-upload', description='description')
        def pipeline_test_upload_without_name(boolean: bool = True):
            return_bool(boolean=boolean)

        fake_tmpdir = '/mock/tmp'
        fake_pipeline_path = os.path.join(fake_tmpdir, 'pipeline.yaml')
        expected_result = MagicMock()

        with (
            patch('tempfile.TemporaryDirectory') as mock_tempdir,
            patch('kfp.compiler.Compiler.compile') as mock_compile,
            patch.object(
                self.client,
                'upload_pipeline_version',
                return_value=expected_result,
            ) as mock_upload_version,
        ):
            mock_tempdir.return_value.__enter__.return_value = fake_tmpdir

            result = self.client.upload_pipeline_version_from_pipeline_func(
                pipeline_func=pipeline_test_upload_without_name,
                pipeline_version_name='v1.0',
                pipeline_id='pipeline123',
                pipeline_name='test-pipeline',
                description='A test pipeline version',
            )

            mock_compile.assert_called_once_with(
                pipeline_func=pipeline_test_upload_without_name,
                package_path=fake_pipeline_path,
            )

            mock_upload_version.assert_called_once_with(
                pipeline_package_path=fake_pipeline_path,
                pipeline_version_name='v1.0',
                pipeline_id='pipeline123',
                pipeline_name='test-pipeline',
                description='A test pipeline version',
            )

            self.assertEqual(result, expected_result)


def _no_cached_namespace(self):
    self._context_setting = {'namespace': ''}


@patch.object(
    client.Client, '_load_context_setting_or_default', _no_cached_namespace
)
class TestClientHealthzMaxAttempts(parameterized.TestCase):
    """Tests the eager healthz check that ``Client.__init__`` runs when no
    namespace is cached."""

    @patch('kfp.client.client.time.sleep')
    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_init_fails_fast_with_one_attempt(self, get_healthz, sleep):
        get_healthz.side_effect = kfp.server_api.ApiException(status=503)
        with self.assertRaisesRegex(TimeoutError, 'after 1 attempts'):
            client.Client(healthz_max_attempts=1)
        get_healthz.assert_called_once()
        sleep.assert_not_called()

    @patch('kfp.client.client.time.sleep')
    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_init_default_makes_five_attempts(self, get_healthz, sleep):
        get_healthz.side_effect = kfp.server_api.ApiException(status=503)
        with self.assertRaisesRegex(TimeoutError, 'after 5 attempts'):
            client.Client()
        self.assertEqual(get_healthz.call_count, 5)

    @patch('kfp.client.client.time.sleep')
    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_init_retries_up_to_healthz_max_attempts(self, get_healthz, sleep):
        response = kfp.server_api.V2GetHealthzResponse(multi_user=False)
        get_healthz.side_effect = [
            kfp.server_api.ApiException(status=503)
        ] * 6 + [response]
        client.Client(healthz_max_attempts=7)
        self.assertEqual(get_healthz.call_count, 7)

    @patch('kfp.server_api.HealthzServiceApi.healthz_service_get_healthz')
    def test_init_invalid_healthz_max_attempts_raises(self, get_healthz):
        with self.assertRaisesRegex(
            ValueError, 'healthz_max_attempts must be an integer'
        ):
            client.Client(healthz_max_attempts=0)
        get_healthz.assert_not_called()


class TestInverseProxyCredentials(parameterized.TestCase):
    def setUp(self):
        super().setUp()
        self.sdk_client = client.Client.__new__(client.Client)

    def _load_config(self, host, **overrides):
        kwargs = dict(
            host=host,
            client_id=None,
            namespace='kubeflow',
            other_client_id=None,
            other_client_secret=None,
            existing_token=None,
            proxy=None,
            ssl_ca_cert=None,
            kube_context=None,
            credentials=None,
            verify_ssl=True,
        )
        kwargs.update(overrides)
        return self.sdk_client._load_config(**kwargs)

    @parameterized.parameters(
        ('https://abc.googleusercontent.com', None, True),
        ('https://attacker.example/service.googleusercontent.com', None, False),
        ('https://attacker.example', None, False),
        ('https://abc.googleusercontent.com', 'explicit-token', False),
        ('https://attacker.example', 'explicit-token', False),
    )
    def test_polling_cannot_switch_to_google_credentials(
        self, host, existing_token, should_refresh
    ):
        with patch.object(
            auth, 'get_gcp_access_token', return_value='initial-token'
        ):
            config = self._load_config(host, existing_token=existing_token)
        self.sdk_client._existing_config = config
        self.sdk_client._run_api = Mock()
        headers_seen = []
        with kfp.server_api.ApiClient(config) as api_client:

            def get_run(**kwargs):
                headers = {}
                api_client.update_params_for_auth(headers, [], ['Bearer'])
                headers_seen.append(headers)
                if len(headers_seen) == 2:
                    raise kfp.server_api.ApiException(status=401)
                return Mock(
                    state='succeeded' if len(headers_seen) == 3 else 'running'
                )

            self.sdk_client._run_api.run_service_get_run.side_effect = get_run
            with patch.object(
                auth, 'get_gcp_access_token', return_value='refreshed-token'
            ) as get_token:
                if should_refresh:
                    self.sdk_client.wait_for_run_completion(
                        run_id='test-run', timeout=10, sleep_duration=0
                    )
                else:
                    with self.assertRaises(
                        kfp.server_api.ApiException
                    ) as error:
                        self.sdk_client.wait_for_run_completion(
                            run_id='test-run', timeout=10, sleep_duration=0
                        )
                    self.assertEqual(error.exception.status, 401)
                    self.assertLen(headers_seen, 2)
        if should_refresh:
            get_token.assert_called_once_with()
            self.assertEqual(
                headers_seen[-1]['authorization'], 'Bearer refreshed-token'
            )
        else:
            get_token.assert_not_called()
            self.assertEqual(headers_seen[-1], headers_seen[0])

    @parameterized.parameters(None, '', 'refreshed-token')
    def test_polling_stops_when_refresh_cannot_recover(self, refreshed_token):
        with patch.object(
            auth, 'get_gcp_access_token', return_value='initial-token'
        ):
            config = self._load_config('https://abc.googleusercontent.com')
        self.sdk_client._existing_config = config
        self.sdk_client._run_api = Mock()
        unauthorized = kfp.server_api.ApiException(status=401)
        self.sdk_client._run_api.run_service_get_run.side_effect = [
            Mock(state='running'),
            unauthorized,
            unauthorized,
        ]
        with patch.object(
            auth, 'get_gcp_access_token', return_value=refreshed_token
        ) as get_token:
            with self.assertRaises(kfp.server_api.ApiException) as error:
                self.sdk_client.wait_for_run_completion(
                    run_id='test-run', timeout=10, sleep_duration=0
                )
        self.assertIs(error.exception, unauthorized)
        get_token.assert_called_once_with()
        self.assertEqual(
            self.sdk_client._run_api.run_service_get_run.call_count,
            3 if refreshed_token else 2,
        )
        self.assertEqual(
            config.api_key['authorization'], refreshed_token or 'initial-token'
        )

    def test_refresh_rechecks_endpoint(self):
        with patch.object(
            auth, 'get_gcp_access_token', return_value='initial-token'
        ):
            config = self._load_config('https://abc.googleusercontent.com')
        self.sdk_client._existing_config = config
        config.host = 'https://attacker.example'
        with patch.object(auth, 'get_gcp_access_token') as get_token:
            self.sdk_client._refresh_api_client_token()
        get_token.assert_not_called()

    def test_failed_refresh_preserves_existing_token(self):
        with patch.object(
            auth, 'get_gcp_access_token', return_value='initial-token'
        ):
            config = self._load_config('https://abc.googleusercontent.com')
        self.sdk_client._existing_config = config
        with patch.object(auth, 'get_gcp_access_token', return_value=None):
            self.sdk_client._refresh_api_client_token()
        self.assertEqual(config.api_key['authorization'], 'initial-token')

    @parameterized.parameters(
        'https://abc.googleusercontent.com', 'https://attacker.example'
    )
    def test_explicit_token_takes_precedence(self, host):
        with patch.object(auth, 'get_gcp_access_token') as get_token:
            config = self._load_config(host, existing_token='explicit-token')
        get_token.assert_not_called()
        self.assertEqual(
            config.get_api_key_with_prefix('authorization'),
            'Bearer explicit-token',
        )

    def test_missing_adc_does_not_add_token(self):
        with patch.object(auth, 'get_gcp_access_token', return_value=None):
            config = self._load_config('https://abc.googleusercontent.com')
        self.assertNotIn('Bearer', config.auth_settings())

    def test_explicit_credentials_for_custom_endpoint(self):
        credentials = Mock()
        with patch.object(auth, 'get_gcp_access_token') as get_token:
            config = self._load_config(
                'https://custom.example', credentials=credentials
            )
        get_token.assert_not_called()
        self.assertEqual(
            config.refresh_api_key_hook, credentials.refresh_api_key_hook
        )

    @parameterized.parameters('ambient-token', None)
    def test_explicit_credentials_take_precedence_on_google_endpoint(
        self, ambient_token
    ):
        credentials = Mock()

        def provide_token(config):
            config.api_key['authorization'] = 'provider-token'

        credentials.refresh_api_key_hook.side_effect = provide_token
        with patch.object(
            auth, 'get_gcp_access_token', return_value=ambient_token
        ) as get_token:
            config = self._load_config(
                'https://abc.googleusercontent.com/pipeline',
                credentials=credentials,
            )
            headers = {}
            with kfp.server_api.ApiClient(config) as api_client:
                api_client.update_params_for_auth(headers, [], ['Bearer'])
            self.sdk_client._existing_config = config
            self.assertFalse(self.sdk_client._refresh_api_client_token())

        get_token.assert_not_called()
        self.assertEqual(headers['authorization'], 'Bearer provider-token')
        self.assertEqual(
            config.refresh_api_key_hook, credentials.refresh_api_key_hook
        )

    def test_explicit_client_id_takes_precedence(self):
        with patch.object(auth, 'get_gcp_access_token') as get_token:
            with patch.object(
                auth, 'get_auth_token', return_value=('explicit-token', False)
            ):
                config = self._load_config(
                    'https://abc.googleusercontent.com', client_id='client-id'
                )
        get_token.assert_not_called()
        self.assertEqual(
            config.get_api_key_with_prefix('authorization'),
            'Bearer explicit-token',
        )

    @parameterized.parameters(
        ('https://abc.notebooks.googleusercontent.com', True),
        ('https://abc.googleusercontent.com/', True),
        ('abc.googleusercontent.com', True),
        ('https://ABC.GoogleUserContent.COM:443/pipeline', True),
        ('https://my-googleusercontent.com', False),
        ('https://evilXgoogleusercontent.com', False),
        ('https://abc.googleusercontentXcom', False),
        ('https://attacker.example/service.googleusercontent.com', False),
        ('https://attacker.example/?x=.googleusercontent.com', False),
        ('https://attacker.example/#.googleusercontent.com', False),
        ('https://abc.googleusercontent.com.attacker.example', False),
        ('https://abc.googleusercontent.com@attacker.example', False),
        ('https://attacker.example@abc.googleusercontent.com', False),
        ('https://attacker.example\\abc.googleusercontent.com', False),
        ('https://abc.googleusercontent.com\n', False),
        ('https://abc.googleusercontent.com\x00', False),
        ('https://abc.googleusercontent.com:invalid', False),
        ('https://abc.googleusercontent.com:65536', False),
        ('https://abc.googleusercontent.com:8443', False),
        ('https://[abc.googleusercontent.com', False),
        ('https://googleusercontent.com', False),
        ('https://.googleusercontent.com', False),
        ('https://-abc.googleusercontent.com', False),
        ('https://%61bc.googleusercontent.com', False),
        ('http://abc.googleusercontent.com', False),
        ('https://abc.googleusercontent.com?query=value', False),
        ('https://abc.googleusercontent.com#fragment', False),
        ('https://abc.googleusercontent.com?', False),
        ('https://abc.googleusercontent.com#', False),
        ('https://attacker.example', False),
    )
    def test_automatic_credentials_only_for_trusted_authority(
        self, host, trusted
    ):
        with patch.object(
            auth, 'get_gcp_access_token', return_value='synthetic-token'
        ) as get_token:
            config = self._load_config(host)
        headers = {}
        with kfp.server_api.ApiClient(config) as api_client:
            api_client.update_params_for_auth(headers, [], ['Bearer'])
        if trusted:
            get_token.assert_called_once_with()
            self.assertEqual(headers['authorization'], 'Bearer synthetic-token')
        else:
            get_token.assert_not_called()
            self.assertNotIn('authorization', headers)


class TestLoadConfigKubeConfigFallback(parameterized.TestCase):
    """Tests the kube config fallback path of ``Client._load_config``.

    This path is only reached when no ``host`` and no explicit
    credentials are supplied, and the SDK is not running inside a
    cluster.
    """

    def setUp(self):
        super().setUp()
        # _load_config does not depend on any state set up by __init__ for the
        # code path under test, so __init__ is bypassed to avoid contacting a
        # cluster while constructing the client.
        self.client = client.Client.__new__(client.Client)

    def _load_config(self, **overrides):
        kwargs = dict(
            host=None,
            client_id=None,
            namespace='my-namespace',
            other_client_id=None,
            other_client_secret=None,
            existing_token=None,
            proxy=None,
            ssl_ca_cert=None,
            kube_context=None,
            credentials=None,
            verify_ssl=None,
        )
        kwargs.update(overrides)
        return self.client._load_config(**kwargs)

    def test_kube_config_exec_credentials_refresh_authorization(self):
        directory = self.enterContext(tempfile.TemporaryDirectory())
        token_path = os.path.join(directory, 'token')
        config_path = os.path.join(directory, 'config')
        # Expired exec credentials force the real kubeconfig loader to refresh
        # on each request, including replacement of its refresh hook.
        script = (
            'import json, pathlib, sys; '
            'print(json.dumps({"apiVersion": '
            '"client.authentication.k8s.io/v1beta1", '
            '"kind": "ExecCredential", "status": {'
            '"token": pathlib.Path(sys.argv[1]).read_text(), '
            '"expirationTimestamp": "2000-01-01T00:00:00Z"}}))'
        )
        kube_config = {
            'apiVersion': 'v1',
            'kind': 'Config',
            'clusters': [
                {
                    'name': 'test',
                    'cluster': {'server': 'https://127.0.0.1:6443'},
                }
            ],
            'contexts': [
                {
                    'name': 'test',
                    'context': {'cluster': 'test', 'user': 'test'},
                }
            ],
            'current-context': 'test',
            'users': [
                {
                    'name': 'test',
                    'user': {
                        'exec': {
                            'apiVersion': 'client.authentication.k8s.io/v1beta1',
                            'command': sys.executable,
                            'args': ['-c', script, token_path],
                        },
                    },
                }
            ],
        }
        with open(config_path, 'w') as stream:
            yaml.safe_dump(kube_config, stream)
        with open(token_path, 'w') as stream:
            stream.write('initial-token')
        with (
            patch.dict(os.environ, {}, clear=True),
            patch(
                'kubernetes.config.kube_config.KUBE_CONFIG_DEFAULT_LOCATION',
                config_path,
            ),
        ):
            config = self._load_config(kube_context='test')
            self.assertEqual(
                config.host,
                'https://127.0.0.1:6443/'
                + client.Client._KUBE_PROXY_PATH.format('my-namespace'),
            )
            for token in ('initial-token', 'refreshed-token', 'rotated-token'):
                with open(token_path, 'w') as stream:
                    stream.write(token)
                self.assertEqual(
                    config.auth_settings()['Bearer']['value'], 'Bearer ' + token
                )

    @patch('kubernetes.config.load_incluster_config')
    @patch('kubernetes.config.load_kube_config')
    def test_kube_config_failure_logs_underlying_cause(
        self, mock_load_kube_config, mock_load_incluster_config
    ):
        mock_load_incluster_config.side_effect = k8s.config.ConfigException(
            'Service host/port is not set.'
        )
        mock_load_kube_config.side_effect = k8s.config.ConfigException(
            'Invalid kube-config file. No configuration found.'
        )

        with self.assertLogs(level='WARNING') as logs:
            self._load_config()

        self.assertLen(logs.records, 1)
        message = logs.records[0].getMessage()
        self.assertIn('Failed to load kube config', message)
        # The cause is the actionable part of the message; without it the user
        # cannot tell a missing file from a malformed one.
        self.assertIn(
            'Invalid kube-config file. No configuration found.', message
        )

    @patch('kubernetes.config.load_incluster_config')
    @patch('kubernetes.config.load_kube_config')
    def test_kube_config_failure_returns_config(
        self, mock_load_kube_config, mock_load_incluster_config
    ):
        mock_load_incluster_config.side_effect = k8s.config.ConfigException(
            'Service host/port is not set.'
        )
        mock_load_kube_config.side_effect = k8s.config.ConfigException(
            'Invalid kube-config file.'
        )

        with self.assertLogs(level='WARNING'):
            config = self._load_config()

        # Loading the kube config is best effort; failing to do so must not
        # raise, to preserve behavior for callers that recover downstream.
        self.assertIsInstance(config, kfp.server_api.Configuration)

    @patch('kubernetes.config.load_incluster_config')
    @patch('kubernetes.config.load_kube_config')
    def test_out_of_cluster_detection_does_not_warn(
        self, mock_load_kube_config, mock_load_incluster_config
    ):
        mock_load_incluster_config.side_effect = k8s.config.ConfigException(
            'Service host/port is not set.'
        )

        with self.assertLogs(level='DEBUG') as logs:
            self._load_config()

        # Running outside a cluster is the common case and must not surface a
        # warning, otherwise every local invocation emits a false alarm.
        self.assertEmpty(
            [record for record in logs.records if record.levelno >= WARNING]
        )

    @parameterized.named_parameters(
        {
            'testcase_name': 'from_incluster_probe',
            'incluster_side_effect': KeyboardInterrupt(),
        },
        {
            'testcase_name': 'from_kube_config_load',
            'incluster_side_effect': k8s.config.ConfigException(
                'Service host/port is not set.'
            ),
        },
    )
    def test_keyboard_interrupt_is_not_swallowed(self, incluster_side_effect):
        # KeyboardInterrupt derives from BaseException, so a bare `except:`
        # swallows it and leaves the user unable to interrupt the client.
        with patch('kubernetes.config.load_incluster_config') as mock_incluster:
            with patch('kubernetes.config.load_kube_config') as mock_kube:
                mock_incluster.side_effect = incluster_side_effect
                mock_kube.side_effect = KeyboardInterrupt()

                with self.assertRaises(KeyboardInterrupt):
                    self._load_config()


class TestCreateJobConfigPipelineVersionReference(parameterized.TestCase):
    """`version_id` is optional; the server resolves the default version."""

    def setUp(self):
        super().setUp()
        # __init__ contacts the cluster, and none of the code under test needs
        # the state it sets up.
        self.sdk_client = client.Client.__new__(client.Client)

    def _job_config(self, pipeline_id, version_id):
        return self.sdk_client._create_job_config(
            params={},
            pipeline_package_path=None,
            pipeline_id=pipeline_id,
            version_id=version_id,
            enable_caching=None,
            cache_key=None,
            pipeline_root=None,
        )

    def test_pipeline_id_only_omits_version(self):
        config = self._job_config(pipeline_id='p1', version_id=None)

        self.assertEqual(config.pipeline_version_reference.pipeline_id, 'p1')
        self.assertIsNone(config.pipeline_version_reference.pipeline_version_id)

    def test_pipeline_id_only_is_omitted_on_the_wire(self):
        # The server treats an absent pipeline_version_id as "use the default
        # version", so it must not be serialized as an explicit null.
        config = self._job_config(pipeline_id='p1', version_id=None)

        payload = kfp.server_api.ApiClient().sanitize_for_serialization(
            config.pipeline_version_reference
        )

        self.assertEqual(payload, {'pipeline_id': 'p1'})

    def test_pipeline_id_and_version_id(self):
        config = self._job_config(pipeline_id='p1', version_id='v1')

        self.assertEqual(config.pipeline_version_reference.pipeline_id, 'p1')
        self.assertEqual(
            config.pipeline_version_reference.pipeline_version_id, 'v1'
        )

    def test_version_id_without_pipeline_id_raises(self):
        with self.assertRaisesRegex(
            ValueError, '`pipeline_id` is also required'
        ):
            self._job_config(pipeline_id=None, version_id='v1')

    def test_no_source_raises(self):
        with self.assertRaisesRegex(ValueError, 'Must specify either'):
            self._job_config(pipeline_id=None, version_id=None)

    def test_both_sources_raises(self):
        with self.assertRaisesRegex(ValueError, 'Must specify either'):
            self.sdk_client._create_job_config(
                params={},
                pipeline_package_path='pipeline.yaml',
                pipeline_id='p1',
                version_id=None,
                enable_caching=None,
                cache_key=None,
                pipeline_root=None,
            )


if __name__ == '__main__':
    unittest.main()
