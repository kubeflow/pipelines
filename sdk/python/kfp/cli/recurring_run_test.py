# Copyright 2026 The Kubeflow Authors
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

import datetime
import json
import socket
import threading
import time
import unittest
from typing import Dict, Optional
from unittest import mock

import click
import urllib3
from click import testing

from kfp import client
from kfp.cli import recurring_run
from kfp.server_api import V2RecurringRun
from kfp.server_api.exceptions import ApiException


def _make_recurring_run_payload(
    recurring_run_id: str = 'test-id',
    status: Optional[str] = 'ENABLED',
    name: str = 'test-job',
    error: Optional[str] = None,
) -> V2RecurringRun:
    return V2RecurringRun(
        recurring_run_id=recurring_run_id,
        display_name=name,
        status=status,
        created_at=datetime.datetime(2026, 1, 1, 12, 0, 0),
        error=error,
    )


def _make_http_response(
    http_status: int = 200,
    body: Optional[Dict[str, Optional[str]]] = None,
    headers: Optional[Dict[str, str]] = None,
) -> urllib3.HTTPResponse:
    merged_headers = {'Content-Type': 'application/json'}
    if headers:
        merged_headers.update(headers)
    encoded = json.dumps(body).encode('utf-8') if body is not None else b'{}'
    return urllib3.HTTPResponse(
        body=encoded,
        status=http_status,
        headers=merged_headers,
    )


def _make_recurring_run_response(
    recurring_run_id: str = 'test-id',
    status: Optional[str] = 'ENABLED',
    name: str = 'test-job',
    error: Optional[str] = None,
    reconciliation_state: Optional[str] = 'RECONCILED',
    observed_status: Optional[str] = None,
    desired_generation: str = '1',
    observed_generation: str = '1',
    include_reconciliation: bool = True,
) -> urllib3.HTTPResponse:
    payload: Dict[str, object] = {
        'recurring_run_id': recurring_run_id,
        'display_name': name,
        'created_at': '2026-01-01T12:00:00Z',
    }
    if status is not None:
        payload['status'] = status
    if error is not None:
        payload['error'] = {'code': 13, 'message': error}
    if include_reconciliation:
        resolved_observed = (
            observed_status if observed_status is not None else status
        )
        reconciliation: Dict[str, str] = {
            'desired_generation': desired_generation,
            'observed_generation': observed_generation,
        }
        if reconciliation_state is not None:
            reconciliation['state'] = reconciliation_state
        if resolved_observed is not None:
            reconciliation['observed_status'] = resolved_observed
        payload['reconciliation'] = reconciliation
    return _make_http_response(http_status=200, body=payload)


