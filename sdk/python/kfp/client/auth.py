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

import errno
import json
import logging
import os
import secrets
import stat
import wsgiref.simple_server
import wsgiref.util
from contextlib import contextmanager
from typing import (
    Any,
    Callable,
    Dict,
    Generator,
    Iterable,
    Optional,
    Tuple,
    Union,
)
from urllib.parse import parse_qs, urlparse
from webbrowser import open_new_tab

import google.auth
import google.auth.compute_engine.credentials
import google.auth.iam
import google.oauth2.credentials
import google.oauth2.service_account
import requests
from google.auth.transport.requests import Request

IAM_SCOPE = 'https://www.googleapis.com/auth/iam'
OAUTH_TOKEN_URI = 'https://www.googleapis.com/oauth2/v4/token'
LOCAL_KFP_CREDENTIAL = os.path.expanduser('~/.config/kfp/credentials.json')


def _unsafe_cache(reason: str) -> PermissionError:
    return PermissionError(
        f'KFP credential cache {reason}. Move or remove the unsafe cache '
        'and authenticate again using a cache you own.'
    )


def _lstat_if_reachable(path: str) -> Optional[os.stat_result]:
    """Return None if this user cannot have a cache at the path.

    A container may run without a usable home directory.
    """
    try:
        return os.lstat(path)
    except (FileNotFoundError, NotADirectoryError, PermissionError):
        return None


@contextmanager
def _secure_credentials_directory(
    create: bool,
) -> Generator[Optional[Union[int, str]], None, None]:
    directory = os.path.dirname(LOCAL_KFP_CREDENTIAL)
    if create:
        os.makedirs(directory, mode=0o700, exist_ok=True)
    else:
        # Absence alone permits service-account fallback. An entry found
        # here still goes through all handle checks before any cache I/O.
        parent = _lstat_if_reachable(directory)
        if parent is not None and (
            not stat.S_ISDIR(parent.st_mode)
            or getattr(parent, 'st_file_attributes', 0)
            & stat.FILE_ATTRIBUTE_REPARSE_POINT
        ):
            raise _unsafe_cache('directory is a link or not a directory')
        if parent is None or _lstat_if_reachable(LOCAL_KFP_CREDENTIAL) is None:
            yield None
            return

    if os.name == 'posix':
        try:
            fd = os.open(
                directory, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW
            )
        except OSError as exc:
            if exc.errno in (errno.ENOTDIR, errno.ELOOP):
                raise _unsafe_cache(
                    'directory is a symbolic link or not a directory'
                ) from exc
            raise
        try:
            info = os.fstat(fd)
            if info.st_uid != os.geteuid():
                raise _unsafe_cache('directory is not owned by this user')
            # The directory also stores context and registry settings. Preserve
            # existing traversal permissions but remove untrusted writers. Older
            # SDKs created this directory with group write under umask 002.
            untrusted = stat.S_IWGRP | stat.S_IWOTH
            if info.st_mode & untrusted:
                try:
                    os.fchmod(fd, stat.S_IMODE(info.st_mode) & ~untrusted)
                except OSError as exc:
                    raise _unsafe_cache(
                        'directory is writable by other users'
                    ) from exc
            yield fd
        finally:
            os.close(fd)
    else:
        with _windows_cache_directory(directory) as verified:
            yield verified


def _windows_user_sid() -> Any:
    import win32api
    import win32con
    import win32security as security

    token = security.OpenProcessToken(
        win32api.GetCurrentProcess(), win32con.TOKEN_QUERY
    )
    try:
        return security.GetTokenInformation(token, security.TokenUser)[0]
    finally:
        token.Close()


