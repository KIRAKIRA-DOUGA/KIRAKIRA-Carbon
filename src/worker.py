from __future__ import annotations

import json
import tempfile
import threading
import time
from contextlib import contextmanager
from pathlib import Path

from .api import APIError, Job, JobAPI, lease_deadline
from .config import Settings
from .media import InvalidOutput, InvalidVideo, VideoDurationLimit, encode_tier
from .storage import JobFailure, Storage
from .workspace import DiskBudget, local_failure, workspace


class LeaseLost(Exception):
    pass


class Stopping(Exception):
    pass


def log(stage: str, outcome: str, job: Job | None = None, start: float | None = None, **fields) -> None:
    event = {"stage": stage, "outcome": outcome, **fields}
    if job is not None:
        event.update(jobId=job.job_id, tier=job.tier)
    if start is not None:
        event["elapsedMs"] = round((time.monotonic() - start) * 1000)
    print(json.dumps(event, ensure_ascii=True), flush=True)


@contextmanager
def stage(name: str, job: Job):
    start = time.monotonic()
    log(name, "started", job)
    try:
        yield
    except Exception as error:
        log(name, "interrupted", job, start, code=getattr(error, "code", type(error).__name__), reason=str(error))
        raise
    else:
        log(name, "completed", job, start)


class Lease:
    def __init__(self, job: Job, api: JobAPI, stop: threading.Event, interval: float):
        self.job = job
        self.api = api
        self.stop = stop
        self.interval = interval
        self.deadline = lease_deadline(job.lease_until)
        self.lost = False
        self.error: APIError | None = None
        self.finished = threading.Event()
        self.thread = threading.Thread(target=self._renew, daemon=True, name="lease-renewal")

    def __enter__(self):
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.finished.set()
        self.thread.join(timeout=1)

    def check(self) -> None:
        if self.stop.is_set():
            raise Stopping()
        if self.error is not None:
            raise self.error
        if self.lost or time.monotonic() >= self.deadline:
            raise LeaseLost()

    def _renew(self) -> None:
        delay = self.interval
        while not self.stop.is_set():
            remaining = self.deadline - time.monotonic()
            if remaining <= 0 or self.finished.wait(min(delay, max(0.05, remaining / 3))):
                return
            if self.stop.is_set() or time.monotonic() >= self.deadline:
                return
            start = time.monotonic()
            try:
                deadline = self.api.renew(self.job)
            except APIError as error:
                if not error.temporary:
                    self.error = error
                    return
                log("renew", "retry", self.job, start, code=error.code)
                delay = min(self.interval, 1)
                continue
            if deadline is None:
                self.lost = True
                log("renew", "lease_lost", self.job, start)
                return
            renewed = lease_deadline(deadline)
            if renewed <= time.monotonic():
                self.lost = True
                log("renew", "lease_lost", self.job, start)
                return
            self.deadline = renewed
            delay = self.interval
            log("renew", "renewed", self.job, start)


