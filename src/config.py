from __future__ import annotations

import math
import os
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit

from .media import TIERS


class ConfigError(Exception):
    pass


def required(name: str) -> str:
    value = os.getenv(name, "")
    if not value or any(ord(char) < 32 or ord(char) == 127 for char in value):
        raise ConfigError(name)
    return value


def seconds(name: str, default: float) -> float:
    try:
        value = float(os.getenv(name, str(default)))
    except ValueError:
        raise ConfigError(name) from None
    if not math.isfinite(value) or value <= 0:
        raise ConfigError(name)
    return value


def byte_count(name: str, default: int) -> int:
    try:
        value = int(os.getenv(name, str(default)))
    except ValueError:
        raise ConfigError(name) from None
    if value <= 0:
        raise ConfigError(name)
    return value


def job_limit(name: str) -> int | None:
    try:
        value = int(os.getenv(name) or "0")
    except ValueError:
        raise ConfigError(name) from None
    if value < 0:
        raise ConfigError(name)
    return value or None


def worker_tier() -> str | None:
    tier = os.getenv("CARBON_TIER") or None
    if tier is not None and tier not in TIERS:
        raise ConfigError("CARBON_TIER")
    return tier


def endpoint(name: str, local_http: bool, *, allow_path: bool = False) -> str:
    value = required(name)
    try:
        parsed = urlsplit(value)
        port = parsed.port
    except ValueError:
        raise ConfigError(name) from None
    if (
        not parsed.hostname or parsed.username is not None or port == 0
        or parsed.query or parsed.fragment or "?" in value or "#" in value
        or (not allow_path and parsed.path not in ("", "/"))
    ):
        raise ConfigError(name)
    if parsed.scheme != "https" and not (
        local_http and parsed.scheme == "http" and parsed.hostname in {"127.0.0.1", "::1"}
    ):
        raise ConfigError(name)
    return value.rstrip("/")


@dataclass(frozen=True)
class R2Credentials:
    access_key: str
    secret_key: str

    @classmethod
    def from_env(cls, role: str) -> R2Credentials:
        return cls(
            required(f"R2_{role}_ACCESS_KEY_ID"),
            required(f"R2_{role}_SECRET_ACCESS_KEY"),
        )


@dataclass(frozen=True)
class Settings:
    rosales_url: str
    token: str
    r2_endpoint: str
    r2_source_bucket: str
    r2_dash_bucket: str
    source: R2Credentials
    playback: R2Credentials
    work_dir: Path
    max_source_bytes: int
    max_output_bytes: int
    min_free_bytes: int
    max_source_seconds: float
    max_job_seconds: float
    renew_seconds: float
    http_timeout: float
    max_jobs: int | None = None
    tier: str | None = None

    @classmethod
    def from_env(cls) -> Settings:
        local_http = os.getenv("CARBON_ALLOW_LOCAL_HTTP") == "true"
        source_bucket = required("R2_SOURCE_BUCKET")
        dash_bucket = required("R2_DASH_BUCKET")
        if source_bucket == dash_bucket:
            raise ConfigError("R2_SOURCE_BUCKET and R2_DASH_BUCKET must differ")
        return cls(
            endpoint("ROSALES_BASE_URL", local_http, allow_path=True),
            required("ROSALES_WORKER_TOKEN"),
            endpoint("R2_ENDPOINT_URL", local_http),
            source_bucket,
            dash_bucket,
            R2Credentials.from_env("SOURCE"),
            R2Credentials.from_env("PLAYBACK"),
            Path(os.getenv("CARBON_WORK_DIR", "/data/work")).resolve(),
            byte_count("CARBON_MAX_SOURCE_BYTES", 8 * 1024**3),
            byte_count("CARBON_MAX_OUTPUT_BYTES", 8 * 1024**3),
            byte_count("CARBON_MIN_FREE_BYTES", 2 * 1024**3),
            seconds("CARBON_MAX_SOURCE_SECONDS", 10800),
            seconds("CARBON_MAX_JOB_SECONDS", 21600),
            seconds("CARBON_RENEW_SECONDS", 20),
            seconds("CARBON_HTTP_TIMEOUT_SECONDS", 10),
            job_limit("CARBON_MAX_JOBS"),
            worker_tier(),
        )
