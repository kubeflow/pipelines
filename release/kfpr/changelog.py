"""Merge published changelog entries without reformatting development notes."""

import re
from collections import Counter
from collections.abc import Hashable, Iterator
from io import StringIO
from typing import TYPE_CHECKING

from .github_api import REPO

if TYPE_CHECKING:
    from markdown_it.rules_inline import StateInline


SDK_TEMPLATE_HEADINGS = (
    '## Features',
    '## Breaking changes',
    '## Deprecations',
    '## Bug fixes and other changes',
)


def _markdown_lines(text: str) -> list[str]:
    """Split at LF, CR or CRLF, preserving the original line endings."""
    return StringIO(text, newline='').readlines()


def _sections(
    lines: list[str], env: dict, level: str
) -> Iterator[tuple[str, int, int]]:
    """Find release headings outside code samples."""
    from markdown_it import MarkdownIt

    headings = [
        token.map[0]
        for token in MarkdownIt('commonmark').parse(''.join(lines), env)
        if token.type == 'heading_open'
        and token.tag == level
        and token.level == 0
    ]
    for start, end in zip(headings, headings[1:] + [len(lines)]):
        yield lines[start].strip(), start, end


def _notes(lines: list[str], env: dict) -> Iterator[tuple[Hashable, int, int]]:
    """Identify whole paragraphs and list items by heading path and source
    text."""
    from markdown_it import MarkdownIt

    scope: dict[int, str] = {}
    # Reference definitions can live anywhere in the original document.
    parser = MarkdownIt('commonmark')
    for token in parser.parse(''.join(lines)):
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
            source = ''.join(lines[start:end]).rstrip()
            source = source.replace('\r\n', '\n').replace('\r', '\n')
            targets = [
                (
                    link.attrGet('href') or link.attrGet('src'),
                    link.attrGet('title'),
                )
                for block in parser.parse(source, dict(env))
                for link in block.children or []
                if link.type in ('link_open', 'image')
            ]
            key = (tuple(scope.values()), source, tuple(targets))
            yield key, start, end


def _remaining_notes(
    lines: list[str],
    published: list[str],
    development_env: dict,
    release_env: dict,
    template: tuple[str, ...],
) -> list[str]:
    """Keep new or edited notes, including changes within a shared list."""
    from markdown_it import MarkdownIt

    shipped = Counter(key for key, _, _ in _notes(published, release_env))
    remaining = lines.copy()
    for key, start, end in _notes(lines, development_env):
        if not shipped[key]:
            continue
        shipped[key] -= 1
        while end < len(lines) and not lines[end].strip():
            end += 1
        remaining[start:end] = [''] * (end - start)

    # Remove only headings emptied by the sync. Process children before parents.
    parser = MarkdownIt('commonmark')
    headings = [
        token
        for token in parser.parse(''.join(lines))
        if token.type == 'heading_open' and token.level == 0
    ]
    for heading in reversed(headings):
        start, end = heading.map
        if lines[start].strip() in template:
            continue
        stop = next(
            (
                h.map[0]
                for h in headings
                if h.map[0] > start and h.tag <= heading.tag
            ),
            len(lines),
        )
        body = remaining[end:stop]
        # Definitions render no content. _shared_definitions restores any
        # that surviving notes or history still reference.
        if '' in body and not parser.parse(''.join(body)):
            remaining[start:stop] = [''] * (stop - start)
    return remaining


def _shared_definitions(lines: list[str], kept: list[str], env: dict) -> str:
    """Keep definitions in removed items if another block still uses them."""
    from markdown_it import MarkdownIt

    # Removed lines are empty placeholders, so original token maps still apply.
    removed = {
        key: ref['map'][0]
        for key, ref in env.get('references', {}).items()
        if not kept[ref['map'][0]]
    }
    if not removed:
        return ''

    parser = MarkdownIt(
        'commonmark', {'inline_definitions': True, 'store_labels': True}
    )
    blocks = parser.parse(''.join(lines))
    used = {
        child.meta.get('label')
        for block in blocks
        if block.type == 'inline' and kept[block.map[0]]
        for child in block.children or []
    }
    definitions = []
    for block in blocks:
        if block.type != 'definition':
            continue
        meta = block.meta
        key = meta['id']
        if key in used and removed.get(key) == block.map[0]:
            # Lift out of the list without copying its indentation or markers.
            dest = _destination(meta['url'], meta['title'])
            definitions.append(f'[{meta["label"]}]: {dest}\n')
    return ''.join(definitions)


def _destination(href: str, title: str | None) -> str:
    dest = f'<{href}>'
    if title:
        escaped = title.replace('\\', '\\\\').replace('"', '\\"')
        dest += f' "{escaped}"'
    return dest