def _verify_windows_cache(handle: int, *, directory: bool) -> None:
    """Check the opened object, including its owner and effective allow
    entries."""
    import win32con
    import win32file
    import win32security as security

    attributes = win32file.GetFileInformationByHandle(handle)[0]
    if attributes & stat.FILE_ATTRIBUTE_REPARSE_POINT:
        raise _unsafe_cache('must not be a symbolic link')
    user = _windows_user_sid()
    descriptor = security.GetSecurityInfo(
        handle,
        security.SE_FILE_OBJECT,
        security.OWNER_SECURITY_INFORMATION
        | security.DACL_SECURITY_INFORMATION,
    )
    if descriptor.GetSecurityDescriptorOwner() != user:
        raise _unsafe_cache('is not owned by this user')
    acl = descriptor.GetSecurityDescriptorDacl()
    if acl is None:
        raise _unsafe_cache('has unrestricted access')
    trusted = (
        user,
        *(
            security.ConvertStringSidToSid(sid)
            for sid in (
                'S-1-3-4',  # OWNER RIGHTS
                'S-1-5-18',  # SYSTEM
                'S-1-5-32-544',  # Administrators
            )
        ),
    )
    read_and_traverse = (
        0x1200A9 | win32con.GENERIC_READ | win32con.GENERIC_EXECUTE
    )
    for index in range(acl.GetAceCount()):
        header, mask, *rest = acl.GetAce(index)
        kind, flags = header
        if flags & 0x08 or kind == security.ACCESS_DENIED_ACE_TYPE:
            continue  # INHERIT_ONLY or a denial, neither grants access here.
        if kind == security.ACCESS_ALLOWED_ACE_TYPE:
            if rest[-1] in trusted:
                continue
            # The directory can contain unrelated shared settings. Permit
            # listing/traversal but never modifications by other principals.
            if directory and not mask & ~read_and_traverse:
                continue

        raise _unsafe_cache('grants access to another principal')


@contextmanager
def _windows_cache_directory(directory: str) -> Generator[str, None, None]:
    import _winapi

    # Do not share delete access while using paths under this directory.
    handle = _winapi.CreateFile(
        directory,
        _winapi.GENERIC_READ,
        3,
        0,
        _winapi.OPEN_EXISTING,
        0x02200000,  # FILE_FLAG_BACKUP_SEMANTICS | FILE_FLAG_OPEN_REPARSE_POINT
        0,
    )
    try:
        _verify_windows_cache(handle, directory=True)
        yield directory
    finally:
        _winapi.CloseHandle(handle)


def _create_windows_cache(path: str) -> int:
    """Create a private file before any credentials are written.

    Windows ignores the read permissions in mode 0600. Give only the
    owner full access and protect the DACL from inherited directory
    permissions.
    """
    import msvcrt

    import pywintypes
    import win32con
    import win32file
    import win32security

    # An elevated process may default to the Administrators group as owner.
    owner = win32security.ConvertSidToStringSid(_windows_user_sid())
    attributes = pywintypes.SECURITY_ATTRIBUTES()
    attributes.SECURITY_DESCRIPTOR = (
        win32security.ConvertStringSecurityDescriptorToSecurityDescriptor(
            f'O:{owner}D:P(A;;FA;;;OW)', 1
        )
    )
    handle = win32file.CreateFile(
        path,
        win32con.GENERIC_WRITE,
        0,
        attributes,
        win32con.CREATE_NEW,
        win32con.FILE_ATTRIBUTE_NORMAL,
        None,
    )
    fd = msvcrt.open_osfhandle(int(handle), os.O_WRONLY)
    handle.Detach()
    return fd


def _open_windows_cache(path: str) -> int:
    # O_NOFOLLOW is unavailable on Windows. Open the reparse point itself
    # so replacing the file with a link cannot redirect the read.
    import _winapi
    import msvcrt

    handle = _winapi.CreateFile(
        path,
        _winapi.GENERIC_READ,
        1 | 2 | 4,  # FILE_SHARE_READ | FILE_SHARE_WRITE | FILE_SHARE_DELETE
        0,
        _winapi.OPEN_EXISTING,
        0x00200000,  # FILE_FLAG_OPEN_REPARSE_POINT
        0,
    )
    try:
        return msvcrt.open_osfhandle(handle, os.O_RDONLY)
    except OSError:
        _winapi.CloseHandle(handle)
        raise