class TestRecurringRunWaitHelper(unittest.TestCase):
    def _new_client(self, host: str = 'http://localhost:8888') -> client.Client:
        return client.Client(host=host, namespace='test-ns')

    def test_wait_immediate_success(self):
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(status='ENABLED'),
        ) as mock_request:
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=10,
                sleep_interval=0.01,
            )

        self.assertEqual(result.status, 'ENABLED')
        mock_request.assert_called_once()
        _, url = mock_request.call_args[0][:2]
        self.assertIn('/recurringruns/test-id', url)

    @mock.patch('time.sleep')
    def test_wait_polling_success(self, mock_sleep):
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            side_effect=[
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='PENDING',
                    observed_status='STATUS_UNSPECIFIED',
                    desired_generation='2',
                    observed_generation='0',
                ),
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='PENDING',
                    observed_status='DISABLED',
                    desired_generation='2',
                    observed_generation='1',
                ),
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='RECONCILED',
                    observed_status='ENABLED',
                    desired_generation='2',
                    observed_generation='2',
                ),
            ],
        ) as mock_request:
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=10,
                sleep_interval=0.01,
            )

        self.assertEqual(result.status, 'ENABLED')
        self.assertEqual(result.reconciliation.state, 'RECONCILED')
        self.assertEqual(mock_request.call_count, 3)
        self.assertEqual(mock_sleep.call_count, 2)

    def test_wait_fails_fast_when_reconciliation_missing_on_older_server(self):
        """Verify older servers omitting reconciliation fail fast instead of
        falling back to recurring_run.status."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(
                status='ENABLED', include_reconciliation=False
            ),
        ) as mock_request:
            with self.assertRaises(RuntimeError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=10,
                )

        mock_request.assert_called_once()
        err_msg = str(ctx.exception)
        self.assertIn('reconciliation', err_msg)
        self.assertIn('toggle request was already submitted', err_msg)

    def test_wait_error_takes_precedence_over_missing_reconciliation(self):
        """Verify API conversion errors without reconciliation report the error
        state instead of blaming an older backend."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(
                status=None,
                error='Runtime config was not parsed correctly',
                include_reconciliation=False,
            ),
        ):
            with self.assertRaises(RuntimeError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=10,
                )

        self.assertIn('entered an error state', str(ctx.exception))
        self.assertIn(
            'Runtime config was not parsed correctly', str(ctx.exception)
        )

    @mock.patch('time.sleep')
    def test_wait_ignores_stale_or_mismatched_reconciliation(self, mock_sleep):
        """Verify stale observations from earlier generations and mismatched
        RECONCILED statuses cannot satisfy the wait."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            side_effect=[
                # Rapid disable(gen 2) -> enable(gen 3): stale ENABLED from gen 1
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='PENDING',
                    observed_status='ENABLED',
                    desired_generation='3',
                    observed_generation='1',
                ),
                # Delayed gen 2 DISABLED report arrives
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='PENDING',
                    observed_status='DISABLED',
                    desired_generation='3',
                    observed_generation='2',
                ),
                # Defensive guard: RECONCILED flag with stale generation
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='RECONCILED',
                    observed_status='ENABLED',
                    desired_generation='3',
                    observed_generation='2',
                ),
                # RECONCILED with mismatched observed status
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='RECONCILED',
                    observed_status='DISABLED',
                    desired_generation='3',
                    observed_generation='3',
                ),
                # Finally reconciled for gen 3
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='RECONCILED',
                    observed_status='ENABLED',
                    desired_generation='3',
                    observed_generation='3',
                ),
            ],
        ) as mock_request:
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=10,
                sleep_interval=0.01,
            )

        self.assertEqual(mock_request.call_count, 5)
        self.assertEqual(result.reconciliation.observed_generation, '3')
        self.assertEqual(result.reconciliation.observed_status, 'ENABLED')

    def test_wait_missing_cr_disable_succeeds_at_generation_zero(self):
        """Verify missing-CR disable (clamped generation 0/0, RECONCILED
        DISABLED) succeeds immediately."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(
                status='DISABLED',
                reconciliation_state='RECONCILED',
                observed_status='DISABLED',
                desired_generation='0',
                observed_generation='0',
            ),
        ) as mock_request:
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='DISABLED',
                timeout=10,
            )

        mock_request.assert_called_once()
        self.assertEqual(result.reconciliation.state, 'RECONCILED')
        self.assertEqual(result.reconciliation.observed_status, 'DISABLED')

    def test_wait_timeout_reports_reconciliation_details(self):
        """Verify timeout errors include last reconciliation state, observed
        status, and generations."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(
                status='ENABLED',
                reconciliation_state='PENDING',
                observed_status='STATUS_UNSPECIFIED',
                desired_generation='2',
                observed_generation='1',
            ),
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=0,
                )

        err_msg = str(ctx.exception)
        self.assertIn("Last reconciliation state: 'PENDING'", err_msg)
        self.assertIn("observed status: 'STATUS_UNSPECIFIED'", err_msg)
        self.assertIn('(generation 1/2)', err_msg)

    @mock.patch('time.sleep')
    def test_wait_timeout(self, mock_sleep):
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(status='DISABLED'),
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=0,
                    sleep_interval=0.01,
                )

        self.assertIn(
            'Timed out after 0 seconds waiting for recurring run test-id',
            str(ctx.exception),
        )
        self.assertIn(
            'toggle request was already submitted', str(ctx.exception)
        )

    def test_wait_deadline_expires_between_polls(self):
        """Simulate clock advancing past deadline to verify timeout between
        polls."""

        class FakeClock:
            def __init__(self):
                self.time = 0.0

            def monotonic(self) -> float:
                return self.time

            def sleep(self, seconds: float):
                self.time += seconds

        clock = FakeClock()
        sdk_client = self._new_client()

        def fake_request(*args, **kwargs):
            clock.time = 0.6
            return _make_recurring_run_response(status='DISABLED')

        with (
            mock.patch('time.monotonic', side_effect=clock.monotonic),
            mock.patch('time.sleep', side_effect=clock.sleep) as mock_sleep,
            mock.patch.object(
                urllib3.PoolManager, 'request', side_effect=fake_request
            ) as mock_request,
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=1.0,
                )

        self.assertIn(
            'Timed out after 1 seconds waiting for recurring run test-id',
            str(ctx.exception),
        )
        mock_request.assert_called_once()
        # Verify sleep was capped to remaining budget (0.4s), not full 1.0s
        mock_sleep.assert_called_once()
        slept = mock_sleep.call_args[0][0]
        self.assertAlmostEqual(slept, 0.4, places=2)

    def test_wait_response_arriving_after_deadline_raises(self):
        """Verify that a response arriving after the deadline is rejected."""

        class FakeClock:
            def __init__(self):
                self.time = 0.0

            def monotonic(self) -> float:
                return self.time

            def sleep(self, seconds: float):
                self.time += seconds

        clock = FakeClock()
        sdk_client = self._new_client()

        def fake_request(*args, **kwargs):
            # GET returns matching status after deadline has passed
            clock.time = 1.5
            return _make_recurring_run_response(status='ENABLED')

        with (
            mock.patch('time.monotonic', side_effect=clock.monotonic),
            mock.patch('time.sleep', side_effect=clock.sleep),
            mock.patch.object(
                urllib3.PoolManager, 'request', side_effect=fake_request
            ),
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=1.0,
                )

        err_msg = str(ctx.exception)
        self.assertIn('arrived after the polling deadline', err_msg)
        self.assertIn('toggle request was already submitted', err_msg)
        self.assertNotIn("observed status: 'ENABLED'", err_msg)

    def test_wait_recurring_run_error_raises_runtime_error(self):
        """Verify that recurring run entering an error state raises
        RuntimeError immediately."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(
                status='ENABLED', error='Failed to parse cron expression'
            ),
        ):
            with self.assertRaises(RuntimeError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=10,
                )

        self.assertIn('Failed to parse cron expression', str(ctx.exception))

    def test_wait_honors_retry_after_exceeding_budget_with_single_get(self):
        """Verify 503 with Retry-After exceeding remaining budget aborts after
        exactly one GET without issuing a second request."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]
        request_count = 0

        def serve():
            nonlocal request_count
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                try:
                    conn.recv(1024)
                    request_count += 1
                    if request_count == 1:
                        conn.sendall(
                            b'HTTP/1.1 503 Service Unavailable\r\n'
                            b'Retry-After: 60\r\n'
                            b'Connection: close\r\n'
                            b'Content-Length: 0\r\n\r\n'
                        )
                    else:
                        body = b'{"recurring_run_id": "test-job", "status": "ENABLED", "reconciliation": {"state": "RECONCILED", "observed_status": "ENABLED", "desired_generation": "1", "observed_generation": "1"}}'
                        conn.sendall(
                            f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                            + body
                        )
                except OSError:
                    pass
                finally:
                    conn.close()

        threading.Thread(target=serve, daemon=True).start()

        try:
            sdk_client = self._new_client(host=f'http://127.0.0.1:{port}')
            sdk_client._recurring_run_api.api_client.rest_client.pool_manager.connection_pool_kw[
                'retries'
            ] = urllib3.Retry(total=3, status_forcelist=[503])

            start = time.monotonic()
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-job',
                    target_status='ENABLED',
                    timeout=3,
                    sleep_interval=0.1,
                )
            elapsed = time.monotonic() - start

            self.assertEqual(request_count, 1)
            self.assertIsInstance(ctx.exception.__cause__, ApiException)
            self.assertIn('Retry-After delay', str(ctx.exception))
            self.assertIn(
                'toggle request was already submitted', str(ctx.exception)
            )
            self.assertLess(elapsed, 1.5)
        finally:
            server_sock.close()

    @mock.patch('time.sleep')
    def test_wait_retry_after_overrides_shorter_sleep_interval(
        self, mock_sleep
    ):
        """Verify 503 Retry-After delays polling by at least retry_after when
        retry_after exceeds sleep_interval."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            side_effect=[
                _make_http_response(
                    http_status=503, headers={'Retry-After': '2'}
                ),
                _make_recurring_run_response(status='ENABLED'),
            ],
        ):
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=10,
                sleep_interval=0.1,
            )

        self.assertEqual(result.status, 'ENABLED')
        mock_sleep.assert_called_once()
        self.assertGreaterEqual(mock_sleep.call_args[0][0], 2.0)

    def test_wait_stalled_first_get_recovers_within_budget(self):
        """Verify each GET is capped below the full polling budget so a stalled
        first attempt does not prevent a subsequent GET from succeeding."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]
        request_count = 0
        stalled_conns = []

        def serve():
            nonlocal request_count
            while True:
                try:
                    conn, _ = server_sock.accept()
                except OSError:
                    break
                request_count += 1
                if request_count == 1:
                    conn.recv(1024)
                    stalled_conns.append(conn)
                else:
                    try:
                        conn.recv(1024)
                        body = b'{"recurring_run_id": "test-job", "status": "ENABLED", "reconciliation": {"state": "RECONCILED", "observed_status": "ENABLED", "desired_generation": "1", "observed_generation": "1"}}'
                        conn.sendall(
                            f'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: {len(body)}\r\n\r\n'.encode()
                            + body
                        )
                    except OSError:
                        pass
                    finally:
                        conn.close()

        threading.Thread(target=serve, daemon=True).start()

        try:
            sdk_client = self._new_client(host=f'http://127.0.0.1:{port}')
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-job',
                target_status='ENABLED',
                timeout=5,
                sleep_interval=0.05,
                max_attempt_timeout=0.3,
            )

            self.assertEqual(result.status, 'ENABLED')
            self.assertEqual(request_count, 2)
        finally:
            for c in stalled_conns:
                c.close()
            server_sock.close()

    def test_wait_escalates_attempt_timeout_after_timeout_within_budget(self):
        """Verify first GET stays short for stall recovery, then escalates to
        remaining budget so a slow 2.15s second attempt succeeds in a 5s
        budget."""

        class FakeClock:
            def __init__(self):
                self.time = 0.0

            def monotonic(self) -> float:
                return self.time

            def sleep(self, seconds: float):
                self.time += seconds

        clock = FakeClock()
        sdk_client = self._new_client()
        seen_timeouts = []

        def fake_request(*args, **kwargs):
            timeout_arg = kwargs['timeout']
            seen_timeouts.append(
                (timeout_arg.connect_timeout, timeout_arg.read_timeout)
            )
            if len(seen_timeouts) == 1:
                clock.time += timeout_arg.read_timeout
                raise urllib3.exceptions.ReadTimeoutError(
                    None, '/recurringruns/test-id', 'Read timed out.'
                )
            clock.time += 2.15
            return _make_recurring_run_response(status='ENABLED')

        with (
            mock.patch('time.monotonic', side_effect=clock.monotonic),
            mock.patch('time.sleep', side_effect=clock.sleep),
            mock.patch.object(
                urllib3.PoolManager, 'request', side_effect=fake_request
            ),
        ):
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=5,
                sleep_interval=1.0,
                max_attempt_timeout=2.0,
            )

        self.assertEqual(result.status, 'ENABLED')
        self.assertEqual(len(seen_timeouts), 2)
        self.assertEqual(seen_timeouts[0], (2.0, 2.0))
        self.assertGreater(seen_timeouts[1][0], 2.15)
        self.assertGreater(seen_timeouts[1][1], 2.15)

    def test_wait_timeout_zero_returns_immediately_when_target_status(self):
        """Verify timeout=0 still checks status once and returns if already in
        target status."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(status='ENABLED'),
        ) as mock_request:
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=0,
            )

        self.assertEqual(result.status, 'ENABLED')
        mock_request.assert_called_once()

    def test_wait_timeout_zero_caps_attempt_timeout_at_one_second(self):
        """Verify timeout=0 enforces the 1s cap on the single probe attempt."""
        sdk_client = self._new_client()
        seen_timeouts = []

        def fake_request(*args, **kwargs):
            t = kwargs['timeout']
            seen_timeouts.append((t.connect_timeout, t.read_timeout))
            raise urllib3.exceptions.ReadTimeoutError(
                None, '/recurringruns/test-id', 'Read timed out.'
            )

        with mock.patch.object(
            urllib3.PoolManager, 'request', side_effect=fake_request
        ):
            with self.assertRaises(TimeoutError):
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=0,
                    max_attempt_timeout=5.0,
                )

        self.assertEqual(seen_timeouts, [(1.0, 1.0)])

    @mock.patch('time.sleep')
    def test_wait_retries_transient_503_then_succeeds(self, mock_sleep):
        """Verify transient 5xx API errors do not abort polling before
        deadline."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            side_effect=[
                _make_http_response(http_status=503),
                _make_recurring_run_response(status='ENABLED'),
            ],
        ) as mock_request:
            result = recurring_run._wait_for_recurring_run_status(
                client_obj=sdk_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=10,
                sleep_interval=0.25,
            )

        self.assertEqual(result.status, 'ENABLED')
        self.assertEqual(mock_request.call_count, 2)
        mock_sleep.assert_called_once()

    def test_wait_transient_503_until_deadline_raises_timeout_error(self):
        """Verify repeated 503 errors raise TimeoutError once deadline
        expires."""

        class FakeClock:
            def __init__(self):
                self.time = 0.0

            def monotonic(self) -> float:
                return self.time

            def sleep(self, seconds: float):
                self.time += seconds

        clock = FakeClock()
        sdk_client = self._new_client()

        def fake_request(*args, **kwargs):
            clock.time += 0.6
            return _make_http_response(http_status=503)

        with (
            mock.patch('time.monotonic', side_effect=clock.monotonic),
            mock.patch('time.sleep', side_effect=clock.sleep),
            mock.patch.object(
                urllib3.PoolManager, 'request', side_effect=fake_request
            ),
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=0.5,
                )

        self.assertIn('Timed out after 1 seconds', str(ctx.exception))
        self.assertIsInstance(ctx.exception.__cause__, ApiException)

    def test_wait_permanent_404_raises_immediately(self):
        """Verify permanent 4xx API errors propagate without retrying."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_http_response(http_status=404),
        ) as mock_request:
            with self.assertRaises(ApiException) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=10,
                )

        self.assertEqual(ctx.exception.status, 404)
        mock_request.assert_called_once()

    def test_wait_stalled_endpoint_elapsed_time(self):
        """Verify that transport retries on a stalled endpoint do not multiply
        the timeout beyond the deadline budget."""
        server_sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        server_sock.bind(('127.0.0.1', 0))
        server_sock.listen(5)
        port = server_sock.getsockname()[1]
        accepted = threading.Event()
        stalled_conns = []

        def accept_and_stall():
            while True:
                try:
                    conn, _ = server_sock.accept()
                    stalled_conns.append(conn)
                    accepted.set()
                except OSError:
                    break

        t = threading.Thread(target=accept_and_stall, daemon=True)
        t.start()

        try:
            sdk_client = self._new_client(host=f'http://127.0.0.1:{port}')
            start = time.monotonic()
            with self.assertRaises(TimeoutError):
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-job',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=0.1,
                )
            elapsed = time.monotonic() - start
            self.assertTrue(
                accepted.is_set(), 'Expected socket connection to be accepted'
            )
            self.assertLess(
                elapsed,
                2.0,
                f'Expected timeout within deadline budget (< 2.0s), got {elapsed:.2f}s',
            )
        finally:
            for c in stalled_conns:
                c.close()
            server_sock.close()

    def test_wait_internal_type_error_propagates(self):
        """Verify TypeError from get_recurring_run propagates and is not
        masked."""
        sdk_client = self._new_client()
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            side_effect=TypeError('unexpected type error'),
        ):
            with self.assertRaises(TypeError):
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=10,
                    sleep_interval=0.01,
                )

    def test_wait_transport_error_after_deadline_raises_timeout_error(self):
        """Verify transport failure after deadline expiration is converted to
        TimeoutError."""

        class FakeClock:
            def __init__(self):
                self.time = 0.0

            def monotonic(self) -> float:
                return self.time

        clock = FakeClock()
        sdk_client = self._new_client()

        def fake_request(*args, **kwargs):
            clock.time = 1.5
            raise urllib3.exceptions.ReadTimeoutError(
                None, '/recurringruns/test-id', 'Transport read timeout'
            )

        with (
            mock.patch('time.monotonic', side_effect=clock.monotonic),
            mock.patch.object(
                urllib3.PoolManager, 'request', side_effect=fake_request
            ),
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=sdk_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=0.1,
                )

        self.assertIn(
            'Timed out after 1 seconds waiting for recurring run test-id',
            str(ctx.exception),
        )
        self.assertIsInstance(
            ctx.exception.__cause__, urllib3.exceptions.ReadTimeoutError
        )


