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
"""Compare pod-served entry assets across two UI versions."""

import argparse
import sys
from html.parser import HTMLParser
from http.client import HTTPException
from urllib.parse import urljoin, urlsplit
from urllib.request import urlopen


class EntryAssets(HTMLParser):
    def __init__(self) -> None:
        super().__init__()
        self.assets: set[str] = set()

    def handle_starttag(
        self, tag: str, attrs: list[tuple[str, str | None]]
    ) -> None:
        attributes = dict(attrs)
        if tag == 'script':
            src = attributes.get('src')
            # Kubeflow's central dashboard serves this injected script.
            if src and src != '/dashboard_lib.bundle.js':
                self.assets.add(src)
        elif tag == 'link':
            href = attributes.get('href')
            rel = (attributes.get('rel') or '').split()
            if href and {'stylesheet', 'modulepreload'}.intersection(rel):
                self.assets.add(href)


def read_asset(url: str) -> bytes:
    with urlopen(url, timeout=15) as response:
        if response.headers.get_content_type() == 'text/html':
            raise ValueError(f'{url} returned HTML for an asset')
        return response.read()


def check(source: str, peer: str) -> bool:
    parser = EntryAssets()
    try:
        with urlopen(source, timeout=15) as response:
            parser.feed(response.read().decode('utf-8'))
        parser.close()
    except (HTTPException, OSError, ValueError) as error:
        raise ValueError(f'{source}: {error}') from error
    if not parser.assets:
        raise ValueError(f'{source} contains no entry assets')
    ok = True
    for asset in sorted(parser.assets):
        original = urljoin(source, asset)
        if urlsplit(original).netloc != urlsplit(source).netloc:
            raise ValueError(f'Expected a locally served entry asset: {asset}')
        if urlsplit(asset).netloc:
            location = urlsplit(original)
            target = urlsplit(peer)
            candidate = location._replace(
                scheme=target.scheme, netloc=target.netloc
            ).geturl()
        else:
            candidate = urljoin(peer, asset)
        try:
            expected = read_asset(original)
            if read_asset(candidate) != expected:
                raise ValueError('content differs')
        except (HTTPException, OSError, ValueError) as error:
            print(f'{original} <-> {candidate}: {error}', file=sys.stderr)
            ok = False
    return ok


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        'old_ui', help='URL of the old UI, including its trailing slash'
    )
    parser.add_argument(
        'new_ui', help='URL of the new UI, including its trailing slash'
    )
    args = parser.parse_args()
    try:
        forward = check(args.old_ui, args.new_ui)
        reverse = check(args.new_ui, args.old_ui)
    except (HTTPException, OSError, ValueError) as error:
        sys.exit(str(error))
    sys.exit(0 if forward and reverse else 1)