@contextmanager
def _open_existing_cache(
    directory: Union[int, str],
) -> Generator[Optional[int], None, None]:
    if os.path.islink(LOCAL_KFP_CREDENTIAL):
        raise _unsafe_cache('must not be a symbolic link')
    try:
        if isinstance(directory, int):
            fd = os.open(
                os.path.basename(LOCAL_KFP_CREDENTIAL),
                os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                dir_fd=directory,
            )
        else:
            fd = _open_windows_cache(LOCAL_KFP_CREDENTIAL)
    except FileNotFoundError:
        yield None
        return
    except OSError as exc:
        if exc.errno == errno.ELOOP:
            raise _unsafe_cache('must not be a symbolic link') from exc
        raise
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode):
            raise _unsafe_cache('is not a regular file')
        if isinstance(directory, int):
            if info.st_uid != os.geteuid():
                raise _unsafe_cache('is not owned by this user')
            if stat.S_IMODE(info.st_mode) != 0o600:
                os.fchmod(fd, 0o600)
        elif (
            os.lstat(LOCAL_KFP_CREDENTIAL).st_file_attributes
            & stat.FILE_ATTRIBUTE_REPARSE_POINT
        ):
            raise _unsafe_cache('must not be a symbolic link')
        else:
            import msvcrt

            _verify_windows_cache(msvcrt.get_osfhandle(fd), directory=False)
        yield fd
    finally:
        os.close(fd)


def _read_local_credentials() -> Dict[str, Any]:
    with _secure_credentials_directory(create=False) as directory:
        if directory is None:
            return {}
        with _open_existing_cache(directory) as fd:
            if fd is None:
                return {}
            with os.fdopen(fd, 'r', closefd=False) as file:
                return json.load(file)


def _write_local_credentials(credentials: Dict[str, Any]) -> None:
    payload = json.dumps(credentials)
    with _secure_credentials_directory(create=True) as directory:
        assert directory is not None
        # Validate existing entries before replacement, then close the old
        # handle so Windows can rename over it.
        with _open_existing_cache(directory):
            pass
        dir_fd = directory if isinstance(directory, int) else None
        target = (
            os.path.basename(LOCAL_KFP_CREDENTIAL)
            if dir_fd is not None
            else LOCAL_KFP_CREDENTIAL
        )
        temporary = f'{target}.{secrets.token_hex(16)}.tmp'
        if dir_fd is None:
            fd = _create_windows_cache(temporary)
        else:
            fd = os.open(
                temporary,
                os.O_CREAT | os.O_EXCL | os.O_WRONLY,
                0o600,
                dir_fd=dir_fd,
            )
        try:
            with os.fdopen(fd, 'w') as file:
                if dir_fd is not None:
                    # A restrictive umask can strip the owner's access.
                    os.fchmod(file.fileno(), 0o600)
                file.write(payload)
            os.replace(temporary, target, src_dir_fd=dir_fd, dst_dir_fd=dir_fd)
        except BaseException:
            os.unlink(temporary, dir_fd=dir_fd)
            raise


def get_gcp_access_token() -> Optional[str]:
    """Gets GCP access token for the current Application Default Credentials.

    Returns:
        GCP access token or None, if it is not set. For more information, see
    https://cloud.google.com/sdk/gcloud/reference/auth/application-default/print-access-token.
    """
    token = None
    try:
        creds, _ = google.auth.default(
            scopes=['https://www.googleapis.com/auth/cloud-platform']
        )
        if not creds.valid:
            auth_req = Request()
            creds.refresh(auth_req)
        if creds.valid:
            token = creds.token
    except Exception as e:
        logging.warning('Failed to get GCP access token: %s', e)
    return token


