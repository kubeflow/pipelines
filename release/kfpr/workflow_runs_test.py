"""Tests for dispatched workflow discovery."""

import unittest
from unittest import mock

from kfpr import workflow_runs

TITLE = 'KFP image qualification 2.18.3 ' + 'a' * 40 + ' ' + 'b' * 32


def identity():
    return {
        'workflow': '.github/workflows/release-qualification.yml',
        'workflow_sha': 'c' * 40,
        'workflow_ref': 'main',
        'title': TITLE,
    }


def run(**changes):
    data = {
        'id': 123,
        'run_attempt': 1,
        'path': '.github/workflows/release-qualification.yml',
        'event': 'workflow_dispatch',
        'head_sha': 'c' * 40,
        'head_branch': 'main',
        'display_title': TITLE,
        'repository': {'full_name': 'kubeflow/pipelines'},
        'status': 'completed',
        'conclusion': 'success',
    }
    data.update(changes)
    return data


class DispatchAndWatchTest(unittest.TestCase):
    def dispatch(self, listed):
        endpoints = []

        def api(endpoint):
            endpoints.append(endpoint)
            if endpoint.startswith('actions/workflows/'):
                # GitHub's event-filtered listing can omit a queued run for
                # minutes; only the unfiltered listing is current.
                return {'workflow_runs': [] if 'event=' in endpoint else listed}
            return listed[0]

        with mock.patch('time.sleep'):
            final = workflow_runs.dispatch_and_watch(
                api, mock.Mock(), identity(), {}, attempts=2
            )
        return final, endpoints

    def test_finds_queued_run_missing_from_event_filtered_listing(self):
        final, endpoints = self.dispatch([run()])
        self.assertEqual(final['id'], 123)
        self.assertEqual(
            endpoints[0],
            'actions/workflows/release-qualification.yml/runs?per_page=100',
        )

    def test_rejects_same_title_from_another_event(self):
        with self.assertRaisesRegex(ValueError, 'provenance changed'):
            self.dispatch([run(event='push')])


if __name__ == '__main__':
    unittest.main()
