#!/usr/bin/env python3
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
"""Exercise ETag revalidation of repeated gate reads without network access."""

import json
import os
import shutil
import subprocess
import tempfile
import unittest
from pathlib import Path

from ci_pass_eligibility_test import exercise

SCRIPTS = Path(__file__).parent
HELPER = SCRIPTS / 'github_conditional_requests.js'
FIXTURE = SCRIPTS / 'conditional_requests_fixture.js'
PRELUDE = r"""
const {withConditionalRequests} = require(process.argv[1]);
const {pipeline, answer} = require(process.argv[2]);
const counts = {charged: 0, notModified: 0, conditional: 0};
const world = {ref: {sha: 'one'}, runs: [{id: 1, labels: ['a']}], reads: 0};
const github = pipeline();
// One page of a listing with a pagination link, and one single resource.
const read = (url, params = {}, headers = {}) => {
  const options = {method: 'GET', url, ...params, headers: {accept: 'application/json', ...headers}};
  return github.send(options, () => answer(options, async () => {
    world.reads++;
    if (world.failure) throw Object.assign(Error('secret-body'), {status: world.failure});
    return structuredClone(url === '/ref' ? {data: world.ref}
      : {data: {total_count: 1, workflow_runs: world.runs}, headers: {link: '<next>; rel="next"'}});
  }, counts));
};
const finish = value => process.stdout.write(JSON.stringify({...value, counts, reads: world.reads,
  hooks: github.registered()}));
"""


def environment(directory, attempt='1'):
    return dict(
        os.environ,
        RUNNER_TEMP=str(directory),
        GITHUB_RUN_ID='99',
        GITHUB_RUN_ATTEMPT=attempt,
    )