class TestRecurringRunCommands(unittest.TestCase):
    def setUp(self):
        self.runner = testing.CliRunner()
        self.client = client.Client(
            host='http://localhost:8888', namespace='test-ns'
        )
        self.enable_patcher = mock.patch.object(
            self.client, 'enable_recurring_run'
        )
        self.disable_patcher = mock.patch.object(
            self.client, 'disable_recurring_run'
        )
        self.get_patcher = mock.patch.object(self.client, 'get_recurring_run')
        self.mock_enable = self.enable_patcher.start()
        self.mock_disable = self.disable_patcher.start()
        self.mock_get = self.get_patcher.start()
        self.addCleanup(self.enable_patcher.stop)
        self.addCleanup(self.disable_patcher.stop)
        self.addCleanup(self.get_patcher.stop)

    def test_enable_no_wait(self):
        self.mock_get.return_value = _make_recurring_run_payload(
            status='ENABLED'
        )

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['enable', 'test-id'],
            obj={'client': self.client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.mock_enable.assert_called_once_with(recurring_run_id='test-id')
        self.mock_get.assert_called_once_with(recurring_run_id='test-id')
        self.assertIn('test-id', result.output)
        self.assertIn('ENABLED', result.output)

    @mock.patch('time.sleep')
    def test_enable_with_wait(self, mock_sleep):
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            side_effect=[
                _make_http_response(http_status=503),
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='PENDING',
                    observed_status='DISABLED',
                    desired_generation='2',
                    observed_generation='1',
                ),
                _make_recurring_run_response(
                    status='ENABLED',
                    reconciliation_state='RECONCILED',
                    observed_status='ENABLED',
                    desired_generation='2',
                    observed_generation='2',
                ),
            ],
        ) as mock_request:
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=['enable', 'test-id', '--wait'],
                obj={'client': self.client, 'output': 'table'},
                catch_exceptions=False,
            )

        self.assertEqual(result.exit_code, 0)
        self.mock_enable.assert_called_once_with(recurring_run_id='test-id')
        self.assertEqual(mock_request.call_count, 3)
        self.assertIn('ENABLED', result.output)

    @mock.patch('time.sleep')
    def test_enable_with_wait_timeout(self, mock_sleep):
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(status='DISABLED'),
        ):
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=[
                    'enable',
                    'test-id',
                    '--wait',
                    '--timeout',
                    '0',
                ],
                obj={'client': self.client, 'output': 'table'},
            )

        self.assertNotEqual(result.exit_code, 0)
        self.assertIsInstance(result.exception, TimeoutError)

    def test_enable_negative_timeout_raises_bad_parameter(self):
        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=[
                'enable',
                'test-id',
                '--wait',
                '--timeout',
                '-1',
            ],
            obj={'client': self.client, 'output': 'table'},
        )
        self.assertEqual(result.exit_code, 2)
        self.assertIn('cannot be negative', result.output)
        self.mock_enable.assert_not_called()

    def test_disable_no_wait(self):
        self.mock_get.return_value = _make_recurring_run_payload(
            status='DISABLED'
        )

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['disable', 'test-id'],
            obj={'client': self.client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.mock_disable.assert_called_once_with(recurring_run_id='test-id')
        self.mock_get.assert_called_once_with(recurring_run_id='test-id')
        self.assertIn('test-id', result.output)
        self.assertIn('DISABLED', result.output)

    @mock.patch('time.sleep')
    def test_disable_with_wait(self, mock_sleep):
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            side_effect=[
                _make_http_response(http_status=503),
                _make_recurring_run_response(
                    status='DISABLED',
                    reconciliation_state='PENDING',
                    observed_status='ENABLED',
                    desired_generation='2',
                    observed_generation='1',
                ),
                _make_recurring_run_response(
                    status='DISABLED',
                    reconciliation_state='RECONCILED',
                    observed_status='DISABLED',
                    desired_generation='2',
                    observed_generation='2',
                ),
            ],
        ) as mock_request:
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=['disable', 'test-id', '--wait'],
                obj={'client': self.client, 'output': 'table'},
                catch_exceptions=False,
            )

        self.assertEqual(result.exit_code, 0)
        self.mock_disable.assert_called_once_with(recurring_run_id='test-id')
        self.assertEqual(mock_request.call_count, 3)
        self.assertIn('DISABLED', result.output)

    @mock.patch('time.sleep')
    def test_disable_with_wait_timeout(self, mock_sleep):
        with mock.patch.object(
            urllib3.PoolManager,
            'request',
            return_value=_make_recurring_run_response(status='ENABLED'),
        ):
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=[
                    'disable',
                    'test-id',
                    '--wait',
                    '--timeout',
                    '0',
                ],
                obj={'client': self.client, 'output': 'table'},
            )

        self.assertNotEqual(result.exit_code, 0)
        self.assertIsInstance(result.exception, TimeoutError)

    def test_disable_negative_timeout_raises_bad_parameter(self):
        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=[
                'disable',
                'test-id',
                '--wait',
                '--timeout',
                '-1',
            ],
            obj={'client': self.client, 'output': 'table'},
        )
        self.assertEqual(result.exit_code, 2)
        self.assertIn('cannot be negative', result.output)
        self.mock_disable.assert_not_called()

    @mock.patch('time.sleep')
    def test_enable_and_disable_wait_error_cannot_report_success(
        self, mock_sleep
    ):
        """Verify error states cannot report success for enable or disable."""
        for command in ('enable', 'disable'):
            with mock.patch.object(
                urllib3.PoolManager,
                'request',
                return_value=_make_recurring_run_response(
                    status='STATUS_UNSPECIFIED',
                    error='Failed to convert recurring run: invalid plugins_input',
                ),
            ):
                result = self.runner.invoke(
                    cli=recurring_run.recurring_run,
                    args=[command, 'test-id', '--wait', '--timeout', '10'],
                    obj={'client': self.client, 'output': 'table'},
                )
            self.assertNotEqual(result.exit_code, 0)
            self.assertIsInstance(result.exception, RuntimeError)
            self.assertIn(
                'Failed to convert recurring run: invalid plugins_input',
                str(result.exception),
            )

            with mock.patch.object(
                urllib3.PoolManager,
                'request',
                return_value=_make_recurring_run_response(
                    status='STATUS_UNSPECIFIED'
                ),
            ):
                result = self.runner.invoke(
                    cli=recurring_run.recurring_run,
                    args=[command, 'test-id', '--wait', '--timeout', '0'],
                    obj={'client': self.client, 'output': 'table'},
                )
            self.assertNotEqual(result.exit_code, 0)
            self.assertIsInstance(result.exception, TimeoutError)

    def test_timeout_without_wait_raises_usage_error(self):
        """Verify passing --timeout on the command line without --wait is
        rejected instead of silently ignored."""
        for command in ('enable', 'disable'):
            self.mock_enable.reset_mock()
            self.mock_disable.reset_mock()
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=[command, 'test-id', '--timeout', '10'],
                obj={'client': self.client, 'output': 'table'},
            )
            self.assertEqual(result.exit_code, 2)
            self.assertIn('--timeout requires --wait', result.output)
            self.mock_enable.assert_not_called()
            self.mock_disable.assert_not_called()

    def test_non_commandline_timeout_without_wait_does_not_fail(self):
        """Verify non-CLI ParameterSource values (e.g. ENVIRONMENT) do not
        trigger --timeout requires --wait."""
        self.mock_get.return_value = _make_recurring_run_payload(
            status='ENABLED'
        )
        with mock.patch.object(
            click.Context,
            'get_parameter_source',
            return_value=click.core.ParameterSource.ENVIRONMENT,
        ):
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=['enable', 'test-id'],
                obj={'client': self.client, 'output': 'table'},
                catch_exceptions=False,
            )
        self.assertEqual(result.exit_code, 0)
        self.mock_enable.assert_called_once_with(recurring_run_id='test-id')


if __name__ == '__main__':
    unittest.main()
