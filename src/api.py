from __future__ import annotations

import json
import re
import time
from dataclasses import dataclass
from http.client import HTTPException
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

from .media import TIERS


API_PATH = "/video/asset/carbon/jobs"
IDENTIFIER = re.compile(r"[a-zA-Z0-9_-]{1,128}")
ETAG = re.compile(r"[\x21\x23-\x7e]{1,128}")
SOURCE_PREFIX = "source/"
OUTPUT_PREFIX = "dash/"


class APIError(Exception):
    def __init__(self, code: str, *, temporary: bool = False):
        super().__init__(code)
        self.code = code
        self.temporary = temporary


def etag_value(value: str) -> str:
    if value.startswith('"') and value.endswith('"'):
        value = value[1:-1]
    if not ETAG.fullmatch(value):
        raise ValueError("ETag")
    return value


def parse_lease_until(value: object) -> int:
    if type(value) is not int or not 0 < value <= 2**53 - 1:
        raise ValueError("leaseUntil")
    return value


def lease_deadline(lease_until: int) -> float:
    return time.monotonic() + (lease_until / 1000 - time.time())


@dataclass(frozen=True)
class Job:
    job_id: str
    asset_id: str
    tier: str
    source_key: str
    source_size: int
    source_etag: str
    lease_id: str
    lease_until: int
    output_prefix: str

    @classmethod
    def parse(cls, data: dict) -> Job:
        def identifier(name: str) -> str:
            value = data[name]
            if not isinstance(value, str) or not IDENTIFIER.fullmatch(value):
                raise ValueError(name)
            return value

        job_id = identifier("jobId")
        asset_id = identifier("assetId")
        lease_id = identifier("leaseId")
        tier = data["tier"]
        source_key = data["sourceKey"]
        source_size = data["sourceSize"]
        source_etag = data["sourceEtag"]
        output_prefix = data["outputPrefix"]
        if tier not in TIERS or type(source_size) is not int or not 0 < source_size <= 2**53 - 1:
            raise ValueError("tier/sourceSize")
        if (
            not isinstance(source_key, str) or not 0 < len(source_key.encode("utf-8")) <= 1024
            or any(ord(char) < 32 or ord(char) == 127 for char in source_key)
            or not source_key.startswith(SOURCE_PREFIX)
            or "\\" in source_key or any(part in {"", ".", ".."} for part in source_key.split("/"))
        ):
            raise ValueError("sourceKey")
        if not isinstance(source_etag, str) or not isinstance(output_prefix, str):
            raise ValueError("sourceEtag/outputPrefix")
        components = output_prefix.split("/")
        if (
            len(output_prefix) > 900 or len(components) < 3 or components[-2:] != [lease_id, ""]
            or not output_prefix.startswith(OUTPUT_PREFIX)
            or not all(IDENTIFIER.fullmatch(part) for part in components[:-1])
        ):
            raise ValueError("outputPrefix")
        return cls(
            job_id, asset_id, tier, source_key, source_size, etag_value(source_etag),
            lease_id, parse_lease_until(data["leaseUntil"]), output_prefix,
        )

    def lease_fields(self) -> dict:
        return {"jobId": self.job_id, "leaseId": self.lease_id}


class NoRedirects(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class JobAPI:
    def __init__(self, base_url: str, token: str, timeout: float, *, tier: str | None = None):
        self.base_url = base_url
        self.token = token
        self.timeout = timeout
        self.tier = tier
        self.opener = build_opener(ProxyHandler({}), NoRedirects())

    def _post(self, action: str, body: dict) -> tuple[int, dict | None]:
        headers = {"Authorization": f"Bearer {self.token}", "Content-Type": "application/json"}
        if action == "claim" and self.tier is not None:
            headers["X-Carbon-Tier"] = self.tier
        request = Request(
            f"{self.base_url}{API_PATH}/{action}", data=json.dumps(body).encode("utf-8"),
            headers=headers,
            method="POST",
        )
        try:
            with self.opener.open(request, timeout=self.timeout) as response:
                if response.status == 204:
                    return response.status, None
                if response.status == 200:
                    raw = response.read(16 * 1024 + 1)
                    if len(raw) > 16 * 1024:
                        raise APIError("invalid_response")
                    parsed = json.loads(raw)
                    if not isinstance(parsed, dict):
                        raise APIError("invalid_response")
                    return response.status, parsed
                raise APIError("invalid_response")
        except HTTPError as error:
            error.close()
            if error.code == 409:
                return 409, None
            raise APIError(
                f"http_{error.code}", temporary=error.code in {408, 429} or 500 <= error.code < 600,
            ) from None
        except (URLError, OSError, HTTPException):
            raise APIError("network", temporary=True) from None
        except (ValueError, RecursionError):
            raise APIError("invalid_response") from None

    def claim(self, source_key: str | None = None) -> Job | None:
        status, body = self._post("claim", {"sourceKey": source_key} if source_key else {})
        if status == 204:
            return None
        if status == 200:
            try:
                job = Job.parse(body)
            except (KeyError, TypeError, ValueError):
                pass
            else:
                if self.tier is None or job.tier == self.tier:
                    return job
        raise APIError("invalid_claim")

    def renew(self, job: Job) -> int | None:
        status, body = self._post("renew", job.lease_fields())
        if status == 409:
            return None
        if status == 200:
            try:
                return parse_lease_until(body["leaseUntil"])
            except (KeyError, ValueError):
                pass
        raise APIError("invalid_renewal")

    def result(self, job: Job, result: dict) -> bool:
        status, _ = self._post("result", {**job.lease_fields(), **result})
        if status not in (204, 409):
            raise APIError("invalid_result_response")
        return status == 204
