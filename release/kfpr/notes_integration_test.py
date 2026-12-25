"""Release-note integration tests using real Git history."""

import contextlib
import io
import json
import re
import subprocess
import unittest
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import mock

from typer.testing import CliRunner

from kfpr import core, previews, steps
from kfpr.cli import app
from kfpr.editorial import editorial_scaffold


class ReleaseNotesIntegrationTest(unittest.TestCase):
    def setUp(self):
        for name, value in (
            ('qualification.require_qualification', None),
            ('_check_sdk_compatibility', None),
            ('_sdk_release_snapshot', '[42,"now","notes"]'),
            ('rtd.publish_backend_docs', None),
            ('_ensure_release_tag', None),
            ('_should_set_backend_latest', True),
            ('_sdk_release_is_consolidated', False),
        ):
            patcher = mock.patch('kfpr.steps.' + name, return_value=value)
            patcher.start()
            self.addCleanup(patcher.stop)
        source_root = Path(__file__).resolve().parents[2]
        identity = {}
        for key in ('user.name', 'user.email'):
            result = subprocess.run(
                ['git', 'config', '--get', key],
                cwd=source_root,
                capture_output=True,
                text=True,
                check=False,
            )
            if result.returncode or not result.stdout.strip():
                self.skipTest(f'Git {key} must be configured for history tests')
            identity[key] = result.stdout.strip()
        self.temporary = TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
        self.git('init', '-q')
        for key, value in identity.items():
            self.git('config', key, value)
        sdk = self.root / 'sdk/python/kfp/version.py'
        sdk.parent.mkdir(parents=True)
        sdk.write_text('__version__ = "2.1.0"\n')
        self.git('add', 'sdk')
        self.commit('chore: initial commit')
        self.git('tag', '2.1.0')
        self.git('tag', 'sdk-2.1.0')
        self.commit(
            'chore(sdk): replace interface\n\nBREAKING CHANGE: migrate saved configs'
        )
        self.commit('feat(backend/sdk): support retries (#42)')
        self.commit('perf(api): improve response time')
        self.commit('chore(backend/security): rebuild vulnerable image')
        self.commit('docs: update contributor instructions')
        self.target = self.git('rev-parse', 'HEAD')
        self.git('tag', 'reviewed-target')
        self.commit('fix(sdk): unrelated future fix')
        self.git('tag', 'sdk-99.0.0')
        self.context = core.ReleaseContext(
            root=self.root,
            state=core.ReleaseState(path=self.root / 'release-state.json'),
            runner=core.CommandRunner(dry_run=True),
            metadata=core.ReleaseMetadata.from_version('patch', '2.1.1'),
            fork_remote='origin',
            include_backend=True,
            include_sdk=True,
            previous_release='2.1.0',
            previous_sdk_release='sdk-2.1.0',
            release_target='reviewed-target',
        )
        self.output = contextlib.redirect_stdout(io.StringIO())
        self.output.__enter__()
        self.addCleanup(self.output.__exit__, None, None, None)

    def git(self, *args):
        return subprocess.check_output(
            ['git', *args], cwd=self.root, text=True, stderr=subprocess.PIPE
        ).strip()

    def commit(self, message):
        self.git(
            '-c',
            'commit.gpgsign=false',
            'commit',
            '--allow-empty',
            '-q',
            '-s',
            '-m',
            message,
        )

    def test_generators_use_explicit_range_and_full_commit_bodies(self):
        sdk_range = steps._notes_range(self.context, 'sdk')
        backend_range = steps._notes_range(self.context, 'backend')
        sdk = steps._generate_sdk_release_notes(self.root, sdk_range)
        backend = steps._generate_backend_release_notes(
            self.root, backend_range
        )
        self.assertEqual(sdk_range.target_sha, self.target)
        self.assertIn('## Breaking changes', sdk)
        self.assertIn('replace interface', sdk)
        self.assertNotIn('replace interface', backend)
        self.assertIn('## Security fixes', backend)
        self.assertNotIn('rebuild vulnerable image', sdk)
        for notes in (sdk, backend):
            self.assertIn('support retries', notes)
            self.assertIn('/pull/42', notes)
            self.assertIn('## Performance', notes)
            self.assertNotIn('unrelated future fix', notes)
            self.assertNotIn('contributor instructions', notes)

    def test_individual_preview_requires_existing_target(self):
        self.context.release_target = 'refs/heads/not-created-yet'
        for handler in (
            steps.step_create_sdk_release,
            steps.step_create_backend_release,
        ):
            with self.subTest(handler=handler.__name__):
                with self.assertRaisesRegex(ValueError, 'resolve'):
                    handler(self.context)
        self.assertFalse((self.root / 'release-state-notes').exists())

    def test_publication_rejects_range_different_from_qualified_commit(self):
        self.context.state.answers['release_sha'] = self.git(
            'rev-parse', 'HEAD'
        )
        for product in ('sdk', 'backend'):
            with self.subTest(product=product):
                with self.assertRaisesRegex(
                    ValueError, 'qualified release commit'
                ):
                    steps._notes_range(self.context, product, publishing=True)
        self.context.state.answers['release_sha'] = self.target
        self.assertEqual(
            steps._notes_range(self.context, 'sdk', publishing=True).target_sha,
            self.target,
        )

    def test_preparation_rejects_target_behind_checked_out_commit(self):
        for product in ('sdk', 'backend'):
            with self.subTest(product=product):
                with self.assertRaisesRegex(
                    ValueError, 'target differs from the checked-out'
                ):
                    steps._preparation_range(self.context, product)

    def test_preparation_accepts_checked_out_target(self):
        self.git('checkout', '--detach', '-q', self.target)
        for product in ('sdk', 'backend'):
            with self.subTest(product=product):
                selected = steps._preparation_range(self.context, product)
                self.assertEqual(selected.target_sha, self.target)

    def test_changelog_and_curated_sdk_notes_share_classification(self):
        selected = steps._notes_range(self.context, 'sdk')
        sdk = steps._generate_sdk_release_notes(self.root, selected)
        path = self.root / 'SDK-RELEASE.md'
        path.write_text(
            '# Current Version (in development)\n\n'
            '## Upgrade actions\n\nBack up existing configuration.\n'
            '\n# 2.1.0\n\nPrevious release.\n'
        )
        steps._update_sdk_release_notes(path, '2.1.1', sdk)
        self.git('checkout', '--detach', '-q', self.target)
        self.context.runner.dry_run = False
        steps._update_changelog(self.context)
        changelog = (self.root / 'CHANGELOG.md').read_text()
        released = path.read_text().split('\n# 2.1.1\n', 1)[1]
        self.assertIn('Back up existing configuration.', released)
        for text in (released, changelog):
            self.assertIn('### Breaking changes', text)
            self.assertIn('### Performance', text)
            self.assertIn('support retries', text)
            self.assertNotIn('unrelated future fix', text)
            self.assertNotIn('contributor instructions', text)
        self.assertIn(selected.compare_url, changelog)

    def test_backend_unreleased_guidance_enters_version_and_history_survives(
        self,
    ):
        path = self.root / 'CHANGELOG.md'
        history = '## 2.1.0 (2026-01-01)\n\nOriginal history.\n'
        path.write_text(
            'Changelog\n\n## Unreleased\n\n### Upgrade notes\n\n'
            'Back up the database.\n\n' + history
        )
        self.context.runner.dry_run = False
        selected = steps._notes_range(self.context, 'backend')
        steps._update_changelog(self.context, selected)
        text = path.read_text()
        self.assertEqual(
            text.split('## 2.1.1', 1)[0], 'Changelog\n\n## Unreleased\n\n'
        )
        self.assertIn('Back up the database.', text.split('## 2.1.1', 1)[1])
        self.assertTrue(text.endswith(history))
        self.context.state = core.ReleaseState.load(self.context.state.path)
        steps._update_changelog(self.context, selected)
        self.assertEqual(path.read_text(), text)

    def test_sync_removes_only_published_guidance_after_preparation(
        self,
    ) -> None:
        path = self.root / 'CHANGELOG.md'
        header = 'Changelog\n\n## Unreleased\n\n'
        history = '## 2.1.0\n\nReviewed history.\n'
        published = (
            '### Migration\n\nBack up the database.\n\n'
            '### Upgrade notes\n\n- Read [the guide](docs/upgrade.md).\n'
            '- Restart the server.\n\n'
        )
        path.write_text(header + published + history)
        self.context.runner.dry_run = False
        selected = steps._notes_range(self.context, 'backend')
        self.context.metadata = core.ReleaseMetadata.from_version(
            'minor', '2.2.0'
        )
        steps._update_changelog(self.context, selected)
        tagged = path.read_text()

        synced = steps.sync_entry(header + published + history, tagged, '2.2.0')
        self.assertEqual(synced.split('## 2.2.0', 1)[0], header)

        # New and edited notes landed on main while the release was in flight.
        development = published.replace(
            '- Restart the server.',
            '- Restart the new worker.\n- Keep this new note.',
        )
        result = steps.sync_entry(
            header + development + history, tagged, '2.2.0'
        )
        self.assertEqual(
            result.split('## 2.2.0', 1)[0],
            header
            + '### Upgrade notes\n\n- Restart the new worker.\n- Keep this new note.\n\n',
        )
        self.assertEqual(result.count('Back up the database.'), 1)
        self.assertEqual(result.count('Read [the guide]'), 1)
        self.assertTrue(result.endswith(history))
        self.assertEqual(steps.sync_entry(result, tagged, '2.2.0'), result)

    def test_sync_pins_only_release_links_to_the_tag(self) -> None:
        original = 'Changelog\n\n## Unreleased\n\n[Future](docs/future.md)\n\n'
        tagged = (
            '## 2.2.0 (2026-10-27)\n\n'
            '[Upgrade](docs/upgrade.md#steps) and [SDK](./sdk/README.md "SDK").\n'
            '[External](https://example.org/) [Here](#notes) [Mail](mailto:a@example.org)\n'
            'Example: `[code](docs/example.md)`\n\n'
            '```md\n## Example\n[example](docs/example.md)\n```\n\n'
            '[guide][]\n\n[guide]: docs/guide.md\n\n## 2.1.0\n'
        )
        result = steps.sync_entry(original, tagged, '2.2.0')
        base = 'https://github.com/kubeflow/pipelines/blob/2.2.0/'
        expected = tagged.split('## 2.1.0')[0].rstrip() + '\n'
        expected = expected.replace('docs/upgrade.md', base + 'docs/upgrade.md')
        expected = expected.replace('./sdk/README.md', base + 'sdk/README.md')
        expected = (
            expected.split('[guide][]', 1)[0]
            + f'[guide](<{base}docs/guide.md>)\n'
        )
        self.assertEqual(result, original + expected)

    def test_sync_pins_multiline_references_inside_blocks(self) -> None:
        history = '## 2.1.0\n\nRead [guide name].\n\n[guide name]: old.md\n'
        original = '## Unreleased\n\n' + history
        tagged = (
            '## 2.2.0\n\n'
            '> Read [guide\n> name].\n\n'
            '- > See ![diagram][guide\n  > name] and [more](./more.md).\n\n'
            '[guide name]: docs/guide.md\n'
        )
        base = 'https://github.com/kubeflow/pipelines/blob/2.2.0/'
        raw = 'https://github.com/kubeflow/pipelines/raw/2.2.0/'
        result = steps.sync_entry(original, tagged, '2.2.0')
        self.assertEqual(
            result,
            '## Unreleased\n\n## 2.2.0\n\n'
            f'> Read [guide\n> name](<{base}docs/guide.md>).\n\n'
            f'- > See ![diagram](<{raw}docs/guide.md>) and [more]({base}more.md).\n\n'
            + history,
        )

    def test_sync_treats_unicode_separator_as_inline_content(self) -> None:
        original = '## Unreleased\n\nKeep\u2028this note.\n\n## 2.1.0\n'
        tagged = (
            '## 2.2.0\n\nRead [a](a.md).\u2028Keep this guidance.\n\n'
            'See [b](b.md).\n\n## 2.1.0\n'
        )
        base = 'https://github.com/kubeflow/pipelines/blob/2.2.0/'
        for newline in ('\n', '\r\n', '\r'):
            with self.subTest(newline=newline):
                result = steps.sync_entry(
                    original, tagged.replace('\n', newline), '2.2.0'
                )
                self.assertEqual(
                    result,
                    '## Unreleased\n\nKeep\u2028this note.\n\n'
                    f'## 2.2.0{newline}{newline}Read [a]({base}a.md).\u2028Keep this guidance.'
                    f'{newline}{newline}See [b]({base}b.md).\n\n## 2.1.0\n',
                )

    def test_sync_drops_heading_with_only_reference_definitions(self) -> None:
        from markdown_it import MarkdownIt

        shipped = (
            '### Fixes\n\n- Shipped [guide].\n\n[guide]: docs/guide.md\n\n'
        )
        history = '## 2.1.0\n\nSee [guide].\n'
        original = '## Unreleased\n\n' + shipped + history
        tagged = '## 2.2.0\n\n' + shipped
        result = steps.sync_entry(original, tagged, '2.2.0')
        self.assertEqual(result.count('### Fixes'), 1)
        self.assertTrue(result.endswith(history))
        self.assertIn(
            'href="docs/guide.md"', MarkdownIt('commonmark').render(result)
        )
        self.assertEqual(steps.sync_entry(result, tagged, '2.2.0'), result)

    def test_sync_pins_images_to_raw_content(self) -> None:
        from markdown_it import MarkdownIt

        tagged = (
            '## 2.2.0\n\n[Guide](./docs/guide.md)\n\n'
            '![Before](./docs/before.png) ![After][diagram]\n\n'
            '[diagram]: docs/after.png "Result"\n'
        )
        result = steps.sync_entry('## Unreleased\n', tagged, '2.2.0')
        rendered = MarkdownIt('commonmark').render(result)
        base = 'https://github.com/kubeflow/pipelines'
        self.assertIn(f'href="{base}/blob/2.2.0/docs/guide.md"', rendered)
        self.assertIn(f'src="{base}/raw/2.2.0/docs/before.png"', rendered)
        self.assertIn(f'src="{base}/raw/2.2.0/docs/after.png"', rendered)
        self.assertIn('title="Result"', rendered)

    def test_sync_keeps_shared_definition_from_pruned_list_item(self) -> None:
        from markdown_it import MarkdownIt

        shipped = (
            '- Shipped [Guide].\n\n  [Guide]: docs/shared.md "Shared"\n'
            '  [diagram]: docs/history.png "Diagram"\n'
            '  [unused]: docs/unused.md\n\n'
        )
        history = '## 2.1.0\n\n![figure][diagram]\n'
        original = (
            '## Unreleased\n\n' + shipped + '- Keep [guide].\n\n' + history
        )
        tagged = '## 2.2.0\n\n' + shipped
        result = steps.sync_entry(original, tagged, '2.2.0')
        self.assertEqual(result.count('Shipped'), 1)
        self.assertNotIn('unused.md', result)
        self.assertTrue(result.endswith(history))
        rendered = MarkdownIt('commonmark').render(result)
        self.assertIn('href="docs/shared.md" title="Shared"', rendered)
        self.assertIn(
            'src="docs/history.png" alt="figure" title="Diagram"', rendered
        )
        self.assertIn('/blob/2.2.0/docs/shared.md', rendered)

    def test_sync_keeps_changed_nested_reference_target(self) -> None:
        note = '- > Read [guide\n  > name].\n\n'
        original = '## Unreleased\n\n' + note + '[guide name]: next.md\n\n'
        tagged = '## 2.2.0\n\n' + note + '[guide name]: shipped.md\n'
        result = steps.sync_entry(original, tagged, '2.2.0')
        self.assertTrue(result.startswith(original))
        self.assertIn('/blob/2.2.0/shipped.md', result)

    def test_sync_keeps_notes_with_changed_reference_targets(self) -> None:
        notes = 'Read [guide][g].\n\n- See [g][].\n\n'
        original = '## Unreleased\n\n' + notes + '[g]: docs/new.md\n\n'
        tagged = '## 2.2.0\n\n' + notes + '[g]: docs/old.md\n'
        result = steps.sync_entry(original, tagged, '2.2.0')
        self.assertTrue(result.startswith(original))
        self.assertEqual(result.count('/blob/2.2.0/docs/old.md'), 2)

    def test_sync_isolates_references_from_preserved_history(self) -> None:
        history = '## 2.1.0\n\nRead [g].\n\n[g]: docs/history.md\n'
        original = '## Unreleased\n\n' + history
        tagged = (
            '## 2.2.0\n\n[Intro][g] and [outside].\n\n'
            '[g]: docs/release.md\n\n## 2.1.0\n\n'
            '[outside]: docs/guide.md#steps "Guide"\n'
        )
        result = steps.sync_entry(original, tagged, '2.2.0')
        self.assertTrue(result.endswith(history))
        self.assertEqual(result.count('[g]:'), 1)
        from markdown_it import MarkdownIt

        rendered = MarkdownIt('commonmark').render(result)
        base = 'https://github.com/kubeflow/pipelines/blob/2.2.0/'
        self.assertIn(
            f'href="{base}docs/guide.md#steps" title="Guide"', rendered
        )
        self.assertIn(f'href="{base}docs/release.md"', rendered)
        self.assertIn('href="docs/history.md"', rendered)

    def test_backend_preparation_retries_after_interrupted_write(self):
        path = self.root / 'CHANGELOG.md'
        original = (
            'Changelog\n\n## Unreleased\n\nKeep this migration warning.\n'
        )
        path.write_text(original)
        self.context.runner.dry_run = False
        selected = steps._notes_range(self.context, 'backend')
        write_text = Path.write_text
        temporary_file = previews.NamedTemporaryFile
        temporary_paths = []

        def interrupted(target, text, *args, **kwargs):
            if target == path:
                write_text(target, text[:8], *args, **kwargs)
                raise OSError('interrupted changelog write')
            return write_text(target, text, *args, **kwargs)

        def partial_temporary_file(*args, **kwargs):
            file = temporary_file(*args, **kwargs)
            temporary_paths.append(Path(file.name))
            write = file.write

            def partial_write(contents):
                write(contents[:8])
                file.flush()
                raise OSError('interrupted changelog write')

            file.write = partial_write
            return file

        with (
            mock.patch.object(Path, 'write_text', interrupted),
            mock.patch.object(
                previews, 'NamedTemporaryFile', partial_temporary_file
            ),
        ):
            with self.assertRaisesRegex(OSError, 'interrupted'):
                steps._update_changelog(self.context, selected)
        self.assertEqual(path.read_text(), original)
        self.assertTrue(temporary_paths)
        self.assertTrue(all(not p.exists() for p in temporary_paths))
        self.context.state = core.ReleaseState.load(self.context.state.path)
        saved_entry = self.context.state.answers['prepared_changelog']['entry']
        steps._update_changelog(self.context, selected)
        prepared = path.read_text()
        steps._update_changelog(self.context, selected)
        self.assertEqual(path.read_text(), prepared)
        self.assertIn(saved_entry, prepared)
        self.assertEqual(prepared.count('Keep this migration warning.'), 1)

    def test_backend_preparation_retries_after_failed_replacement(self):
        path = self.root / 'CHANGELOG.md'
        original = (
            'Changelog\n\n## Unreleased\n\nKeep this migration warning.\n\n'
            '## 2.1.0 (2026-01-01)\n\nOriginal history.\n'
        )
        path.write_text(original)
        self.context.runner.dry_run = False
        selected = steps._notes_range(self.context, 'backend')
        replace = previews.os.replace
        temporary_paths = []

        def interrupted(source, target):
            if Path(target) == path:
                temporary_paths.append(Path(source))
                raise OSError('interrupted changelog replacement')
            return replace(source, target)

        with mock.patch.object(previews.os, 'replace', interrupted):
            with self.assertRaisesRegex(OSError, 'interrupted'):
                steps._update_changelog(self.context, selected)
        self.assertEqual(path.read_text(), original)
        self.assertTrue(temporary_paths)
        self.assertTrue(all(not p.exists() for p in temporary_paths))
        self.context.state = core.ReleaseState.load(self.context.state.path)
        steps._update_changelog(self.context, selected)
        prepared = path.read_text()
        steps._update_changelog(self.context, selected)
        self.assertEqual(path.read_text(), prepared)
        self.assertEqual(prepared.count('Keep this migration warning.'), 1)
        self.assertTrue(prepared.endswith('Original history.\n'))

    def test_backend_preparation_rejects_changed_range_on_resume(self):
        path = self.root / 'CHANGELOG.md'
        path.write_text('Changelog\n\n## Unreleased\n\nKeep upgrade advice.\n')
        self.context.runner.dry_run = False
        selected = steps._notes_range(self.context, 'backend')
        steps._update_changelog(self.context, selected)
        original = path.read_text()
        self.context.state = core.ReleaseState.load(self.context.state.path)
        self.context.release_target = 'HEAD'
        changed = steps._notes_range(self.context, 'backend')
        with self.assertRaisesRegex(ValueError, 'range changed'):
            steps._update_changelog(self.context, changed)
        self.assertEqual(path.read_text(), original)

    def test_backend_retry_refuses_to_overwrite_edited_version(self):
        path = self.root / 'CHANGELOG.md'
        self.context.runner.dry_run = False
        selected = steps._notes_range(self.context, 'backend')
        steps._update_changelog(self.context, selected)
        original = path.read_text()
        steps._update_changelog(self.context, selected)
        self.assertEqual(path.read_text(), original)
        edited = original.replace(
            'support retries', 'support retries with required migration'
        )
        path.write_text(edited)
        with self.assertRaisesRegex(ValueError, 'reviewed|edited'):
            steps._update_changelog(self.context, selected)
        self.assertEqual(path.read_text(), edited)

    def test_changed_target_rejects_preview_without_losing_edits(self):
        selected = steps._notes_range(self.context, 'sdk')
        path = steps._release_notes_preview(
            self.context, 'sdk-2.1.1', lambda: 'Generated notes', selected
        )
        path.write_text('Reviewed migration instructions.\n')
        self.context.release_target = 'HEAD'
        changed = steps._notes_range(self.context, 'sdk')
        with self.assertRaisesRegex(ValueError, 'Release range changed'):
            steps._release_notes_preview(
                self.context, 'sdk-2.1.1', lambda: 'Replacement notes', changed
            )
        self.assertEqual(path.read_text(), 'Reviewed migration instructions.\n')

    def test_regeneration_keeps_edits_and_refreshes_real_sdk_history(self):
        steps.step_create_sdk_release(self.context)
        path = self.root / 'release-state-notes/sdk-2.1.1.md'
        original = path.read_text()
        sidecar = path.with_suffix('.json')
        self.assertEqual(
            json.loads(sidecar.read_text())['generated_notes'], original
        )
        path.write_text(
            re.sub(
                r'<!-- TODO:.*?-->',
                '',
                original.replace(
                    editorial_scaffold('sdk').splitlines()[2],
                    'Handwritten upgrade advice.',
                ),
                flags=re.DOTALL,
            )
        )
        self.context.release_target = 'HEAD'
        with contextlib.chdir(self.root):
            result = CliRunner().invoke(
                app,
                [
                    'regenerate-notes',
                    '--product',
                    'sdk',
                    '--version',
                    '2.1.1',
                    '--previous-sdk-release',
                    'sdk-2.1.0',
                    '--release-target',
                    'HEAD',
                    '--state-file',
                    str(self.context.state.path),
                ],
            )
        self.assertEqual(result.exit_code, 0, result.output)
        self.assertIn('preview regenerated', result.output)
        self.assertIn('Handwritten upgrade advice.', path.read_text())
        self.assertIn('unrelated future fix', path.read_text())
        self.assertNotIn('<!-- TODO:', path.read_text())
        self.assertEqual(
            json.loads(sidecar.read_text())['target_sha'],
            self.git('rev-parse', 'HEAD'),
        )
        with mock.patch.object(self.context.runner, 'run') as run:
            steps.step_create_sdk_release(self.context)
        run.assert_not_called()
        self.assertFalse(self.context.state.path.exists())
        self.assertTrue(steps.regenerate_release_notes(self.context, 'sdk'))
        self.assertEqual(
            path.read_text().count('Handwritten upgrade advice.'), 1
        )

    def test_regeneration_saves_repaired_generated_blocks(self):
        selected = steps._notes_range(self.context, 'sdk')
        generated = steps._sdk_release_body(self.context, selected)
        path = steps._release_notes_preview(
            self.context, 'sdk-2.1.1', lambda: generated, selected
        )
        # Model a clean merge that retained prose but omitted managed blocks.
        merged = 'Reviewed café migration instructions.\n'
        result = subprocess.CompletedProcess([], 0, merged.encode('utf-8'), b'')
        with mock.patch.object(previews.subprocess, 'run', return_value=result):
            self.assertTrue(
                previews.regenerate_preview(path, selected, generated)
            )
        saved = path.read_text()
        self.assertTrue(saved.startswith(merged))
        for section in ('credits', 'assets'):
            pattern = rf'<!-- kfpr:generated:{section}:start -->.*?<!-- kfpr:generated:{section}:end -->'
            self.assertEqual(
                re.findall(pattern, saved, re.DOTALL),
                re.findall(pattern, generated, re.DOTALL),
            )
        self.assertEqual(saved.count('## Assets'), 1)

    def test_preview_scaffold_is_shared_and_editorial_warnings_are_advisory(
        self,
    ):
        for product, render in (
            ('sdk', steps._sdk_release_body),
            ('backend', steps._backend_release_body),
        ):
            selected = steps._notes_range(self.context, product)
            body = render(self.context, selected)
            self.assertTrue(body.startswith('## Highlights\n'))
            self.assertIn('## Bug fixes', body)
            self.assertIn('## Contributors', body)
            self.assertIn('## Security improvements', body)
            self.assertIn('## Assets', body)
            self.assertEqual(
                body.count('## Installation'), int(product == 'sdk')
            )
            self.assertLess(
                body.index('## Action required'),
                body.index('Commit reference for editors'),
            )
        selected = steps._notes_range(self.context, 'backend')
        self.context.runner.dry_run = False
        with (
            contextlib.redirect_stdout(io.StringIO()) as output,
            mock.patch.object(steps, 'confirm') as confirm,
        ):
            path = steps._release_notes_preview(
                self.context,
                '2.1.1',
                lambda: (
                    editorial_scaffold() + '## Features\n\n* Added retries\n'
                ),
                selected,
            )
        confirm.assert_called_once()
        self.assertIn('Release notes warning:', output.getvalue())
        self.assertTrue(path.exists())

    def test_unresolved_conflicts_block_publication_before_review(self):
        selected = steps._notes_range(self.context, 'backend')
        path = steps._release_notes_preview(
            self.context, '2.1.1', lambda: 'Generated', selected
        )
        path.write_text(
            '<<<<<<< edited\nMy text\n=======\nNew text\n>>>>>>> generated\n'
        )
        self.context.runner.dry_run = False
        with mock.patch.object(steps, 'confirm') as confirm:
            with self.assertRaisesRegex(ValueError, 'conflict markers'):
                steps._release_notes_preview(
                    self.context, '2.1.1', lambda: '', selected
                )
        confirm.assert_not_called()
        path.write_text('Resolved heading\n=======\n\nResolved text\n')
        with mock.patch.object(steps, 'confirm') as confirm:
            steps._release_notes_preview(
                self.context, '2.1.1', lambda: '', selected
            )
        confirm.assert_called_once()

    def test_conflicts_added_during_review_block_publication(self):
        selected = steps._notes_range(self.context, 'backend')
        path = steps._release_notes_preview(
            self.context, '2.1.1', lambda: 'Generated', selected
        )
        self.context.runner.dry_run = False
        with mock.patch.object(
            steps,
            'confirm',
            side_effect=lambda _: path.write_text('<<<<<<< edited\n'),
        ):
            with self.assertRaisesRegex(ValueError, 'conflict markers'):
                steps._release_notes_preview(
                    self.context, '2.1.1', lambda: '', selected
                )

    def test_missing_provenance_rejects_existing_notes(self):
        selected = steps._notes_range(self.context, 'sdk')
        path = steps._release_notes_preview(
            self.context, 'sdk-2.1.1', lambda: 'Reviewed notes', selected
        )
        path.with_suffix('.json').unlink()
        with self.assertRaisesRegex(ValueError, 'provenance is missing'):
            steps._release_notes_preview(
                self.context, 'sdk-2.1.1', lambda: 'Replacement notes', selected
            )
        self.assertEqual(path.read_text(), 'Reviewed notes\n')

    def write_reviewed_notes(self):
        for tag, publish in (
            ('sdk-2.1.1', steps.step_create_sdk_release),
            ('2.1.1', steps.step_create_backend_release),
        ):
            publish(self.context)
            path = self.root / 'release-state-notes' / f'{tag}.md'
            path.write_text('Reviewed user-facing changes.\n')

    def test_first_publication_can_complete_fresh_drafts_at_edit_prompt(self):
        self.context.runner.dry_run = False
        directory = self.root / 'release-state-notes'

        def edit(_prompt):
            for tag in ('sdk-2.1.1', '2.1.1'):
                draft = directory / f'{tag}.md'
                self.assertIn('<!-- TODO:', draft.read_text())
                draft.write_text('Reviewed release notes.\n')

        with (
            mock.patch.object(
                self.context.runner,
                'run',
                return_value=subprocess.CompletedProcess([], 1),
            ) as run,
            mock.patch.object(
                self.context.runner, 'capture', return_value='[[]]'
            ),
            mock.patch.object(
                steps, '_remote_release_sha', return_value=self.target
            ),
            mock.patch.object(steps, 'confirm', side_effect=edit) as confirm,
            contextlib.redirect_stdout(io.StringIO()) as output,
        ):
            steps.step_create_sdk_release(self.context)

        confirm.assert_called_once()
        for product in ('backend', 'sdk'):
            self.assertRegex(output.getvalue(), rf'{product}: [^\n]*unfinished')
        self.assertIn(
            ['gh', 'release', 'create', 'sdk-2.1.1'],
            [call.args[0][:4] for call in run.call_args_list],
        )

    def test_publication_uses_resolved_target_and_reviewed_file(self):
        self.write_reviewed_notes()
        for product, remote_sha, publish in (
            ('sdk', self.target, steps.step_create_sdk_release),
            ('backend', self.target, steps.step_create_backend_release),
            ('backend', '', steps.step_create_backend_release),
        ):
            with self.subTest(product=product, remote_sha=remote_sha):
                tag = 'sdk-2.1.1' if product == 'sdk' else '2.1.1'
                path = self.root / 'release-state-notes' / f'{tag}.md'
                self.context.runner.dry_run = False
                with (
                    mock.patch.object(
                        self.context.runner,
                        'run',
                        return_value=subprocess.CompletedProcess([], 1),
                    ) as run,
                    mock.patch.object(
                        self.context.runner, 'capture', return_value='[[]]'
                    ),
                    mock.patch.object(steps, 'confirm'),
                    mock.patch.object(
                        steps, '_remote_release_sha', return_value=remote_sha
                    ),
                ):
                    publish(self.context)
                create = next(
                    call.args[0]
                    for call in run.call_args_list
                    if call.args[0][:3] == ['gh', 'release', 'create']
                )
                self.assertEqual(
                    create[create.index('--target') + 1], self.target
                )
                self.assertEqual(
                    Path(create[create.index('--notes-file') + 1]).resolve(),
                    path.resolve(),
                )
                self.assertTrue(
                    path.read_text().startswith(
                        'Reviewed user-facing changes.\n'
                    )
                )
                self.assertIn('## Contributors', path.read_text())
                self.assertIn('## Assets', path.read_text())

    def test_publication_rechecks_advisory_coverage_on_resume_and_after_edits(
        self,
    ):
        issue = 'GHSA-j53r-x5f5-j4hr'
        url = (
            f'https://github.com/kubeflow/pipelines/security/advisories/{issue}'
        )
        published = [
            [
                {
                    'ghsa_id': issue,
                    'html_url': url,
                    'summary': 'Backend downtime advisory',
                    'published_at': '2026-11-18T12:00:00Z',
                    'state': 'published',
                    'vulnerabilities': [
                        {
                            'package': {
                                'ecosystem': 'go',
                                'name': 'github.com/kubeflow/pipelines',
                            },
                            'patched_versions': '2.1.1',
                        }
                    ],
                }
            ]
        ]
        self.write_reviewed_notes()
        backend = self.root / 'release-state-notes' / '2.1.1.md'
        self.context.state.mark_done('create-sdk-release')
        self.context.runner.dry_run = False
        for edit_during_review in (False, True):
            with self.subTest(edit_during_review=edit_during_review):
                body = (
                    f'Fixed the backend availability issue. [{issue}]({url})\n'
                )
                backend.write_text(
                    body if edit_during_review else 'Reviewed fixes.\n'
                )

                def confirm(_prompt):
                    if edit_during_review:
                        backend.write_text('Reviewed fixes.\n')

                def capture(command, **kwargs):
                    if any('security-advisories?' in arg for arg in command):
                        return json.dumps(published)
                    self.assertIn('sdk-2.1.1', ' '.join(command))
                    return 'Published SDK notes.'

                with (
                    mock.patch.object(
                        self.context.runner,
                        'capture',
                        side_effect=capture,
                    ),
                    mock.patch.object(self.context.runner, 'run') as run,
                    mock.patch.object(steps, 'confirm', side_effect=confirm),
                    mock.patch.object(
                        steps, '_remote_release_sha', return_value=self.target
                    ),
                ):
                    with self.assertRaisesRegex(
                        (ValueError, RuntimeError), issue
                    ):
                        steps.step_create_backend_release(self.context)
                self.assertFalse(
                    any(
                        call.args[0][:3] == ['gh', 'release', 'create']
                        for call in run.call_args_list
                    )
                )

    def test_tag_moving_during_review_cannot_publish(self):
        self.write_reviewed_notes()
        self.context.runner.dry_run = False
        with (
            mock.patch.object(
                self.context.runner,
                'run',
                return_value=subprocess.CompletedProcess([], 1),
            ) as run,
            mock.patch.object(
                self.context.runner, 'capture', return_value='[[]]'
            ),
            mock.patch.object(steps, 'confirm'),
            mock.patch.object(
                steps,
                '_remote_release_sha',
                side_effect=[self.target, 'f' * 40],
            ),
        ):
            with self.assertRaisesRegex(ValueError, 'differs'):
                steps.step_create_sdk_release(self.context)
        self.assertFalse(
            any(
                call.args[0][:3]
                in (['gh', 'release', 'create'], ['gh', 'release', 'delete'])
                for call in run.call_args_list
            )
        )

    def test_dry_run_does_not_restore_deleted_blocks_in_existing_draft(self):
        steps.step_create_sdk_release(self.context)
        path = self.root / 'release-state-notes/sdk-2.1.1.md'
        path.write_text('My complete rewrite.\n')
        steps.step_create_sdk_release(self.context)
        self.assertEqual(path.read_text(), 'My complete rewrite.\n')

    def test_remote_tag_mismatch_or_missing_sdk_blocks_publication(self):
        for product, remote_sha, publish in (
            ('sdk', 'f' * 40, steps.step_create_sdk_release),
            ('sdk', '', steps.step_create_sdk_release),
            ('backend', 'f' * 40, steps.step_create_backend_release),
        ):
            with self.subTest(product=product, remote_sha=remote_sha):
                self.context.runner.dry_run = True
                publish(self.context)
                tag = 'sdk-2.1.1' if product == 'sdk' else '2.1.1'
                path = self.root / 'release-state-notes' / f'{tag}.md'
                reviewed = 'Reviewed migration instructions.\n'
                path.write_text(reviewed)
                self.context.runner.dry_run = False
                with (
                    mock.patch.object(
                        self.context.runner,
                        'run',
                        return_value=subprocess.CompletedProcess([], 0),
                    ) as run,
                    mock.patch.object(steps, 'confirm'),
                    mock.patch.object(steps, 'prompt_choice', return_value='r'),
                    mock.patch.object(
                        steps, '_remote_release_sha', return_value=remote_sha
                    ),
                ):
                    with self.assertRaises(ValueError):
                        publish(self.context)
                mutations = [
                    call.args[0]
                    for call in run.call_args_list
                    if call.args[0][:3]
                    in (
                        ['gh', 'release', 'create'],
                        ['gh', 'release', 'delete'],
                    )
                ]
                self.assertEqual(mutations, [])
                self.assertEqual(path.read_text(), reviewed)


class RemoteReleaseTagTest(unittest.TestCase):
    def test_annotated_tag_uses_peeled_commit(self):
        ref = 'refs/tags/sdk-2.1.1'
        tag_object = 'a' * 40
        commit = 'b' * 40
        output = f'{tag_object}\t{ref}\n{commit}\t{ref}^{{}}\n'
        with mock.patch.object(subprocess, 'check_output', return_value=output):
            self.assertEqual(
                steps._remote_release_sha(Path('/unused'), 'sdk-2.1.1'), commit
            )

    def test_lightweight_tag_uses_direct_commit(self):
        commit = 'b' * 40
        with mock.patch.object(
            subprocess,
            'check_output',
            return_value=f'{commit}\trefs/tags/2.1.1\n',
        ):
            self.assertEqual(
                steps._remote_release_sha(Path('/unused'), '2.1.1'), commit
            )

    def test_absent_tag_returns_empty_commit(self):
        with mock.patch.object(subprocess, 'check_output', return_value=''):
            self.assertEqual(
                steps._remote_release_sha(Path('/unused'), '2.1.1'), ''
            )


if __name__ == '__main__':
    unittest.main()