@unittest.skipUnless(shutil.which('node'), 'Node.js is required')
class ConditionalRequestsTest(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)

    def run_script(self, script, env=None):
        result = subprocess.run(
            ['node', '-e', PRELUDE + script, str(HELPER), str(FIXTURE)],
            capture_output=True,
            text=True,
            check=True,
            env=env
            or {
                key: value
                for key, value in os.environ.items()
                if key != 'RUNNER_TEMP'
            },
        )
        return json.loads(result.stdout)

    def test_unchanged_reads_are_revalidated_and_not_charged(self):
        result = self.run_script(r"""
(async () => {
  const out = await withConditionalRequests(github, async () => {
    const first = await read('/runs', {head_sha: 'a'});
    // Callers edit responses in place; a later read must not see that.
    first.data.workflow_runs[0].labels.push('edited');
    first.data.workflow_runs.push({id: 2});
    const second = await read('/runs', {head_sha: 'a'});
    const third = await read('/runs', {head_sha: 'a'});
    third.data.total_count = 7;
    const fourth = await read('/runs', {head_sha: 'a'});
    return {second, fourth};
  });
  finish(out);
})();
""")
        self.assertEqual(result['reads'], 4)
        self.assertEqual(
            result['counts'],
            {'charged': 1, 'notModified': 3, 'conditional': 3},
        )
        for response in (result['second'], result['fourth']):
            self.assertEqual(response['status'], 200)
            self.assertEqual(
                response['data'],
                {
                    'total_count': 1,
                    'workflow_runs': [{'id': 1, 'labels': ['a']}],
                },
            )
            self.assertEqual(response['headers']['link'], '<next>; rel="next"')
            # Quota headers are the revalidation's own; nothing was charged.
            self.assertEqual(response['headers']['x-ratelimit-used'], '1')
            self.assertNotIn('content-length', response['headers'])
        self.assertEqual(result['hooks'], 0)

    def test_changed_resource_returns_the_new_response(self):
        result = self.run_script(r"""
(async () => {
  const out = await withConditionalRequests(github, async () => {
    const before = await read('/ref');
    world.ref = {sha: 'two'};
    const changed = await read('/ref');
    const settled = await read('/ref');
    return {before: before.data, changed: changed.data, settled: settled.data};
  });
  finish(out);
})();
""")
        self.assertEqual(result['before'], {'sha': 'one'})
        self.assertEqual(result['changed'], {'sha': 'two'})
        self.assertEqual(result['settled'], {'sha': 'two'})
        self.assertEqual(
            result['counts'],
            {'charged': 2, 'notModified': 1, 'conditional': 2},
        )

    def test_different_requests_never_share_a_response(self):
        result = self.run_script(r"""
(async () => {
  await withConditionalRequests(github, async () => {
    await read('/runs', {head_sha: 'a', page: 1});
    await read('/runs', {head_sha: 'a', page: 2});
    await read('/runs', {head_sha: 'b', page: 1});
    await read('/runs', {head_sha: 'a', page: 1}, {accept: 'application/vnd.github.raw'});
    await read('/ref');
  });
  finish({});
})();
""")
        self.assertEqual(
            result['counts'],
            {'charged': 5, 'notModified': 0, 'conditional': 0},
        )

    def test_writes_and_caller_validators_are_left_alone(self):
        result = self.run_script(r"""
(async () => {
  const seen = [];
  const write = () => {
    const options = {method: 'POST', url: '/ref', headers: {}};
    return github.send(options, () => answer(options, async () => {
      seen.push(Object.keys(options.headers)); return {status: 201, data: {id: 3}};
    }, counts));
  };
  const out = await withConditionalRequests(github, async () => {
    await read('/ref');
    await write();
    await write();
    let own;
    try { await read('/ref', {}, {'If-None-Match': 'W/"caller"'}); } catch (error) { own = error.status ?? 'ok'; }
    return {own};
  });
  finish({...out, seen});
})();
""")
        self.assertEqual(result['seen'], [[], []])
        # The caller's validator did not match, so it got an ordinary response.
        self.assertIsNone(result.get('own'))
        self.assertEqual(result['counts']['notModified'], 0)
        self.assertEqual(result['counts']['charged'], 4)

    def test_failures_reach_the_caller_unchanged(self):
        for failure in (403, 404, 500):
            with self.subTest(failure=failure):
                result = self.run_script(
                    r"""
(async () => {
  let status, message;
  await withConditionalRequests(github, async () => {
    await read('/ref');
    world.failure = %d;
    try { await read('/ref'); } catch (error) { status = error.status; message = error.message; }
    world.failure = 0;
    await read('/ref');
  });
  finish({status, message});
})();
"""
                    % failure
                )
                self.assertEqual(result['status'], failure)
                self.assertEqual(result['message'], 'secret-body')
                self.assertEqual(result['reads'], 3)
                self.assertEqual(result['counts']['notModified'], 1)

    def test_validator_reaches_hooks_bound_to_the_original_options(self):
        # Octokit's accounting and auth hooks receive the caller's options
        # object, not the one an outer hook passes on.
        result = self.run_script(r"""
(async () => {
  const observed = [];
  github.hook.wrap('request', async (request, options) => {
    try { return await request(options); }
    catch (error) { observed.push(error.status); throw error; }
    finally { observed.push(options.headers['if-none-match'] ? 'conditional' : 'plain'); }
  });
  let headersAfter;
  await withConditionalRequests(github, async () => {
    await read('/ref');
    await read('/ref');
  });
  finish({observed});
})();
""")
        self.assertEqual(result['observed'], ['plain', 304, 'conditional'])
        self.assertEqual(result['counts']['notModified'], 1)
        self.assertEqual(result['hooks'], 1)

    def test_steps_of_one_job_share_validators_through_runner_temp(self):
        script = r"""
(async () => {
  const out = await withConditionalRequests(github, async () => (await read('/runs', {head_sha: 'a'})).data);
  finish({data: out});
})();
"""
        first = self.run_script(script, environment(self.directory))
        second = self.run_script(script, environment(self.directory))
        self.assertEqual(first['counts']['charged'], 1)
        self.assertEqual(
            second['counts'],
            {'charged': 0, 'notModified': 1, 'conditional': 1},
        )
        self.assertEqual(second['data'], first['data'])
        entries = list(
            (self.directory / 'kfp-ci-conditional-requests').glob('*/*.json')
        )
        self.assertEqual(len(entries), 1)
        self.assertEqual(entries[0].stat().st_mode & 0o777, 0o600)
        self.assertEqual(entries[0].parent.stat().st_mode & 0o777, 0o700)
        self.assertNotIn('secret', entries[0].name)

        # Another attempt, a damaged entry and a missing runner directory are misses.
        retry = self.run_script(
            script, environment(self.directory, attempt='2')
        )
        self.assertEqual(retry['counts']['conditional'], 0)
        envelope = json.loads(entries[0].read_text())
        damaged_entry = envelope['entry'].replace('total_count', 'total_cound')
        self.assertNotEqual(damaged_entry, envelope['entry'])
        envelope['entry'] = damaged_entry
        entries[0].write_text(json.dumps(envelope))
        damaged = self.run_script(script, environment(self.directory))
        self.assertEqual(
            damaged['counts'],
            {'charged': 1, 'notModified': 0, 'conditional': 0},
        )
        self.assertEqual(damaged['data'], first['data'])
        entries[0].write_text('{')
        self.assertEqual(
            self.run_script(script, environment(self.directory))['counts'][
                'conditional'
            ],
            0,
        )
        self.assertEqual(self.run_script(script)['counts']['conditional'], 0)

    def test_client_without_hooks_runs_the_operation_directly(self):
        result = subprocess.run(
            [
                'node',
                '-e',
                r"""
const {withConditionalRequests} = require(process.argv[1]);
(async () => {
  const value = await withConditionalRequests({rest: {}}, async () => 'ran');
  let message;
  try { await withConditionalRequests({}, async () => { throw Error('original'); }); }
  catch (error) { message = error.message; }
  process.stdout.write(JSON.stringify({value, message}));
})();
""",
                str(HELPER),
            ],
            capture_output=True,
            text=True,
            check=True,
        )
        self.assertEqual(
            json.loads(result.stdout), {'value': 'ran', 'message': 'original'}
        )


