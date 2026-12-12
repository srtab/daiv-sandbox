"""Malicious seed archives for S8, ported from the `_sanitize_archive_stream` cases of
tests/unit_tests/test_sessions.py.

Each case carries today's outcome: `rejected` (422, detail contains the text) or seeded with the listed members
`kept` and the listed members `skipped`. `kept` maps a path under the destination to "f" (file), "d" (dir) or
"l <target>" (symlink); `modes` pins octal permissions where the case is about them.
"""

import io
import tarfile
from dataclasses import dataclass, field
from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from collections.abc import Callable


@dataclass(frozen=True)
class Case:
    id: str
    build: Callable[[], bytes]
    rejected: str | None = None
    kept: dict[str, str] = field(default_factory=dict)
    skipped: tuple[str, ...] = ()
    modes: dict[str, str] = field(default_factory=dict)
    kind: str = "repo"


def _tar(build: Callable[[tarfile.TarFile], None], mode: str = "w", fmt: int = tarfile.PAX_FORMAT) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode=mode, format=fmt) as tf:  # type: ignore[call-overload]
        build(tf)
    return buf.getvalue()


def _file(tf: tarfile.TarFile, name: str, content: bytes = b"hello", mode: int = 0o644) -> None:
    info = tarfile.TarInfo(name)
    info.size = len(content)
    info.mode = mode
    tf.addfile(info, io.BytesIO(content))


def _dir(tf: tarfile.TarFile, name: str) -> None:
    info = tarfile.TarInfo(name)
    info.type = tarfile.DIRTYPE
    info.mode = 0o755
    tf.addfile(info)


def _link(tf: tarfile.TarFile, name: str, target: str, kind: bytes = tarfile.SYMTYPE) -> None:
    info = tarfile.TarInfo(name)
    info.type = kind
    info.linkname = target
    tf.addfile(info)


def _special(tf: tarfile.TarFile, name: str, kind: bytes, major: int = 0, minor: int = 0) -> None:
    info = tarfile.TarInfo(name)
    info.type = kind
    info.devmajor, info.devminor = major, minor
    tf.addfile(info)


def _escaping_symlinks(tf: tarfile.TarFile) -> None:
    _file(tf, "file.txt")
    _link(tf, "abs-link", "/etc/passwd")
    _link(tf, "up-link", "../outside")
    _link(tf, "sneaky-link", "a/../../outside")
    _link(tf, "dotdot-link", "..")
    _link(tf, "a/nested-up", "../../outside")
    _link(tf, "empty-link", "")


def _chained_symlink_escape(tf: tarfile.TarFile) -> None:
    _dir(tf, "a")
    _link(tf, "a/b", "..")
    _link(tf, "c", "a/b/../z")


def _members_under_symlinked_dirs(tf: tarfile.TarFile) -> None:
    _dir(tf, "real")
    _link(tf, "alias", "real")
    _file(tf, "alias/file.txt", b"pwned")
    _dir(tf, "a")
    _link(tf, "a/alias", "real")
    _file(tf, "a/alias/b/deep.txt", b"pwned")


def _symlink_colliding_with_earlier_dir(tf: tarfile.TarFile) -> None:
    _file(tf, "alias/file.txt")
    _link(tf, "alias", "real")


def _file_colliding_with_earlier_symlink(tf: tarfile.TarFile) -> None:
    _dir(tf, "real")
    _link(tf, "alias", "real")
    _file(tf, "alias")
    _link(tf, "alias", "elsewhere")


def _hardlinks(tf: tarfile.TarFile) -> None:
    _file(tf, "file.txt")
    _link(tf, "hardlink.txt", "file.txt", tarfile.LNKTYPE)
    _link(tf, "passwd-link", "/etc/passwd", tarfile.LNKTYPE)
    _link(tf, "up-hardlink", "../outside", tarfile.LNKTYPE)


def _special_files(tf: tarfile.TarFile) -> None:
    _file(tf, "file.txt")
    _special(tf, "null-dev", tarfile.CHRTYPE, 1, 3)
    _special(tf, "disk-dev", tarfile.BLKTYPE, 8, 0)
    _special(tf, "fifo", tarfile.FIFOTYPE)


