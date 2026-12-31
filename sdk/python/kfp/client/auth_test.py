# Copyright 2023 The Kubeflow Authors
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
import stat
import tempfile
from pathlib import Path
from types import SimpleNamespace
from typing import Type
from unittest.mock import ANY, MagicMock, patch

import google.auth.compute_engine.credentials
import google.oauth2.credentials
import google.oauth2.service_account
from absl.testing import parameterized

from kfp.client import auth


class TestAuth(parameterized.TestCase):
    @parameterized.named_parameters(('read', False), ('write', True))
    def test_windows_cache_rejects_reparse_point(self, write: bool) -> None:
        # Simulate a link introduced after the path check. The Windows open
        # must address the reparse point itself, never its target.
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.write_text('{}')
            winapi = MagicMock()
            crt = MagicMock()
            crt.open_osfhandle.side_effect = lambda *_: os.open(
                cache, os.O_RDONLY
            )
            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.dict('sys.modules', {'_winapi': winapi, 'msvcrt': crt}),
                patch.object(
                    auth, '_secure_credentials_directory'
                ) as directory,
                patch.object(os.path, 'islink', return_value=False),
                patch.object(
                    os,
                    'lstat',
                    return_value=SimpleNamespace(
                        st_file_attributes=stat.FILE_ATTRIBUTE_REPARSE_POINT,
                    ),
                ),
            ):
                directory.return_value.__enter__.return_value = home
                with self.assertRaisesRegex(PermissionError, 'symbolic link'):
                    if write:
                        auth._write_local_credentials({'new': True})
                    else:
                        auth._read_local_credentials()
                self.assertTrue(
                    winapi.CreateFile.call_args.args[5] & 0x00200000
                )
            self.assertEqual(cache.read_text(), '{}')

    def test_replacement_ignores_restrictive_umask(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.write_text('{}')
            cache.chmod(0o600)
            with patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)):
                old_umask = os.umask(0o777)
                try:
                    auth._write_local_credentials({'valid': True})
                finally:
                    os.umask(old_umask)
                self.assertEqual(stat.S_IMODE(cache.stat().st_mode), 0o600)
                self.assertEqual(
                    auth._read_local_credentials(), {'valid': True}
                )

    def test_windows_cache_creation_uses_private_descriptor(self) -> None:
        with (
            tempfile.TemporaryDirectory() as home,
            patch.object(
                auth,
                'LOCAL_KFP_CREDENTIAL',
                os.path.join(home, 'credentials.json'),
            ),
            patch.object(auth, '_secure_credentials_directory') as directory,
            patch.object(auth, '_open_existing_cache'),
            patch.object(
                auth, '_create_windows_cache', side_effect=PermissionError
            ) as create,
            patch.object(os, 'replace') as replace,
        ):
            directory.return_value.__enter__.return_value = home
            with self.assertRaises(PermissionError):
                auth._write_local_credentials({'new': True})
            create.assert_called_once()
            replace.assert_not_called()

    def test_windows_cache_does_not_inherit_directory_acl(self) -> None:
        if os.name != 'nt':
            self.skipTest('requires Windows ACLs')
        import subprocess

        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.write_text('{}')
            with patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)):
                auth._write_local_credentials({'new': True})
                self.assertEqual(auth._read_local_credentials(), {'new': True})
            result = subprocess.run(
                [
                    'powershell.exe',
                    '-NoProfile',
                    '-NonInteractive',
                    '-Command',
                    '(Get-Acl -LiteralPath $env:KFP_TEST_CACHE).Sddl',
                ],
                env={**os.environ, 'KFP_TEST_CACHE': str(cache)},
                text=True,
                capture_output=True,
                check=True,
            )
            self.assertIn('D:P(A;;FA;;;OW)', result.stdout)

    def test_shared_settings_directory_keeps_its_mode(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            directory = Path(home)
            (directory / 'context.json').write_text('{}')
            directory.chmod(0o755)
            with patch.object(
                auth,
                'LOCAL_KFP_CREDENTIAL',
                str(directory / 'credentials.json'),
            ):
                self.assertEqual(auth._read_local_credentials(), {})
                auth._write_local_credentials({'new': True})
                self.assertEqual(auth._read_local_credentials(), {'new': True})
            self.assertEqual(stat.S_IMODE(directory.stat().st_mode), 0o755)

    @parameterized.parameters((0o775, 0o755), (0o777, 0o755), (0o770, 0o750))
    def test_other_writers_are_removed_from_cache_directory(
        self, before: int, after: int
    ) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.write_text('{"saved": true}')
            with patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)):
                cache.parent.chmod(before)
                self.assertEqual(
                    auth._read_local_credentials(), {'saved': True}
                )
                self.assertEqual(
                    stat.S_IMODE(cache.parent.stat().st_mode), after
                )
                cache.parent.chmod(before)
                auth._write_local_credentials({'new': True})
                self.assertEqual(auth._read_local_credentials(), {'new': True})
                self.assertEqual(
                    stat.S_IMODE(cache.parent.stat().st_mode), after
                )

    @parameterized.parameters(NotADirectoryError, PermissionError)
    def test_unusable_home_allows_service_account(
        self, error: Type[OSError]
    ) -> None:
        with (
            patch.object(os, 'lstat', side_effect=error),
            patch.object(auth, 'get_auth_token_from_sa', return_value='id'),
        ):
            self.assertEqual(
                auth.get_auth_token('audience', None, None), ('id', False)
            )

    def test_cache_directory_that_stays_writable_is_rejected(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.write_text('{}')
            cache.parent.chmod(0o770)
            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(os, 'fchmod', side_effect=OSError),
            ):
                with self.assertRaisesRegex(PermissionError, 'writable'):
                    auth._read_local_credentials()
                with self.assertRaisesRegex(PermissionError, 'writable'):
                    auth._write_local_credentials({'new': True})
                self.assertEqual(cache.read_text(), '{}')

    def test_windows_cache_checks_owner_and_acl(self) -> None:
        security = MagicMock()
        security.GetTokenInformation.return_value = ('user', 0)
        security.ConvertStringSidToSid.side_effect = str
        security.ACCESS_ALLOWED_ACE_TYPE = 0
        security.ACCESS_DENIED_ACE_TYPE = 1
        descriptor = security.GetSecurityInfo.return_value
        owner = descriptor.GetSecurityDescriptorOwner
        acl = descriptor.GetSecurityDescriptorDacl.return_value
        acl.GetAceCount.return_value = 1
        files = MagicMock()
        files.GetFileInformationByHandle.return_value = (0,)
        with patch.dict(
            'sys.modules',
            {
                'win32api': MagicMock(),
                'win32con': SimpleNamespace(
                    TOKEN_QUERY=8,
                    GENERIC_READ=0x80000000,
                    GENERIC_EXECUTE=0x20000000,
                ),
                'win32file': files,
                'win32security': security,
            },
        ):
            owner.return_value = 'other'
            with self.assertRaisesRegex(PermissionError, 'not owned'):
                auth._verify_windows_cache(1, directory=False)
            owner.return_value = 'user'
            acl.GetAce.return_value = ((0, 0), 1, 'other')
            with self.assertRaisesRegex(PermissionError, 'another principal'):
                auth._verify_windows_cache(1, directory=False)
            auth._verify_windows_cache(1, directory=True)
            acl.GetAce.return_value = ((0, 0), 2, 'other')
            with self.assertRaisesRegex(PermissionError, 'another principal'):
                auth._verify_windows_cache(1, directory=True)
            acl.GetAce.return_value = ((0, 0), 1, 'user')
            auth._verify_windows_cache(1, directory=False)

    def test_private_cache_needs_no_chmod(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.write_text('{}')
            cache.chmod(0o600)
            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(os, 'fchmod', side_effect=PermissionError),
            ):
                self.assertEqual(auth._read_local_credentials(), {})

    def test_fifo_cache_is_rejected_without_waiting(self) -> None:
        if os.name != 'posix':
            self.skipTest('requires a FIFO')
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            os.mkfifo(cache)
            real_open = os.open

            def checked_open(path: str, flags: int, **kwargs: int) -> int:
                if path == cache.name:
                    self.assertTrue(flags & os.O_NONBLOCK)
                return real_open(path, flags, **kwargs)

            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(os, 'open', side_effect=checked_open),
                self.assertRaisesRegex(PermissionError, 'regular file'),
            ):
                auth._read_local_credentials()

    def test_failed_cache_write_preserves_previous_contents(self) -> None:
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.write_text('{}')
            with patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)):
                with self.assertRaises(TypeError):
                    auth._write_local_credentials({'bad': object()})
                self.assertEqual(cache.read_text(), '{}')
                with (
                    patch.object(os, 'replace', side_effect=OSError),
                    self.assertRaises(OSError),
                ):
                    auth._write_local_credentials({'valid': True})
                self.assertEqual(cache.read_text(), '{}')
                self.assertEqual(list(Path(home).iterdir()), [cache])
                auth._write_local_credentials({'valid': True})
                self.assertEqual(
                    auth._read_local_credentials(), {'valid': True}
                )

    def test_absent_cache_skips_windows_directory_policy(self) -> None:
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(os, 'name', 'nt'),
                patch.object(
                    auth,
                    '_windows_cache_directory',
                    side_effect=PermissionError,
                ) as check,
            ):
                self.assertEqual(auth._read_local_credentials(), {})
                check.assert_not_called()
                cache.write_text('{}')
                with self.assertRaises(PermissionError):
                    auth._read_local_credentials()

    def test_missing_entry_in_group_writable_directory(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            cache.parent.chmod(0o770)
            with patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)):
                self.assertEqual(auth._read_local_credentials(), {})
                # Reading an absent cache leaves the directory alone.
                self.assertEqual(
                    stat.S_IMODE(cache.parent.stat().st_mode), 0o770
                )

    def test_missing_cache_allows_service_account(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX ownership checks are required')
        with tempfile.TemporaryDirectory() as home:
            cache = Path(home) / 'credentials.json'
            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(os, 'geteuid', return_value=os.geteuid() + 1),
                patch.object(os, 'fchmod') as chmod,
                patch.object(auth, 'get_auth_token_from_sa', return_value='id'),
            ):
                self.assertEqual(
                    auth.get_auth_token('audience', None, None), ('id', False)
                )
                chmod.assert_not_called()

    @parameterized.named_parameters(
        ('new_cache', False), ('existing_cache', True)
    )
    def test_iap_credential_cache_is_private_before_token_reuse(
        self, existing: bool
    ) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            directory = Path(home) / '.config' / 'kfp'
            cache = directory / 'credentials.json'
            if existing:
                directory.mkdir(parents=True, mode=0o755)
                directory.chmod(0o755)
                cache.write_text(
                    json.dumps(
                        {
                            'audience': {
                                'other_client_id': 'oauth-client',
                                'other_client_secret': 'client-secret',
                                'refresh_token': 'refresh-token',
                            }
                        }
                    )
                )
                cache.chmod(0o644)
            old_umask = os.umask(0o022)
            try:
                with (
                    patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                    patch.object(
                        auth,
                        'get_refresh_token_from_client_id',
                        return_value=('refresh-token', True),
                    ) as get_refresh,
                    patch.object(
                        auth,
                        'id_token_from_refresh_token',
                        return_value='id-token',
                    ) as refresh_id_token,
                ):
                    token, reused = auth.get_auth_token(
                        'audience', 'oauth-client', 'client-secret'
                    )
            finally:
                os.umask(old_umask)

            self.assertEqual((token, reused), ('id-token', True))
            self.assertEqual(
                stat.S_IMODE(directory.stat().st_mode),
                0o755 if existing else 0o700,
            )
            self.assertEqual(stat.S_IMODE(cache.stat().st_mode), 0o600)
            self.assertEqual(
                json.loads(cache.read_text())['audience']['refresh_token'],
                'refresh-token',
            )
            self.assertEqual(get_refresh.call_count, 0 if existing else 1)
            refresh_id_token.assert_called_once_with(
                'oauth-client', 'client-secret', 'refresh-token', 'audience'
            )

    def test_iap_credential_cache_rejects_symlink(self) -> None:
        with tempfile.TemporaryDirectory() as home:
            directory = Path(home) / '.config' / 'kfp'
            directory.mkdir(parents=True)
            target = Path(home) / 'other.json'
            target.write_text('{}')
            cache = directory / 'credentials.json'
            cache.symlink_to(target)
            with patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)):
                with self.assertRaisesRegex(PermissionError, 'symbolic link'):
                    auth.get_auth_token('audience', None, None)
            self.assertEqual(target.read_text(), '{}')

    def test_iap_credential_cache_rejects_symlinked_directory(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX permissions are required')
        with tempfile.TemporaryDirectory() as home:
            target = Path(home) / 'other'
            target.mkdir(mode=0o755)
            target.chmod(0o755)
            config = Path(home) / '.config'
            config.mkdir()
            (config / 'kfp').symlink_to(target, target_is_directory=True)
            cache = config / 'kfp' / 'credentials.json'
            with patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)):
                with self.assertRaises(OSError):
                    auth.get_auth_token('audience', None, None)
            self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o755)

    @parameterized.named_parameters(('read', False), ('write', True))
    def test_iap_credential_cache_is_bound_to_verified_directory(
        self, write: bool
    ) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX directory descriptors are required')
        with tempfile.TemporaryDirectory() as home:
            config = Path(home) / '.config'
            directory = config / 'kfp'
            directory.mkdir(parents=True)
            cache = directory / 'credentials.json'
            cache.write_text(
                json.dumps(
                    {
                        'audience': {
                            'other_client_id': 'oauth-client',
                            'other_client_secret': 'client-secret',
                            'refresh_token': 'original-token',
                        }
                    }
                )
            )
            attacker = Path(home) / 'attacker'
            attacker.mkdir()
            (attacker / 'credentials.json').write_text(
                json.dumps(
                    {
                        'audience': {
                            'other_client_id': 'oauth-client',
                            'other_client_secret': 'client-secret',
                            'refresh_token': 'attacker-token',
                        }
                    }
                )
            )
            real_islink = os.path.islink
            swapped = False

            def swap_before_cache_open(path: str) -> bool:
                nonlocal swapped
                if path == str(cache) and not swapped:
                    swapped = True
                    directory.rename(config / 'moved')
                    directory.symlink_to(attacker, target_is_directory=True)
                return real_islink(path)

            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(
                    auth.os.path, 'islink', side_effect=swap_before_cache_open
                ),
                patch.object(
                    auth,
                    'id_token_from_refresh_token',
                    side_effect=lambda *args: args[2],
                ),
            ):
                if write:
                    auth._write_local_credentials({'new': True})
                    self.assertEqual(
                        json.loads((config / 'moved' / cache.name).read_text()),
                        {'new': True},
                    )
                else:
                    token, reused = auth.get_auth_token(
                        'audience', 'oauth-client', 'client-secret'
                    )
                    self.assertEqual((token, reused), ('original-token', True))
            self.assertTrue(swapped)
            self.assertEqual(
                json.loads((attacker / 'credentials.json').read_text())[
                    'audience'
                ]['refresh_token'],
                'attacker-token',
            )

    @parameterized.named_parameters(('read', False), ('write', True))
    def test_iap_credential_cache_rejects_foreign_owner(
        self, write: bool
    ) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX ownership checks are required')
        with tempfile.TemporaryDirectory() as home:
            directory = Path(home) / '.config' / 'kfp'
            directory.mkdir(parents=True)
            directory.chmod(0o755)
            cache = directory / 'credentials.json'
            cache.write_text('{}')
            cache.chmod(0o644)
            real_fstat = os.fstat

            def foreign_file(fd: int) -> os.stat_result | SimpleNamespace:
                info = real_fstat(fd)
                if stat.S_ISREG(info.st_mode):
                    return SimpleNamespace(
                        st_mode=info.st_mode, st_uid=info.st_uid + 1
                    )
                return info

            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(auth.os, 'fstat', side_effect=foreign_file),
                patch.object(auth.os, 'fchmod', wraps=os.fchmod) as chmod,
                patch.object(auth.json, 'load') as read_cache,
            ):
                with self.assertRaisesRegex(PermissionError, 'not owned'):
                    if write:
                        auth._write_local_credentials(
                            {'audience': {'refresh_token': 'new'}}
                        )
                    else:
                        auth._read_local_credentials()
            self.assertEqual(cache.read_text(), '{}')
            self.assertEqual(stat.S_IMODE(cache.stat().st_mode), 0o644)
            chmod.assert_not_called()
            read_cache.assert_not_called()

    def test_iap_credential_cache_rejects_foreign_directory_owner(self) -> None:
        if os.name != 'posix':
            self.skipTest('POSIX ownership checks are required')
        with tempfile.TemporaryDirectory() as home:
            directory = Path(home) / '.config' / 'kfp'
            directory.mkdir(parents=True)
            directory.chmod(0o755)
            cache = directory / 'credentials.json'
            cache.write_text('{}')
            with (
                patch.object(auth, 'LOCAL_KFP_CREDENTIAL', str(cache)),
                patch.object(auth.os, 'geteuid', return_value=os.geteuid() + 1),
                patch.object(auth.os, 'fchmod', wraps=os.fchmod) as chmod,
                patch.object(auth.json, 'load') as read_cache,
            ):
                with self.assertRaisesRegex(PermissionError, 'not owned'):
                    auth._read_local_credentials()
            chmod.assert_not_called()
            read_cache.assert_not_called()
            self.assertEqual(stat.S_IMODE(directory.stat().st_mode), 0o755)
            self.assertEqual(cache.read_text(), '{}')

    @patch('kfp.client.auth.google.auth.default')
    def test_user_credentials_skip_service_account_auth(self, mock_default):
        credentials = MagicMock(spec=google.oauth2.credentials.Credentials)
        mock_default.return_value = (credentials, 'project')

        self.assertIsNone(auth.get_service_account_credentials('audience'))
        credentials.refresh.assert_not_called()

    @parameterized.named_parameters(
        ('compute_engine', True), ('service_account', False)
    )
    @patch('kfp.client.auth.google.auth.iam.Signer')
    @patch('kfp.client.auth.google.auth.default')
    def test_service_account_credentials_use_modern_signer(
        self, compute_engine, mock_default, mock_iam_signer
    ):
        credential_type = (
            google.auth.compute_engine.credentials.Credentials
            if compute_engine
            else google.oauth2.service_account.Credentials
        )
        credentials = MagicMock(spec=credential_type)
        credentials.service_account_email = None

        def refresh(request):
            credentials.service_account_email = (
                'test@example.iam.gserviceaccount.com'
            )

        credentials.refresh.side_effect = refresh
        mock_default.return_value = (credentials, 'project')
        result = auth.get_service_account_credentials('audience')

        mock_default.assert_called_once_with(scopes=[auth.IAM_SCOPE])
        credentials.refresh.assert_called_once()
        self.assertEqual(
            result.service_account_email, 'test@example.iam.gserviceaccount.com'
        )
        self.assertEqual(
            result._additional_claims, {'target_audience': 'audience'}
        )
        if compute_engine:
            mock_iam_signer.assert_called_once_with(
                ANY, credentials, 'test@example.iam.gserviceaccount.com'
            )
            self.assertIs(result.signer, mock_iam_signer.return_value)
        else:
            mock_iam_signer.assert_not_called()
            self.assertIs(result.signer, credentials.signer)

    def test_is_ipython_return_false(self):
        mock = MagicMock()
        with patch.dict('sys.modules', IPython=mock):
            mock.get_ipython.return_value = None
            self.assertFalse(auth.is_ipython())

    def test_is_ipython_return_true(self):
        mock = MagicMock()
        with patch.dict('sys.modules', IPython=mock):
            mock.get_ipython.return_value = 'Something'
            self.assertTrue(auth.is_ipython())

    def test_is_ipython_should_raise_error(self):
        mock = MagicMock()
        with patch.dict('sys.modules', mock):
            mock.side_effect = ImportError
            self.assertFalse(auth.is_ipython())

    @patch(
        'builtins.input',
        lambda *args: (
            'https://oauth2.example.com/auth?code=4/P7q7W91a-oMsCeLvIaQm6bTrgtp7'
        ),
    )
    @patch('kfp.client.auth.is_ipython', lambda *args: True)
    @patch.dict(os.environ, dict(), clear=True)
    def test_get_auth_code_from_ipython(self):
        token, redirect_uri = auth.get_auth_code('sample-client-id')
        self.assertEqual(token, '4/P7q7W91a-oMsCeLvIaQm6bTrgtp7')
        self.assertEqual(redirect_uri, 'http://localhost:9901')

    @patch(
        'builtins.input',
        lambda *args: (
            'https://oauth2.example.com/auth?code=4/P7q7W91a-oMsCeLvIaQm6bTrgtp7'
        ),
    )
    @patch('kfp.client.auth.is_ipython', lambda *args: False)
    @patch.dict(os.environ, {'SSH_CONNECTION': 'ENABLED'}, clear=True)
    def test_get_auth_code_from_remote_connection(self):
        token, redirect_uri = auth.get_auth_code('sample-client-id')
        self.assertEqual(token, '4/P7q7W91a-oMsCeLvIaQm6bTrgtp7')
        self.assertEqual(redirect_uri, 'http://localhost:9901')

    @patch(
        'builtins.input',
        lambda *args: (
            'https://oauth2.example.com/auth?code=4/P7q7W91a-oMsCeLvIaQm6bTrgtp7'
        ),
    )
    @patch('kfp.client.auth.is_ipython', lambda *args: False)
    @patch.dict(os.environ, {'SSH_CLIENT': 'ENABLED'}, clear=True)
    def test_get_auth_code_from_remote_client(self):
        token, redirect_uri = auth.get_auth_code('sample-client-id')
        self.assertEqual(token, '4/P7q7W91a-oMsCeLvIaQm6bTrgtp7')
        self.assertEqual(redirect_uri, 'http://localhost:9901')

    @patch('builtins.input', lambda *args: 'https://oauth2.example.com/auth')
    @patch('kfp.client.auth.is_ipython', lambda *args: False)
    @patch.dict(os.environ, {'SSH_CLIENT': 'ENABLED'}, clear=True)
    def test_get_auth_code_from_remote_client_missing_code(self):
        self.assertRaises(KeyError, auth.get_auth_code, 'sample-client-id')

    @patch(
        'kfp.client.auth.get_auth_response_local',
        lambda *args: (
            'https://oauth2.example.com/auth?code=4/P7q7W91a-oMsCeLvIaQm6bTrgtp7'
        ),
    )
    @patch('kfp.client.auth.is_ipython', lambda *args: False)
    @patch.dict(os.environ, dict(), clear=True)
    def test_get_auth_code_from_local(self):
        token, redirect_uri = auth.get_auth_code('sample-client-id')
        self.assertEqual(token, '4/P7q7W91a-oMsCeLvIaQm6bTrgtp7')
        self.assertEqual(redirect_uri, 'http://localhost:9901')

    @patch('kfp.client.auth.get_auth_response_local', lambda *args: None)
    @patch('kfp.client.auth.is_ipython', lambda *args: False)
    @patch.dict(os.environ, dict(), clear=True)
    def test_get_auth_code_from_local_empty_response(self):
        self.assertRaises(ValueError, auth.get_auth_code, 'sample-client-id')

    @patch(
        'kfp.client.auth.get_auth_response_local',
        lambda *args: 'this-is-an-invalid-response',
    )
    @patch('kfp.client.auth.is_ipython', lambda *args: False)
    @patch.dict(os.environ, dict(), clear=True)
    def test_get_auth_code_from_local_invalid_response(self):
        self.assertRaises(KeyError, auth.get_auth_code, 'sample-client-id')
