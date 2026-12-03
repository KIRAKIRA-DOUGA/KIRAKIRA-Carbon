from __future__ import annotations

import io
from contextlib import closing
from pathlib import Path
from typing import Callable

import boto3
from botocore.config import Config
from botocore.exceptions import BotoCoreError, ClientError

from .api import Job, etag_value
from .config import R2Credentials, Settings


class JobFailure(Exception):
    def __init__(self, code: str, *, retryable: bool = False):
        super().__init__(code)
        self.code = code
        self.retryable = retryable


def storage_failure(error: ClientError, *, downloading: bool) -> JobFailure:
    status = error.response.get("ResponseMetadata", {}).get("HTTPStatusCode")
    code = error.response.get("Error", {}).get("Code")
    if downloading and (status == 412 or code == "PreconditionFailed"):
        return JobFailure("source_mismatch")
    if downloading and code in {"NoSuchKey", "NotFound", "404"}:
        return JobFailure("source_not_found")
    if status in {408, 429} or (isinstance(status, int) and status >= 500):
        return JobFailure("storage_unavailable", retryable=True)
    return JobFailure("storage_access", retryable=True)


class CheckedFile(io.BufferedReader):
    def __init__(self, path: Path, check: Callable[[], None]):
        super().__init__(io.FileIO(path, "rb"))
        self.check = check

    def read(self, size: int = -1) -> bytes:
        self.check()
        return super().read(size)


class Storage:
    def __init__(self, settings: Settings):
        def client(credentials: R2Credentials):
            return boto3.client(
                "s3", endpoint_url=settings.r2_endpoint, region_name="auto",
                aws_access_key_id=credentials.access_key, aws_secret_access_key=credentials.secret_key,
                config=Config(
                    connect_timeout=settings.http_timeout, read_timeout=settings.http_timeout,
                    proxies={} if settings.r2_endpoint.startswith("http://") else None,
                    retries={"total_max_attempts": 1}, signature_version="s3v4",
                    request_checksum_calculation="when_required",
                    response_checksum_validation="when_required",
                    s3={"addressing_style": "path", "payload_signing_enabled": False},
                ),
            )

        self.source_bucket = settings.r2_source_bucket
        self.dash_bucket = settings.r2_dash_bucket
        self.source = client(settings.source)
        self.playback = client(settings.playback)

    def download(self, job: Job, destination: Path, check: Callable[[], None]) -> None:
        check()
        try:
            response = self.source.get_object(
                Bucket=self.source_bucket, Key=job.source_key, IfMatch=f'"{job.source_etag}"',
            )
        except ClientError as error:
            raise storage_failure(error, downloading=True) from None
        except BotoCoreError:
            raise JobFailure("storage_unavailable", retryable=True) from None

        with closing(response["Body"]) as stream:
            try:
                etag = etag_value(response.get("ETag", ""))
            except ValueError:
                raise JobFailure("source_mismatch") from None
            if response.get("ContentLength") != job.source_size or etag != job.source_etag:
                raise JobFailure("source_mismatch")
            total = 0
            with destination.open("xb") as output:
                while True:
                    check()
                    try:
                        data = stream.read(256 * 1024)
                    except (BotoCoreError, OSError):
                        raise JobFailure("storage_unavailable", retryable=True) from None
                    if not data:
                        break
                    total += len(data)
                    if total > job.source_size:
                        raise JobFailure("source_mismatch")
                    check()
                    output.write(data)
            if total != job.source_size:
                raise JobFailure("storage_unavailable", retryable=True)
        check()

    def upload(self, job: Job, output: Path, names: list[str], check: Callable[[], None]) -> list[str]:
        keys = []
        for name in names:
            check()
            key = job.output_prefix + name
            path = output / name
            content_type = "application/dash+xml" if name.endswith(".mpd") else "video/iso.segment"
            with CheckedFile(path, check) as body:
                try:
                    self.playback.put_object(
                        Bucket=self.dash_bucket, Key=key, Body=body,
                        ContentLength=path.stat().st_size, ContentType=content_type,
                    )
                except ClientError as error:
                    raise storage_failure(error, downloading=False) from None
                except BotoCoreError:
                    raise JobFailure("storage_unavailable", retryable=True) from None
            check()
            keys.append(key)
        return keys