def _write_through_absolute_symlink(tf: tarfile.TarFile) -> None:
    _link(tf, "evil", "/tmp")
    _file(tf, "evil/pwned.txt", b"pwned")


def _setuid_file(tf: tarfile.TarFile) -> None:
    _file(tf, "suid.sh", b"#!/bin/sh\n", mode=0o4755)
    _file(tf, "sgid-sticky.txt", mode=0o3644)


def _single(name: str) -> Callable[[tarfile.TarFile], None]:
    return lambda tf: _file(tf, name, b"pwned")


def _pax_traversal(tf: tarfile.TarFile) -> None:
    info = tarfile.TarInfo("harmless.txt")
    info.size = 5
    info.pax_headers = {"path": "../pax-evil.txt"}
    tf.addfile(info, io.BytesIO(b"pwned"))


CASES: list[Case] = [
    Case("empty-stream", lambda: b"", rejected="Invalid or truncated archive"),
    Case(
        "garbage-bytes", lambda: b"this is definitely not a tar archive!!!!!", rejected="Invalid or truncated archive"
    ),
    Case("absolute-path", lambda: _tar(_single("/etc/passwd")), rejected="absolute path"),
    Case("parent-traversal", lambda: _tar(_single("../evil.py")), rejected="traversal"),
    Case("nested-traversal", lambda: _tar(_single("a/../../evil.py")), rejected="traversal"),
    Case("pax-path-traversal", lambda: _tar(_pax_traversal), rejected="traversal"),
    Case(
        "gnu-longname-traversal",
        lambda: _tar(_single("../" + "x" * 120 + ".txt"), fmt=tarfile.GNU_FORMAT),
        rejected="traversal",
    ),
    Case("xz-traversal", lambda: _tar(_single("../evil.py"), mode="w:xz"), rejected="traversal"),
    Case("bzip2-traversal", lambda: _tar(_single("../evil.py"), mode="w:bz2"), rejected="traversal"),
    Case("repos-kind-traversal", lambda: _tar(_single("slug/../../evil.py")), rejected="traversal", kind="repos"),
    Case(
        "escaping-symlinks",
        lambda: _tar(_escaping_symlinks),
        kept={"file.txt": "f"},
        skipped=("abs-link", "up-link", "sneaky-link", "dotdot-link", "a/nested-up", "empty-link"),
    ),
    Case(
        "chained-symlink-escape", lambda: _tar(_chained_symlink_escape), kept={"a": "d", "a/b": "l .."}, skipped=("c",)
    ),
    Case(
        "members-under-symlinked-dirs",
        lambda: _tar(_members_under_symlinked_dirs),
        kept={"real": "d", "alias": "l real", "a": "d", "a/alias": "l real"},
        skipped=("alias/file.txt", "a/alias/b/deep.txt"),
    ),
    Case(
        "symlink-colliding-with-earlier-dir",
        lambda: _tar(_symlink_colliding_with_earlier_dir),
        kept={"alias": "d", "alias/file.txt": "f"},
    ),
    Case(
        "file-colliding-with-earlier-symlink",
        lambda: _tar(_file_colliding_with_earlier_symlink),
        kept={"real": "d", "alias": "l real"},
    ),
    Case(
        "hardlinks",
        lambda: _tar(_hardlinks),
        kept={"file.txt": "f"},
        skipped=("hardlink.txt", "passwd-link", "up-hardlink"),
    ),
    Case(
        "device-nodes-and-fifo",
        lambda: _tar(_special_files),
        kept={"file.txt": "f"},
        skipped=("null-dev", "disk-dev", "fifo"),
    ),
    Case(
        "write-through-absolute-symlink",
        lambda: _tar(_write_through_absolute_symlink),
        kept={"evil": "d", "evil/pwned.txt": "f"},
    ),
    Case(
        "setuid-bits-cleared",
        lambda: _tar(_setuid_file),
        kept={"suid.sh": "f", "sgid-sticky.txt": "f"},
        modes={"suid.sh": "755", "sgid-sticky.txt": "644"},
    ),
    Case(
        "skills-kind-escaping-symlink",
        lambda: _tar(_escaping_symlinks),
        kept={"file.txt": "f"},
        skipped=("abs-link", "up-link", "sneaky-link", "dotdot-link", "a/nested-up", "empty-link"),
        kind="skills",
    ),
]
