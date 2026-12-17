"""Merge published changelog entries without reformatting development notes."""

import re
from collections import Counter
from collections.abc import Iterator

from .github_api import REPO


def _sections(lines: list[str]) -> Iterator[tuple[str, int, int]]:
    """Find level-two headings outside code samples."""
    from markdown_it import MarkdownIt

    headings = [
        token.map[0]
        for token in MarkdownIt('commonmark').parse(''.join(lines))
        if token.type == 'heading_open'
        and token.tag == 'h2'
        and token.level == 0
    ]
    for start, end in zip(headings, headings[1:] + [len(lines)]):
        yield lines[start].strip(), start, end


def _notes(lines: list[str]) -> Iterator[tuple[tuple[str, ...], int, int]]:
    """Identify whole paragraphs and list items by heading path and source
    text."""
    from markdown_it import MarkdownIt

    scope: dict[int, str] = {}
    for token in MarkdownIt('commonmark').parse(''.join(lines)):
        if token.type == 'heading_open' and token.level == 0:
            depth = int(token.tag[1:])
            scope = {
                level: title for level, title in scope.items() if level < depth
            }
            scope[depth] = lines[token.map[0]].strip()
        elif (token.type, token.level) in (
            ('paragraph_open', 0),
            ('list_item_open', 1),
        ):
            start, end = token.map
            key = (*scope.values(), ''.join(lines[start:end]).rstrip())
            yield key, start, end


def _remaining_notes(lines: list[str], published: list[str]) -> list[str]:
    """Keep new or edited notes, including changes within a shared list."""
    from markdown_it import MarkdownIt

    shipped = Counter(key for key, _, _ in _notes(published))
    remaining = lines.copy()
    for key, start, end in _notes(lines):
        if not shipped[key]:
            continue
        shipped[key] -= 1
        while end < len(lines) and not lines[end].strip():
            end += 1
        remaining[start:end] = [''] * (end - start)

    # Remove only headings emptied by the sync. Process children before parents.
    headings = [
        token
        for token in MarkdownIt('commonmark').parse(''.join(lines))
        if token.type == 'heading_open' and token.level == 0
    ]
    for heading in reversed(headings):
        start, end = heading.map
        stop = next(
            (
                h.map[0]
                for h in headings
                if h.map[0] > start and h.tag <= heading.tag
            ),
            len(lines),
        )
        body = remaining[end:stop]
        if '' in body and not ''.join(body).strip():
            remaining[start:stop] = [''] * (stop - start)
    return remaining


def _pin_links(entry: str, version: str) -> str:
    """Resolve repository links against the release, leaving code untouched."""
    from markdown_it import MarkdownIt

    base = f'https://github.com/{REPO}/blob/{version}/'
    lines = entry.splitlines(keepends=True)
    # Match code spans before links. Only prefix relative destinations, keeping
    # the original fragments, optional titles and surrounding Markdown intact.
    pattern = re.compile(
        r'(?P<ticks>`+).*?(?P=ticks)|'
        r'(?P<link>\]\(\s*<?|^ {0,3}\[[^\]\n]+\]:[ \t]*<?)'
        r'(?![a-zA-Z][\w+.-]*:|[/#?<>\s)]|\.\./)(?:\./)?',
        re.MULTILINE | re.DOTALL,
    )

    def pin(match: re.Match[str]) -> str:
        return match['link'] + base if match['link'] else match[0]

    env = {}
    tokens = MarkdownIt('commonmark').parse(entry, env)
    spans = [token.map for token in tokens if token.type == 'inline']
    spans.extend(ref['map'] for ref in env.get('references', {}).values())
    for start, end in sorted(spans, reverse=True):
        lines[start:end] = [pattern.sub(pin, ''.join(lines[start:end]))]
    return ''.join(lines)


def sync_entry(text: str, tagged: str, version: str) -> str:
    """Import one tagged release and retain later development edits."""
    lines = text.splitlines(keepends=True)
    release = tagged.splitlines(keepends=True)
    heading = re.compile(rf'^## {re.escape(version)}(?:\s|$)')
    unreleased = None
    insert = len(lines)
    for title, start, end in _sections(lines):
        if heading.match(title):
            return text
        if title == '## Unreleased':
            unreleased = start + 1
            insert = end
        elif insert == len(lines):
            insert = start

    for title, start, end in _sections(release):
        if heading.match(title):
            break
    else:
        raise ValueError(f'Missing CHANGELOG.md section for {version} in tag')

    entry = _pin_links(''.join(release[start:end]).rstrip(), version)
    before = lines[:insert]
    if unreleased is not None:
        before[unreleased:] = _remaining_notes(
            lines[unreleased:insert], release[start + 1 : end]
        )
    prefix = ''.join(before)
    suffix = ''.join(lines[insert:])
    if prefix and not prefix.endswith('\n\n'):
        prefix += '\n' if prefix.endswith('\n') else '\n\n'
    return prefix + entry + ('\n\n' + suffix if suffix else '\n')