def get_auth_token(
    client_id: str, other_client_id: str, other_client_secret: str
) -> Tuple[Optional[str], bool]:
    """Gets auth token from default service account or user account.

    Returns:
        Tuple of (ID token or None, if not found, and a boolean
        indicating whether a refresh token has been saved locally)
    """
    is_refresh_token = True
    credentials = _read_local_credentials()
    if client_id in credentials:
        saved_refresh_token = credentials[client_id].get('refresh_token')
        saved_other_client_id = credentials[client_id].get('other_client_id')
        saved_other_client_secret = credentials[client_id].get(
            'other_client_secret'
        )
        if None not in {
            saved_refresh_token,
            saved_other_client_id,
            saved_other_client_secret,
        }:
            return id_token_from_refresh_token(
                saved_other_client_id,
                saved_other_client_secret,
                saved_refresh_token,
                client_id,
            ), is_refresh_token
    if other_client_id is None or other_client_secret is None:
        # fetch IAP auth token: service accounts
        token = get_auth_token_from_sa(client_id)
        is_refresh_token = False
    else:
        # fetch IAP auth token: user account
        # Obtain the ID token for provided Client ID with user accounts.
        # Flow: get authorization code -> exchange for refresh token -> obtain
        # and return ID token
        refresh_token, is_refresh_token = get_refresh_token_from_client_id(
            other_client_id, other_client_secret
        )
        credentials = _read_local_credentials()
        credentials[client_id] = {
            'other_client_id': other_client_id,
            'other_client_secret': other_client_secret,
        }

        if is_refresh_token:
            credentials[client_id]['refresh_token'] = refresh_token
        else:
            credentials[client_id]['access_token'] = refresh_token
        # TODO: handle the case when the refresh_token expires, which only
        # happens if the refresh_token is not used once for six months.
        _write_local_credentials(credentials)
        token = id_token_from_refresh_token(
            other_client_id, other_client_secret, refresh_token, client_id
        )
    return token, is_refresh_token


def get_auth_token_from_sa(client_id: str) -> Optional[str]:
    """Gets auth token from default service account.

    Returns:
        Authorization token or None, if not found.
    """
    service_account_credentials = get_service_account_credentials(client_id)
    if service_account_credentials:
        return get_google_open_id_connect_token(service_account_credentials)
    return None


def get_service_account_credentials(
    client_id: str,
) -> Optional[google.oauth2.service_account.Credentials]:
    """Figure out what environment we're running in and get some preliminary
    information about the service account.

    Args:
        client_id: OAuth client ID.

    Returns:
        OAuth2 credentials or None.
    """
    bootstrap_credentials, _ = google.auth.default(scopes=[IAM_SCOPE])
    if isinstance(bootstrap_credentials, google.oauth2.credentials.Credentials):
        logging.info('Found OAuth2 credentials and skip SA auth.')
        return None
    # For service account's using the Compute Engine metadata service,
    # service_account_email isn't available until refresh is called.
    bootstrap_credentials.refresh(Request())
    signer_email = bootstrap_credentials.service_account_email
    if isinstance(
        bootstrap_credentials,
        google.auth.compute_engine.credentials.Credentials,
    ):
        # Since the Compute Engine metadata service doesn't expose the service
        # account key, we use the IAM signBlob API to sign instead.
        # In order for this to work:
        #
        # 1. Your VM needs the https://www.googleapis.com/auth/iam scope.
        #    You can specify this specific scope when creating a VM
        #    through the API or gcloud. When using Cloud Console,
        #    you'll need to specify the "full access to all Cloud APIs"
        #    scope. A VM's scopes can only be specified at creation time.
        #
        # 2. The VM's default service account needs the "Service Account Actor"
        #    role. This can be found under the "Project" category in Cloud
        #    Console, or roles/iam.serviceAccountActor in gcloud.
        signer = google.auth.iam.Signer(
            Request(), bootstrap_credentials, signer_email
        )
    else:
        # A Signer object can sign a JWT using the service account's key.
        signer = bootstrap_credentials.signer
    # Construct OAuth 2.0 service account credentials using the signer
    # and email acquired from the bootstrap credentials.
    return google.oauth2.service_account.Credentials(
        signer,
        signer_email,
        token_uri=OAUTH_TOKEN_URI,
        additional_claims={'target_audience': client_id},
    )


