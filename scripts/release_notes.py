#!/usr/bin/env python3
"""从本地更新日志提取指定版本的 Release 正文。"""

import re
import sys
from pathlib import Path


CHANGELOG = Path(__file__).resolve().parent.parent / "CHANGELOG.md"
VERSION = re.compile(r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)")
HEADING = re.compile(r"^ {0,3}##[ \t]+(.+?)[ \t]*#*[ \t]*$")
FENCE = re.compile(r"^ {0,3}(`{3,}|~{3,})(.*)$")


class ReleaseNotesError(Exception):
    pass


def extract_notes(changelog, version):
    if not VERSION.fullmatch(version):
        raise ReleaseNotesError("版本格式无效")

    title = re.compile(
        r"^(?:\[" + re.escape(version) + r"\]|" + re.escape(version)
        + r")(?:[ \t]*（候选）|[ \t]+-[ \t]+[0-9]{4}-[0-9]{2}-[0-9]{2})?[ \t]*$"
    )
    lines = changelog.splitlines(keepends=True)
    headings = []
    fence_character = None
    fence_length = 0
    for index, line in enumerate(lines):
        text = line.rstrip("\r\n")
        fence = FENCE.match(text)
        if fence_character is not None:
            if (fence and fence.group(1)[0] == fence_character
                    and len(fence.group(1)) >= fence_length
                    and not fence.group(2).strip()):
                fence_character = None
            continue
        if fence:
            fence_character = fence.group(1)[0]
            fence_length = len(fence.group(1))
            continue
        heading = HEADING.fullmatch(text)
        if heading:
            headings.append((index, heading.group(1)))

    matches = [position for position, (_, heading) in enumerate(headings)
               if title.fullmatch(heading)]
    if len(matches) != 1:
        raise ReleaseNotesError("指定版本标题不存在或不唯一")
    position = matches[0]
    start = headings[position][0] + 1
    end = headings[position + 1][0] if position + 1 < len(headings) else len(lines)
    body = "".join(lines[start:end])
    if not body.strip():
        raise ReleaseNotesError("指定版本正文为空")
    return body


def main(argv=None):
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 1 or not VERSION.fullmatch(args[0]):
        print("用法：python3 scripts/release_notes.py 版本号（例如 0.5.0）", file=sys.stderr)
        return 2
    try:
        with CHANGELOG.open(encoding="utf-8", newline="") as source:
            body = extract_notes(source.read(), args[0])
    except (OSError, UnicodeError):
        print("无法读取更新日志", file=sys.stderr)
        return 1
    except ReleaseNotesError as error:
        print(str(error), file=sys.stderr)
        return 1
    sys.stdout.write(body)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
