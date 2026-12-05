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
import socket
import threading
import time
import unittest
from typing import Optional
from unittest import mock

from click import testing

from kfp import client
from kfp.cli import recurring_run
from kfp.server_api import V2RecurringRun


def _create_mock_recurring_run(
    recurring_run_id: str = 'test-id',
    status: str = 'ENABLED',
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


class TestRecurringRunWaitHelper(unittest.TestCase):
    def test_wait_immediate_success(self):
        mock_client = mock.MagicMock()
        mock_client.get_recurring_run.return_value = _create_mock_recurring_run(
            status='ENABLED'
        )

        result = recurring_run._wait_for_recurring_run_status(
            client_obj=mock_client,
            recurring_run_id='test-id',
            target_status='ENABLED',
            timeout=10,
            sleep_interval=0.01,
        )

        self.assertEqual(result.status, 'ENABLED')
        mock_client.get_recurring_run.assert_called_once_with(
            recurring_run_id='test-id',
            _request_timeout=mock.ANY,
        )

    @mock.patch('time.sleep')
    def test_wait_polling_success(self, mock_sleep):
        mock_client = mock.MagicMock()
        mock_client.get_recurring_run.side_effect = [
            _create_mock_recurring_run(status='DISABLED'),
            _create_mock_recurring_run(status='DISABLED'),
            _create_mock_recurring_run(status='ENABLED'),
        ]

        result = recurring_run._wait_for_recurring_run_status(
            client_obj=mock_client,
            recurring_run_id='test-id',
            target_status='ENABLED',
            timeout=10,
            sleep_interval=0.01,
        )

        self.assertEqual(result.status, 'ENABLED')
        self.assertEqual(mock_client.get_recurring_run.call_count, 3)
        self.assertEqual(mock_sleep.call_count, 2)

    @mock.patch('time.sleep')
    def test_wait_timeout(self, mock_sleep):
        mock_client = mock.MagicMock()
        mock_client.get_recurring_run.return_value = _create_mock_recurring_run(
            status='DISABLED'
        )

        with self.assertRaises(TimeoutError) as ctx:
            recurring_run._wait_for_recurring_run_status(
                client_obj=mock_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=0,
                sleep_interval=0.01,
            )

        self.assertIn(
            'Timed out after 0 seconds waiting for recurring run test-id',
            str(ctx.exception),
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
        mock_client = mock.MagicMock()

        def fake_get(*args, **kwargs):
            clock.time = 0.6
            return _create_mock_recurring_run(status='DISABLED')

        mock_client.get_recurring_run.side_effect = fake_get

        with (
            mock.patch('time.monotonic', side_effect=clock.monotonic),
            mock.patch('time.sleep', side_effect=clock.sleep) as mock_sleep,
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=mock_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=1.0,
                )

        self.assertIn(
            'Timed out after 1 seconds waiting for recurring run test-id',
            str(ctx.exception),
        )
        mock_client.get_recurring_run.assert_called_once()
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
        mock_client = mock.MagicMock()

        def fake_get(*args, **kwargs):
            # GET returns matching status after deadline has passed
            clock.time = 1.5
            return _create_mock_recurring_run(status='ENABLED')

        mock_client.get_recurring_run.side_effect = fake_get

        with (
            mock.patch('time.monotonic', side_effect=clock.monotonic),
            mock.patch('time.sleep', side_effect=clock.sleep),
        ):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=mock_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=1.0,
                )

        self.assertIn("Current status: 'ENABLED'", str(ctx.exception))

    def test_wait_recurring_run_error_raises_runtime_error(self):
        """Verify that recurring run entering an error state raises
        RuntimeError immediately."""
        mock_client = mock.MagicMock()
        mock_client.get_recurring_run.return_value = _create_mock_recurring_run(
            status='ENABLED', error='Failed to parse cron expression'
        )

        with self.assertRaises(RuntimeError) as ctx:
            recurring_run._wait_for_recurring_run_status(
                client_obj=mock_client,
                recurring_run_id='test-id',
                target_status='ENABLED',
                timeout=10,
            )

        self.assertIn('Failed to parse cron expression', str(ctx.exception))

    def test_wait_passes_deadline_timeout(self):
        """Verify _request_timeout is passed as a DeadlineTimeout instance
        bounded by the deadline."""
        mock_client = mock.MagicMock()
        mock_client.get_recurring_run.return_value = _create_mock_recurring_run(
            status='ENABLED'
        )

        recurring_run._wait_for_recurring_run_status(
            client_obj=mock_client,
            recurring_run_id='test-id',
            target_status='ENABLED',
            timeout=10,
            sleep_interval=0.01,
        )

        call_kwargs = mock_client.get_recurring_run.call_args[1]
        self.assertIn('_request_timeout', call_kwargs)
        timeout_arg = call_kwargs['_request_timeout']
        self.assertIsInstance(timeout_arg, client.DeadlineTimeout)
        self.assertGreater(timeout_arg._deadline, time.monotonic())

    def test_wait_stalled_endpoint_elapsed_time(self):
        """Verify that transport retries on a stalled endpoint do not multiply
        the timeout beyond the deadline budget."""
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
            server_sock.close()

    def test_wait_mode_changed_but_condition_lags(self):
        """Verify that when requested mode has changed but observed condition
        lags, polling continues until the target status is reconciled."""
        mock_client = mock.MagicMock()
        lagging_run_1 = _create_mock_recurring_run(status='DISABLED')
        lagging_run_1.mode = 'ENABLE'

        lagging_run_2 = _create_mock_recurring_run(status='DISABLED')
        lagging_run_2.mode = 'ENABLE'

        reconciled_run = _create_mock_recurring_run(status='ENABLED')
        reconciled_run.mode = 'ENABLE'

        mock_client.get_recurring_run.side_effect = [
            lagging_run_1,
            lagging_run_2,
            reconciled_run,
        ]

        result = recurring_run._wait_for_recurring_run_status(
            client_obj=mock_client,
            recurring_run_id='test-id',
            target_status='ENABLED',
            timeout=10,
            sleep_interval=0.01,
        )

        self.assertEqual(result.status, 'ENABLED')
        self.assertEqual(mock_client.get_recurring_run.call_count, 3)

    def test_wait_internal_type_error_propagates(self):
        """Verify TypeError from get_recurring_run propagates and is not
        masked."""
        mock_client = mock.MagicMock()
        mock_client.get_recurring_run.side_effect = TypeError(
            'unexpected type error'
        )

        with self.assertRaises(TypeError):
            recurring_run._wait_for_recurring_run_status(
                client_obj=mock_client,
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
        mock_client = mock.MagicMock()

        def fake_get(*args, **kwargs):
            clock.time = 1.5
            raise ConnectionError('Transport read timeout')

        mock_client.get_recurring_run.side_effect = fake_get

        with mock.patch('time.monotonic', side_effect=clock.monotonic):
            with self.assertRaises(TimeoutError) as ctx:
                recurring_run._wait_for_recurring_run_status(
                    client_obj=mock_client,
                    recurring_run_id='test-id',
                    target_status='ENABLED',
                    timeout=1,
                    sleep_interval=0.1,
                )

        self.assertIn(
            'Timed out after 1 seconds waiting for recurring run test-id',
            str(ctx.exception),
        )
        self.assertIsInstance(ctx.exception.__cause__, ConnectionError)


class TestRecurringRunCommands(unittest.TestCase):
    def setUp(self):
        self.runner = testing.CliRunner()
        self.mock_client = mock.MagicMock()

    def test_enable_no_wait(self):
        self.mock_client.get_recurring_run.return_value = (
            _create_mock_recurring_run(status='DISABLED')
        )

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['enable', 'test-id'],
            obj={'client': self.mock_client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.mock_client.enable_recurring_run.assert_called_once_with(
            recurring_run_id='test-id'
        )
        self.mock_client.get_recurring_run.assert_called_once_with(
            recurring_run_id='test-id'
        )
        self.assertIn('test-id', result.output)
        self.assertIn('DISABLED', result.output)

    @mock.patch('time.sleep')
    def test_enable_with_wait(self, mock_sleep):
        self.mock_client.get_recurring_run.side_effect = [
            _create_mock_recurring_run(status='DISABLED'),
            _create_mock_recurring_run(status='ENABLED'),
        ]

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['enable', 'test-id', '--wait'],
            obj={'client': self.mock_client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.mock_client.enable_recurring_run.assert_called_once_with(
            recurring_run_id='test-id'
        )
        self.assertEqual(self.mock_client.get_recurring_run.call_count, 2)
        self.assertIn('ENABLED', result.output)

    @mock.patch('time.sleep')
    def test_enable_with_wait_timeout(self, mock_sleep):
        self.mock_client.get_recurring_run.return_value = (
            _create_mock_recurring_run(status='DISABLED')
        )

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=[
                'enable',
                'test-id',
                '--wait',
                '--timeout',
                '0',
            ],
            obj={'client': self.mock_client, 'output': 'table'},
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
            obj={'client': self.mock_client, 'output': 'table'},
        )
        self.assertEqual(result.exit_code, 2)
        self.assertIn('cannot be negative', result.output)
        self.mock_client.enable_recurring_run.assert_not_called()

    def test_disable_no_wait(self):
        self.mock_client.get_recurring_run.return_value = (
            _create_mock_recurring_run(status='ENABLED')
        )

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['disable', 'test-id'],
            obj={'client': self.mock_client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.mock_client.disable_recurring_run.assert_called_once_with(
            recurring_run_id='test-id'
        )
        self.mock_client.get_recurring_run.assert_called_once_with(
            recurring_run_id='test-id'
        )
        self.assertIn('test-id', result.output)
        self.assertIn('ENABLED', result.output)

    @mock.patch('time.sleep')
    def test_disable_with_wait(self, mock_sleep):
        self.mock_client.get_recurring_run.side_effect = [
            _create_mock_recurring_run(status='ENABLED'),
            _create_mock_recurring_run(status='DISABLED'),
        ]

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['disable', 'test-id', '--wait'],
            obj={'client': self.mock_client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.mock_client.disable_recurring_run.assert_called_once_with(
            recurring_run_id='test-id'
        )
        self.assertEqual(self.mock_client.get_recurring_run.call_count, 2)
        self.assertIn('DISABLED', result.output)

    @mock.patch('time.sleep')
    def test_disable_with_wait_timeout(self, mock_sleep):
        self.mock_client.get_recurring_run.return_value = (
            _create_mock_recurring_run(status='ENABLED')
        )

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=[
                'disable',
                'test-id',
                '--wait',
                '--timeout',
                '0',
            ],
            obj={'client': self.mock_client, 'output': 'table'},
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
            obj={'client': self.mock_client, 'output': 'table'},
        )
        self.assertEqual(result.exit_code, 2)
        self.assertIn('cannot be negative', result.output)
        self.mock_client.disable_recurring_run.assert_not_called()

    @mock.patch('time.sleep')
    def test_enable_wait_requires_controller_observation(self, mock_sleep):
        """Verify enable --wait stays pending for absent/unknown conditions,
        does not report success on error, and completes on ENABLED."""
        self.mock_client.get_recurring_run.side_effect = [
            _create_mock_recurring_run(status=None),
            _create_mock_recurring_run(status='STATUS_UNSPECIFIED'),
            _create_mock_recurring_run(status='UNKNOWN'),
            _create_mock_recurring_run(status='DISABLED'),
            _create_mock_recurring_run(status='ENABLED'),
        ]

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['enable', 'test-id', '--wait'],
            obj={'client': self.mock_client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.assertEqual(self.mock_client.get_recurring_run.call_count, 5)
        self.assertIn('ENABLED', result.output)

    @mock.patch('time.sleep')
    def test_disable_wait_requires_controller_observation(self, mock_sleep):
        """Verify disable --wait stays pending for absent/unknown conditions,
        does not report success on error, and completes on DISABLED."""
        self.mock_client.get_recurring_run.side_effect = [
            _create_mock_recurring_run(status=None),
            _create_mock_recurring_run(status='STATUS_UNSPECIFIED'),
            _create_mock_recurring_run(status='UNKNOWN'),
            _create_mock_recurring_run(status='ENABLED'),
            _create_mock_recurring_run(status='DISABLED'),
        ]

        result = self.runner.invoke(
            cli=recurring_run.recurring_run,
            args=['disable', 'test-id', '--wait'],
            obj={'client': self.mock_client, 'output': 'table'},
            catch_exceptions=False,
        )

        self.assertEqual(result.exit_code, 0)
        self.assertEqual(self.mock_client.get_recurring_run.call_count, 5)
        self.assertIn('DISABLED', result.output)

    @mock.patch('time.sleep')
    def test_enable_and_disable_wait_error_cannot_report_success(
        self, mock_sleep
    ):
        """Verify error states cannot report success for enable or disable."""
        for command in ('enable', 'disable'):
            self.mock_client.reset_mock()
            self.mock_client.get_recurring_run.return_value = (
                _create_mock_recurring_run(
                    status='STATUS_UNSPECIFIED',
                    error='ScheduledWorkflow controller error',
                )
            )
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=[command, 'test-id', '--wait', '--timeout', '10'],
                obj={'client': self.mock_client, 'output': 'table'},
            )
            self.assertNotEqual(result.exit_code, 0)
            self.assertIsInstance(result.exception, RuntimeError)
            self.assertIn(
                'ScheduledWorkflow controller error', str(result.exception)
            )

            self.mock_client.reset_mock()
            self.mock_client.get_recurring_run.return_value = (
                _create_mock_recurring_run(status='STATUS_UNSPECIFIED')
            )
            result = self.runner.invoke(
                cli=recurring_run.recurring_run,
                args=[command, 'test-id', '--wait', '--timeout', '0'],
                obj={'client': self.mock_client, 'output': 'table'},
            )
            self.assertNotEqual(result.exit_code, 0)
            self.assertIsInstance(result.exception, TimeoutError)


if __name__ == '__main__':
    unittest.main()