def get_google_open_id_connect_token(
    service_account_credentials: google.oauth2.service_account.Credentials,
) -> str:
    """Gets an OpenID Connect token issued by Google for the service account.

    This function:
      1. Generates a JWT signed with the service account's private key
         containing a special "target_audience" claim.
      2. Sends it to the OAUTH_TOKEN_URI endpoint. Because the JWT in #1
         has a target_audience claim, that endpoint will respond with
         an OpenID Connect token for the service account -- in other words,
         a JWT signed by *Google*. The aud claim in this JWT will be
         set to the value from the target_audience claim in #1.
    For more information, see
    https://developers.google.com/identity/protocols/OAuth2ServiceAccount
    The HTTP/REST example on that page describes the JWT structure and
    demonstrates how to call the token endpoint. (The example on that page
    shows how to get an OAuth2 access token; this code is using a
    modified version of it to get an OpenID Connect token).

    Returns:
        OAuth ID token.
    """
    service_account_jwt = (
        service_account_credentials._make_authorization_grant_assertion()
    )
    request = google.auth.transport.requests.Request()
    body = {
        'assertion': service_account_jwt,
        'grant_type': google.oauth2._client._JWT_GRANT_TYPE,
    }
    token_response = google.oauth2._client._token_endpoint_request(
        request, OAUTH_TOKEN_URI, body
    )
    return token_response['id_token']


def get_refresh_token_from_client_id(
    client_id: str, client_secret: str
) -> Tuple[str, bool]:
    """Obtains the ID token for provided Client ID with user accounts.
    Flow: get authorization code -> exchange for refresh token -> obtain and
    return ID token.

    Args:
        client_id: OAuth client ID.
        client_secret: OAuth client secret.
            See https://console.cloud.google.com/apis/credentials.

    Returns:
        Tuple of (OAuth short-lived access token or long-lived refresh token,
        and a boolean indicating whether the returned token is refresh_token)
    """
    auth_code, redirect_uri = get_auth_code(client_id)
    token, is_refresh_token = get_refresh_token_from_code(
        auth_code, client_id, client_secret, redirect_uri
    )
    return token, is_refresh_token


def get_auth_code(client_id: str) -> Tuple[str, str]:
    """Retrieves authorization token using Loopback flow.

    Args:
        client_id: OAuth client ID. To retrieve it, visit
          https://console.cloud.google.com/apis/credentials.

    Returns:
        A tuple of (authorization token, redirect_uri parameter).

    Raises:
        ValueError: If the provided authorization_response is empty.
    """
    host = 'localhost'
    port = 9901
    redirect_uri = f'http://{host}:{port}'
    auth_url = (
        'https://accounts.google.com/o/oauth2/v2/auth?'
        f'client_id={client_id}&response_type=code&'
        'scope=openid%20email&access_type=offline&'
        f'redirect_uri={redirect_uri}'
    )
    authorization_response = None
    if (
        ('SSH_CONNECTION' in os.environ)
        or ('SSH_CLIENT' in os.environ)
        or is_ipython()
    ):
        try:
            print(
                (
                    'SSH connection or IPython shell detected. Please follow the'
                    ' instructions below. Otherwise, press CTRL+C if you are not'
                    ' connected via SSH and not using IPython (e.g. Jupyter'
                    ' Notebook).'
                )
            )
            authorization_response = get_auth_response_ssh(host, port, auth_url)
        except KeyboardInterrupt:
            authorization_response = None
            logging.warning('User pressed CTRL+C. Trying to open browser...')
    if authorization_response is None:
        try:
            print(
                (
                    'Using a local web-server. Please follow the instructions '
                    'below. Otherwise, press CTRL+C to cancel and manually '
                    'copy-paste the response URL.'
                )
            )
            authorization_response = get_auth_response_local(
                host, port, auth_url
            )
        except KeyboardInterrupt:
            logging.warning('User pressed CTRL+C. See instructions below.')
            authorization_response = get_auth_response_ssh(host, port, auth_url)
        except OSError as err:
            logging.warning(
                (
                    '%s.\n Error occurred while creating a local web-server. '
                    'Possibly http://%s:%i is allocated to '
                    'another process. Falling back to manual mode. '
                    'See instructions below.'
                ),
                err,
                host,
                port,
            )
            authorization_response = get_auth_response_ssh(host, port, auth_url)
    if authorization_response is None:
        raise ValueError(
            'Authorization response URL is empty. This may be caused by '
            f'corrupted or expired credentials in {LOCAL_KFP_CREDENTIAL}'
            '. Try renaming or moving them to another directory before '
            'running again.'
        )
    token = fetch_auth_token_from_response(authorization_response)
    return token, redirect_uri