PAGED = r"""
const {withConditionalRequests} = require(process.argv[1]);
const {paged} = require(process.argv[2]);
const {freshAfter} = require(process.argv[3]);
const options = JSON.parse(process.argv[4]);
const TIMELINE = '/repos/{owner}/{repo}/issues/{issue_number}/timeline';
const RUNS = '/repos/{owner}/{repo}/actions/runs';
const events = count => Array.from({length: count}, (_, id) => ({id, event: 'labeled',
  created_at: '2026-12-01T00:00:00Z'}));
const lists = {[TIMELINE]: events(options.events ?? 0),
  [RUNS]: {key: 'workflow_runs', items: events(options.runs ?? 0)}};
const {github, counts} = paged(lists);
const context = {repo: {owner: 'kubeflow', repo: 'pipelines'}};
const cutoff = () => freshAfter(github, context, {number: 7});
const retarget = () => lists[TIMELINE].push({id: 'retarget', event: 'base_ref_changed',
  created_at: '2026-12-09T19:00:00Z'});
const charged = async read => {
  const before = {...counts};
  const value = await read();
  return {value, charged: counts.charged - before.charged, notModified: counts.notModified - before.notModified};
};
const finish = value => process.stdout.write(JSON.stringify(value));
"""


@unittest.skipUnless(shutil.which('node'), 'Node.js is required')
class PaginationBoundaryTest(unittest.TestCase):
    """A stored page must never end a listing that has since grown."""

    RETARGET = '2026-12-09T19:00:00Z'

    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.directory = Path(temporary.name)

    def run_script(self, script, options, env=None):
        result = subprocess.run(
            [
                'node',
                '-e',
                PAGED + script,
                str(HELPER),
                str(FIXTURE),
                str(SCRIPTS / 'ci_passed.js'),
                json.dumps(options),
            ],
            capture_output=True,
            text=True,
            check=True,
            env=env
            or {
                key: value
                for key, value in os.environ.items()
                if key != 'RUNNER_TEMP'
            },
        )
        return json.loads(result.stdout)

    def test_retarget_after_a_full_last_timeline_page_moves_the_cutoff(self):
        # GitHub's ETag covers a page's body, not its Link header. Event 101
        # leaves the first page of 100 unchanged, and its 304 carries no Link.
        result = self.run_script(
            r"""
(async () => {
  const out = await withConditionalRequests(github, async () => {
    const before = await cutoff();
    retarget();
    return {before, after: await charged(cutoff)};
  });
  finish({...out, unconditional: await cutoff()});
})();
""",
            {'events': 100},
        )
        self.assertIsNone(result['before'])
        self.assertEqual(result['unconditional'], self.RETARGET)
        self.assertEqual(result['after']['value'], self.RETARGET)
        # The last page and the new page are both ordinary reads.
        self.assertEqual(result['after']['charged'], 2)
        self.assertEqual(result['after']['notModified'], 0)

    def test_retarget_is_read_when_finalize_follows_prepare(self):
        # The publisher's steps are separate processes sharing runner temp.
        env = environment(self.directory)
        first = self.run_script(
            r"""
(async () => finish({cutoff: await withConditionalRequests(github, cutoff)}))();
""",
            {'events': 100},
            env,
        )
        second = self.run_script(
            r"""
(async () => { retarget(); finish({cutoff: await withConditionalRequests(github, cutoff)}); })();
""",
            {'events': 100},
            env,
        )
        self.assertIsNone(first['cutoff'])
        self.assertEqual(second['cutoff'], self.RETARGET)

    def test_growth_at_every_page_boundary_matches_an_unconditional_read(self):
        for count in (0, 1, 99, 100, 101, 199, 200, 201, 300):
            with self.subTest(events=count):
                result = self.run_script(
                    r"""
(async () => {
  const out = await withConditionalRequests(github, async () => {
    const before = await cutoff();
    const repeated = await cutoff();
    retarget();
    const after = await cutoff();
    lists[TIMELINE].push(...events(100));
    return {before, repeated, after, later: await cutoff(),
      length: (await github.paginate(TIMELINE, {per_page: 100})).length};
  });
  finish(out);
})();
""",
                    {'events': count},
                )
                self.assertIsNone(result['before'])
                self.assertIsNone(result['repeated'])
                self.assertEqual(result['after'], self.RETARGET)
                self.assertEqual(result['later'], self.RETARGET)
                self.assertEqual(result['length'], count + 101)

    def test_only_pages_with_a_next_link_are_revalidated_in_a_bare_array(self):
        script = r"""
(async () => {
  const out = await withConditionalRequests(github, async () => {
    await cutoff();
    return await charged(cutoff);
  });
  finish(out);
})();
"""
        # An earlier page hands over to the next page either way.
        for count in (150, 200):
            with self.subTest(events=count):
                pages = self.run_script(script, {'events': count})
                self.assertEqual(
                    (pages['charged'], pages['notModified']), (1, 1)
                )
        # The last page of a bare array is read again whatever its length:
        # some endpoints ignore the requested page size.
        for count in (0, 1, 42, 100):
            with self.subTest(events=count):
                last = self.run_script(script, {'events': count})
                self.assertEqual((last['charged'], last['notModified']), (1, 0))

    def test_full_last_page_of_a_counted_listing_is_read_again(self):
        script = r"""
(async () => {
  const read = () => github.paginate(RUNS, {per_page: 100});
  const out = await withConditionalRequests(github, async () => {
    await read();
    const repeated = await charged(read);
    lists[RUNS].items.push({id: 'new'});
    const grown = await charged(read);
    return {repeated: {...repeated, value: repeated.value.length},
      grown: {...grown, value: grown.value.length}};
  });
  finish(out);
})();
"""
        for count, charged, not_modified in (
            (100, 1, 0),
            (200, 1, 1),
            # total_count is in every page, so a short last page changes
            # whenever the listing grows.
            (60, 0, 1),
            (160, 0, 2),
        ):
            with self.subTest(runs=count):
                result = self.run_script(script, {'runs': count})
                self.assertEqual(
                    result['repeated'],
                    {
                        'value': count,
                        'charged': charged,
                        'notModified': not_modified,
                    },
                )
                self.assertEqual(result['grown']['value'], count + 1)
                self.assertEqual(result['grown']['notModified'], 0)

    def test_counted_last_page_of_unknown_size_is_never_revalidated(self):
        # Without a requested page size, any last page could be a full one.
        result = self.run_script(
            r"""
(async () => {
  const read = () => github.paginate(RUNS);
  const out = await withConditionalRequests(github, async () => {
    await read();
    const repeated = await charged(read);
    lists[RUNS].items.push({id: 'new'});
    return {repeated: repeated.notModified, grown: (await read()).length};
  });
  finish(out);
})();
""",
            {'runs': 12},
        )
        self.assertEqual(result, {'repeated': 0, 'grown': 13})

    STORE = r"""
const {createStore} = require(process.argv[1]);
const fs = require('node:fs');
const path = require('node:path');
// Count what reaches the store, and what is on disk afterwards.
const spy = () => {
  const store = createStore();
  const calls = {writes: 0, bytes: 0, removes: 0};
  return {calls, store: {read: key => store.read(key),
    write: (key, entry) => { calls.writes++; calls.bytes += entry.data.length; store.write(key, entry); },
    remove: key => { calls.removes++; store.remove(key); }}};
};
const files = () => {
  const root = path.join(process.env.RUNNER_TEMP, 'kfp-ci-conditional-requests');
  return fs.existsSync(root) ? fs.readdirSync(root, {recursive: true}).filter(name => name.endsWith('.json')).length : 0;
};
"""

    def test_pages_that_are_always_read_again_are_never_stored(self):
        # Storing a page that can never be revalidated only costs disk writes.
        script = (
            self.STORE
            + r"""
(async () => {
  const {calls, store} = spy();
  const read = options.counted ? () => github.paginate(RUNS, {per_page: 100}) : cutoff;
  await withConditionalRequests(github, async () => {
    for (let i = 0; i < 3; i++) await read();
  }, {store});
  finish({calls, files: files(), conditional: counts.conditional, charged: counts.charged});
})();
"""
        )
        for options in (
            {'events': 60},
            {'events': 100},
            {'counted': True, 'runs': 100},
        ):
            with self.subTest(options=options):
                result = self.run_script(
                    script, options, environment(self.directory)
                )
                self.assertEqual(
                    result,
                    {
                        'calls': {'writes': 0, 'bytes': 0, 'removes': 0},
                        'files': 0,
                        'conditional': 0,
                        'charged': 3,
                    },
                )
        # Only the page with a next link of a longer listing is kept.
        longer = self.run_script(
            script, {'events': 160}, environment(self.directory)
        )
        self.assertEqual(longer['calls']['writes'], 1)
        self.assertEqual(longer['calls']['removes'], 0)
        self.assertEqual(longer['files'], 1)
        self.assertEqual((longer['conditional'], longer['charged']), (2, 4))

    def test_stored_page_is_removed_when_it_becomes_a_last_page(self):
        result = self.run_script(
            self.STORE
            + r"""
(async () => {
  const {calls, store} = spy();
  const out = await withConditionalRequests(github, async () => {
    await cutoff();
    const stored = files();
    // The listing shrinks to one short page: page 1 changes and loses its
    // next link, so its stored response can no longer be revalidated.
    lists[TIMELINE].length = 60;
    await cutoff();
    const afterShrink = files();
    const removes = calls.removes;
    retarget();
    lists[TIMELINE].push(...events(100));
    return {stored, afterShrink, removes, cutoff: await cutoff()};
  }, {store});
  finish({...out, files: files(), writes: calls.writes, removes: Math.max(out.removes, calls.removes)});
})();
""",
            {'events': 160},
            environment(self.directory),
        )
        self.assertEqual(result['stored'], 1)
        self.assertEqual(result['afterShrink'], 0)
        self.assertEqual(result['removes'], 1)
        self.assertEqual(result['cutoff'], self.RETARGET)
        # Growing past one page gives page 1 a next link again.
        self.assertEqual((result['files'], result['writes']), (1, 2))