class Worker:
    def __init__(self, settings: Settings, stop: threading.Event):
        self.settings = settings
        self.stop = stop
        self.api = JobAPI(settings.rosales_url, settings.token, settings.http_timeout, tier=settings.tier)
        self.storage = Storage(settings)
        self.cached_job: Job | None = None

    @staticmethod
    def _source_identity(job: Job) -> tuple[str, str, int, str]:
        return job.asset_id, job.source_key, job.source_size, job.source_etag

    def _transcode(self, job: Job, lease: Lease, start: float, cache_root: Path) -> dict:
        settings = self.settings
        if job.source_size > settings.max_source_bytes:
            raise JobFailure("source_too_large")
        with tempfile.TemporaryDirectory(prefix="job-", dir=settings.work_dir) as work:
            source = cache_root / "source"
            output = Path(work) / "dash"
            output.mkdir()
            disk = DiskBudget(output, settings.max_output_bytes, settings.min_free_bytes)

            def check():
                lease.check()
                if time.monotonic() - start >= settings.max_job_seconds:
                    raise JobFailure("job_timeout")
                disk.check()

            check()
            if self.cached_job and self._source_identity(job) == self._source_identity(self.cached_job):
                disk.preflight(0)
                log("download", "cache_hit", job)
            else:
                self.cached_job = None
                source.unlink(missing_ok=True)
                disk.preflight(job.source_size)
                with stage("download", job):
                    temporary_source = source.with_suffix(".part")
                    try:
                        self.storage.download(job, temporary_source, check)
                        temporary_source.replace(source)
                        self.cached_job = job
                    finally:
                        temporary_source.unlink(missing_ok=True)
            with stage("encode", job):
                try:
                    outcome, duration, files = encode_tier(
                        source, output, job.tier, check=check, max_duration_seconds=settings.max_source_seconds,
                    )
                except InvalidVideo:
                    disk.check(force=True)
                    raise JobFailure("invalid_video") from None
                except InvalidOutput:
                    disk.check(force=True)
                    raise JobFailure("invalid_output", retryable=True) from None
                except VideoDurationLimit:
                    raise JobFailure("source_duration_limit") from None
                check()
                disk.check(force=True)
            if outcome == "skipped":
                return {"status": "skipped", "reason": "source_resolution"}
            if duration is None:
                raise JobFailure("invalid_output", retryable=True)
            manifest_name = f"manifest-{job.tier}.mpd"
            ordered = sorted(files, key=lambda name: (not name.startswith("init-"), name))
            with stage("upload", job):
                keys = self.storage.upload(job, output, [*ordered, manifest_name], check)
            return {
                "status": "ready", "durationMs": max(1, round(duration * 1000)),
                "manifestKey": keys[-1], "objectKeys": keys,
            }

    def _report(self, job: Job, result: dict, lease: Lease) -> bool:
        lease.check()
        for attempt in range(5):
            # A prior request may have committed. Only replay that exact result; Rosales fences stale writes.
            if self.stop.is_set():
                raise Stopping()
            start = time.monotonic()
            try:
                return self.api.result(job, result)
            except APIError as error:
                if not error.temporary or attempt == 4:
                    raise
                log("report", "retry", job, start, code=error.code, attempt=attempt + 1)
                self.stop.wait(0.25 * 2**attempt)
        raise AssertionError("unreachable result retry state")

    def _handle(self, job: Job, started: float, cache_root: Path) -> None:
        outcome = "abandoned"
        code = None
        try:
            with Lease(job, self.api, self.stop, self.settings.renew_seconds) as lease:
                lease.check()
                error = None
                try:
                    result = self._transcode(job, lease, started, cache_root)
                except JobFailure as failure:
                    error = failure
                except OSError as failure:
                    error = local_failure(failure)
                if error is not None:
                    code = error.code
                    result = {"status": "failed", "error": {"code": code, "retryable": error.retryable}}
                with stage("report", job):
                    if not self._report(job, result, lease):
                        raise LeaseLost()
                outcome = result["status"]
        except LeaseLost:
            outcome = "lease_lost"
        except Stopping:
            outcome = "stopping"
        except APIError as failure:
            code = failure.code
            raise
        finally:
            log("job", outcome, job, started, **({"code": code} if code else {}))

    def run(self) -> None:
        with workspace(self.settings.work_dir), tempfile.TemporaryDirectory(
            prefix="source-", dir=self.settings.work_dir,
        ) as source_dir:
            self.cached_job = None
            log("worker", "started")
            cache_root = Path(source_dir)
            handled = 0
            while not self.stop.is_set():
                if self.settings.max_jobs is not None and handled >= self.settings.max_jobs:
                    log("worker", "job_limit", handled=handled)
                    break
                started = time.monotonic()
                job = self.api.claim(self.cached_job.source_key if self.cached_job else None)
                if job is None:
                    log("claim", "empty", start=started)
                    break
                handled += 1
                if not self.stop.is_set():
                    log("claim", "claimed", job, started)
                    self._handle(job, time.monotonic(), cache_root)
            log("worker", "stopped")