def get_auth_response_ssh(host: str, port: int, auth_url: str) -> str:
    """Fetches OAuth authorization response URL for remote SSH connection.

    Args:
        host: Hostname in redirect_uri.
        port: Port in redirect_uri.
        auth_url: OAuth request URL.

    Returns:
        A URL containing authorization code.
    """
    print(auth_url)
    return input(
        'Carefully follow these steps: (1) open the URL above in your'
        ' browser, (2) authenticate and copy a url of the response page'
        f' that starts with http://{host}:{port}..., and (3) paste it'
        ' below:\n'
    )


def get_auth_response_local(
    host: str, port: int, auth_url: str
) -> Optional[str]:
    """Fetches OAuth authorization response URL using a local web-server.

    Args:
        host: Hostname of the server.
        port: Port of the server.
        auth_url: OAuth request URL.

    Returns:
        A URL containing authorization code.
    """
    with get_local_server_app(host, port) as (local_server, wsgi_app):
        open_new_tab(auth_url)
        print(f'Please visit this URL to authorize Kubeflow SDK: {auth_url}')
        print(
            (
                f'Make sure that http://{host}:{port} is added to Authorized'
                ' redirect URIs for your OAuth 2.0 Client ID. Check it here:'
                ' https://console.cloud.google.com/apis/credentials'
            )
        )
        local_server.handle_request()
        return wsgi_app.last_request_uri


def get_refresh_token_from_code(
    auth_code: str, client_id: str, client_secret: str, redirect_uri: str
) -> Tuple[str, bool]:
    """Returns refresh or access token from authorization code.

    Args:
        auth_code: OAuth authorization code.
        client_id: OAuth client ID.
        client_secret: OAuth client secret.
        redirect_uri: Redirect uri used to obtain auth_code.

    Returns:
        Tuple of (OAuth short-lived access token or long-lived refresh token,
        and a boolean indicating whether the returned token is refresh_token)

    Raises:
        ValueError: If HTTP request returns
            a requests.exceptions.HTTPError.
    """
    payload = {
        'code': auth_code,
        'client_id': client_id,
        'client_secret': client_secret,
        'redirect_uri': redirect_uri,
        'grant_type': 'authorization_code',
    }
    res = requests.post(OAUTH_TOKEN_URI, data=payload)
    try:
        res.raise_for_status()
    except requests.exceptions.HTTPError as err:
        raise ValueError(
            (
                'Some HTTPErrors are caused by expired credentials in '
                f'{LOCAL_KFP_CREDENTIAL} Try renaming or moving '
                'them to another directory before running again.'
            )
        ) from err
    parsed_res = json.loads(res.text)
    token = parsed_res.get('refresh_token')
    is_refresh_token = True
    if token is None:
        token = parsed_res.get('access_token')
        is_refresh_token = False
    return str(token), is_refresh_token