def _pin_links(entry: str, tag: str, env: dict, directory: str) -> str:
    """Inline references from the full tag and pin relative link targets."""
    from markdown_it import MarkdownIt
    from markdown_it.rules_inline import image, link

    parser = MarkdownIt(
        'commonmark', {'inline_definitions': True, 'store_labels': True}
    )
    lines = _markdown_lines(entry)
    edits: list[tuple[int, int, str]] = []

    def record_link(state: 'StateInline', silent: bool) -> bool:
        # Delegate Markdown syntax (including nested labels and escapes) to
        # the parser. Record only destination edits to preserve authored text.
        start = state.pos
        is_image = state.src[start] == '!'
        rule = image if is_image else link
        count = len(state.tokens)
        if not rule(state, silent):
            return False
        if silent or state.src != source:
            return True
        token = next(
            t for t in state.tokens[count:] if t.type in ('link_open', 'image')
        )
        href = token.attrGet('src' if is_image else 'href') or ''
        # SDK notes live one directory below the repository root.
        parent = (
            bool(directory)
            and href.startswith('../')
            and not href.startswith('../../')
        )
        relative = parent or (
            href and not re.match(r'^(?:[a-zA-Z][\w+.-]*:|[/#?]|\.\./)', href)
        )
        label_end = (
            state.md.helpers.parseLinkLabel(state, start + int(is_image)) + 1
        )
        view = 'raw' if is_image else 'blob'
        base = f'https://github.com/{REPO}/{view}/{tag}/'
        if not parent:
            base += directory
        prefix = '../' if parent else './'
        if not token.meta.get('label'):
            if not relative:
                return True
            dest = label_end + 1
            while state.src[dest].isspace() or state.src[dest] == '<':
                dest += 1
            skip = len(prefix) if href.startswith(prefix) else 0
            if not skip or state.src.startswith(prefix, dest):
                edits.append((dest, dest + skip, base))
                return True
            # An escaped prefix has no literal source span to strip.
            # Use the parsed destination as for reference links.
        if relative:
            href = base + href.removeprefix(prefix)
        destination = _destination(href, token.attrGet('title'))
        edits.append((label_end, state.pos, f'({destination})'))
        return True

    # Work on the original lines rather than re-rendering Markdown tokens.
    blocks = parser.parse(entry)
    parser.inline.ruler.at('link', record_link)
    parser.inline.ruler.disable('image')  # record_link dispatches both forms.
    for block in reversed(blocks):
        if block.type not in ('inline', 'definition'):
            continue
        start, end = block.map
        if block.type == 'definition':
            # Imported definitions must never shadow development/history links.
            prefix = lines[start].partition('[')[0].rstrip()
            if prefix:
                # A list marker followed by a blank line starts an empty
                # item. Keep its continuation immediately below the marker.
                while end < len(lines) and not lines[end].strip():
                    end += 1
                lines[start:end] = [prefix + '\n']
            else:
                del lines[start:end]
            continue
        # Only block parsing knows which quote/list prefixes are Markdown
        # syntax. Map the normalized inline offsets back to the original
        # lines so untouched text, indentation and line endings survive.
        source = block.content
        edits.clear()
        parser.parseInline(source, env)
        if not edits:
            continue
        raw = lines[start:end]
        offsets = []
        for pos, content in enumerate(source.split('\n')):
            # Tabs in a container prefix may turn into leading spaces.
            text = content.lstrip(' \t')
            column = raw[pos].rindex(text) - (len(content) - len(text))
            offsets.append(column)

        def location(offset: int) -> tuple[int, int]:
            row = source.count('\n', 0, offset)
            col = offset - source.rfind('\n', 0, offset) - 1
            return row, offsets[row] + col

        for left, right, replacement in sorted(edits, reverse=True):
            first, begin = location(left)
            last, finish = location(right)
            raw[first : last + 1] = [
                raw[first][:begin] + replacement + raw[last][finish:]
            ]
        lines[start:end] = raw
    return ''.join(lines).rstrip()


def sync_entry(
    text: str, tagged: str, version: str, *, sdk_tag: str | None = None
) -> str:
    """Import one tagged release and retain later development edits."""
    lines = _markdown_lines(text)
    release = _markdown_lines(tagged)
    level = 'h1' if sdk_tag else 'h2'
    current = (
        '# Current Version (in development)' if sdk_tag else '## Unreleased'
    )
    marker = '#' if sdk_tag else '##'
    heading = re.compile(rf'^{marker} {re.escape(version)}(?:\s|$)')
    development_env: dict = {}
    release_env: dict = {}
    unreleased = None
    insert = len(lines)
    for title, start, end in _sections(lines, development_env, level):
        if heading.match(title):
            return text
        if title == current:
            unreleased = start + 1
            insert = end
        elif insert == len(lines):
            insert = start

    if sdk_tag and unreleased is None:
        raise ValueError(
            f'Missing {current} in sdk/RELEASE.md. Restore it before syncing.'
        )

    for title, start, end in _sections(release, release_env, level):
        if heading.match(title):
            break
    else:
        path = 'sdk/RELEASE.md' if sdk_tag else 'CHANGELOG.md'
        raise ValueError(
            f'Missing {path} section for {version} in tag {sdk_tag or version}'
        )

    entry = _pin_links(
        ''.join(release[start:end]).rstrip(),
        sdk_tag or version,
        release_env,
        'sdk/' if sdk_tag else '',
    )
    before = lines[:insert]
    if unreleased is not None:
        before[unreleased:] = _remaining_notes(
            lines[unreleased:insert],
            release[start + 1 : end],
            development_env,
            release_env,
            SDK_TEMPLATE_HEADINGS if sdk_tag else (),
        )
        definitions = _shared_definitions(
            lines, before + lines[insert:], development_env
        )
        if definitions:
            before.insert(unreleased, '\n' + definitions + '\n')
    prefix = ''.join(before)
    suffix = ''.join(lines[insert:])
    if prefix and not prefix.endswith('\n\n'):
        prefix += '\n' if prefix.endswith('\n') else '\n\n'
    return prefix + entry + ('\n\n' + suffix if suffix else '\n')
