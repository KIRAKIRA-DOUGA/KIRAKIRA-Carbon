from __future__ import annotations

import errno
import os
import re
import shutil
import time
from contextlib import contextmanager
from pathlib import Path

from .storage import JobFailure


@contextmanager
def workspace(root: Path):
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    with (root / ".carbon.lock").open("a+b") as lock:
        if os.name == "nt":
            import msvcrt

            lock.seek(0)
            msvcrt.locking(lock.fileno(), msvcrt.LK_NBLCK, 1)
        else:
            import fcntl

            fcntl.flock(lock.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
        for entry in root.iterdir():
            if re.fullmatch(r"(?:job|source)-[a-z0-9_]{8}", entry.name) and not entry.is_symlink() and entry.is_dir():
                shutil.rmtree(entry)
        yield


class DiskBudget:
    def __init__(self, output: Path, max_output: int, reserve: int):
        self.output = output
        self.max_output = max_output
        self.reserve = reserve
        self.next_check = 0.0

    def preflight(self, source_size: int) -> None:
        if shutil.disk_usage(self.output).free < source_size + self.max_output + self.reserve:
            raise JobFailure("disk_space", retryable=True)

    def check(self, *, force: bool = False) -> None:
        now = time.monotonic()
        if not force and now < self.next_check:
            return
        self.next_check = now + 0.5
        if shutil.disk_usage(self.output).free < self.reserve:
            raise JobFailure("disk_space", retryable=True)
        total = 0
        with os.scandir(self.output) as entries:
            for entry in entries:
                try:
                    total += entry.stat(follow_symlinks=False).st_size
                except FileNotFoundError:
                    # FFmpeg renames temporary segments while encoding.
                    continue
                if total > self.max_output:
                    raise JobFailure("output_too_large")


def local_failure(error: OSError) -> JobFailure:
    code = "disk_space" if error.errno in {errno.ENOSPC, errno.EDQUOT} else "local_io"
    return JobFailure(code, retryable=True)