@unittest.skipUnless(shutil.which('node'), 'Node.js is required')
class PublisherRevalidationTest(unittest.TestCase):
    """Run the production publisher against an API that honors validators."""

    def publish(self, options, shared=True, conditional=True):
        # GITHUB_RUN_ID matches the fixture's run, as it does in the real job.
        with tempfile.TemporaryDirectory() as directory:
            env = environment(directory)
            if not shared:
                del env['RUNNER_TEMP']
            return exercise(
                dict(options, conditionalTransport=conditional), env=env
            )

    def test_green_revalidation_charges_each_unchanged_read_once(self):
        baseline = self.publish({}, conditional=False)
        self.assertEqual(baseline['status'], 'success', baseline)
        result = self.publish({})
        # The decision, every write and every read reaching GitHub are unchanged.
        for field in ('status', 'calls', 'outputs', 'labels', 'requestCounts'):
            self.assertEqual(result[field], baseline[field], field)
        self.assertEqual(result['requestCounts']['files'], 3)
        self.assertEqual(result['requestCounts']['checks'], 2)
        transport = result['transport']
        reads = sum(
            result['requestCounts'][name] for name in ('runs', 'checks', 'base')
        )
        # Workflow runs, check runs and the base ref do not change while one
        # PR is published, so only the first read of each request is charged.
        self.assertGreaterEqual(transport['notModified'], reads - 4, result)
        # The PR and its status do change, and those reads are charged again.
        self.assertGreater(transport['conditional'], transport['notModified'])
        # PR files, timeline and associated PRs are bare arrays whose single
        # page could hide a new one, so each of their 9 reads stays charged.
        self.assertEqual(
            transport['charged'] + transport['notModified'], 30, result
        )
        self.assertEqual(transport['charged'], 21, result)

    def test_steps_do_not_share_validators_without_a_runner_directory(self):
        shared = self.publish({})['transport']
        local = self.publish({}, shared=False)['transport']
        self.assertGreater(local['notModified'], 0)
        self.assertGreater(shared['notModified'], local['notModified'])

    def test_drift_after_publication_is_still_observed(self):
        # A rerun, merge or new head between the publication and its recheck
        # changes the response, so the recheck gets the new one.
        expected = {'rerun': 'failure'}
        for drift in ('rerun', 'successful-rerun', 'head', 'merged'):
            with self.subTest(drift=drift):
                baseline = self.publish({'drift': drift}, conditional=False)
                result = self.publish({'drift': drift})
                if drift in expected:
                    self.assertEqual(baseline['status'], expected[drift])
                for field in ('status', 'calls', 'labels', 'requestCounts'):
                    self.assertEqual(result[field], baseline[field], field)
                self.assertGreater(result['transport']['notModified'], 0)


if __name__ == '__main__':
    unittest.main()