def id_token_from_refresh_token(
    client_id: str, client_secret: str, refresh_token: str, audience: str
) -> str:
    """Returns ID token from refresh token.

    Args:
        client_id: OAuth client ID.
        client_secret: OAuth client secret.
        refresh_token: OAuth refresh token.
        audience: OAuth audience.

    Returns:
        OAuth ID token.

    Raises:
        ValueError: If HTTP request returns
            a requests.exceptions.HTTPError.
    """
    payload = {
        'client_id': client_id,
        'client_secret': client_secret,
        'refresh_token': refresh_token,
        'grant_type': 'refresh_token',
        'audience': audience,
    }
    res = requests.post(OAUTH_TOKEN_URI, data=payload)
    try:
        res.raise_for_status()
    except requests.exceptions.HTTPError as err:
        raise ValueError(
            (
                'Some HTTPErrors are caused by expired credentials in '
                f'{LOCAL_KFP_CREDENTIAL}. Try renaming or moving '
                'them to another directory before running again.'
            )
        ) from err
    return str(json.loads(res.text).get('id_token'))


class RedirectWSGIApp:
    """WSGI app to handle the authorization redirect.

    Stores the request URI and displays the given success message.
    """

    def __init__(self, success_message: str) -> None:
        """
        Args:
            success_message: The message to display in the web browser
                the authorization flow is complete.
        """
        self.last_request_uri = None
        self._success_message = success_message

    def __call__(
        self,
        environ: Dict[str, Any],
        start_response: Callable[[str, list], Callable[..., None]],
    ) -> Iterable[bytes]:
        """WSGI Callable. Updates environment dictionary with parameters
        required for WSGI and returns it.

        Args:
            environ: The WSGI environment.
            start_response: The WSGI start_response
                callable.

        Returns:
            The response body.
        """
        wsgiref.util.setup_testing_defaults(environ)
        start_response(
            '200 OK', [('Content-type', 'text/plain; charset=utf-8')]
        )
        self.last_request_uri = wsgiref.util.request_uri(environ)
        return [self._success_message.encode('utf-8')]


@contextmanager
def get_local_server_app(
    host: str, port: int
) -> Generator[
    Tuple[wsgiref.simple_server.WSGIServer, RedirectWSGIApp], None, None
]:
    """Creates a local web-server for given host and port.

    Args:
        host: Hostname of the server.
        port: Port of the server.

    Returns:
        Tuple of (a local server instance, WSGI app that handles
            the authorization redirect).
    """
    success_message = (
        'Kubeflow SDK authentication is completed.'
        ' You may close this window now.'
    )
    wsgi_app = RedirectWSGIApp(success_message)
    wsgiref.simple_server.WSGIServer.allow_reuse_address = False
    local_server = wsgiref.simple_server.make_server(
        host,
        port,
        wsgi_app,
        handler_class=wsgiref.simple_server.WSGIRequestHandler,
    )
    try:
        yield local_server, wsgi_app
    finally:
        local_server.server_close()
        del wsgi_app


def fetch_auth_token_from_response(url: str) -> str:
    """Fetches authorization code for OAuth2.0 Loopback flow.

    Args:
        url: A string containing the response URL.

    Returns:
        An access code.

    Raises:
        KeyError: If no authorization code is found in the provided url.
    """
    parsed_url = urlparse(url)
    parsed_query = parse_qs(parsed_url.query)
    access_code = parsed_query.get('code')
    if access_code is None:
        raise KeyError(
            (
                'Authorization code is missing or empty in the response.'
                ' Please, try again or check '
                'https://www.kubeflow.org/docs/distributions/gke/deploy/oauth-setup'
            )
        )
    if isinstance(access_code, list):
        access_code = str(access_code.pop(0))
    return access_code


def is_ipython() -> bool:
    """Returns whether we are running in notebook."""
    try:
        import IPython

        ipy = IPython.get_ipython()
        if ipy is None:
            return False
    except ImportError:
        return False
    return True
