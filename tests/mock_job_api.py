"""In-memory Rosales Job API for local development and acceptance tests."""

import argparse
import json
import secrets
import threading
import time
import uuid
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from src.api import Job
from src.media import BASE_TIER, TIERS


ROUTE = "/video/asset/carbon/jobs"
FIXTURE_FIELDS = {
    "jobId", "assetId", "tier", "sourceKey", "sourceSize", "sourceEtag", "outputPrefix",
}


def now_ms():
    return time.time_ns() // 1_000_000


class JobQueue:
    def __init__(
        self, jobs, token, *, lease_seconds=30, fail_results_before_commit=0,
        fail_results_after_commit=0,
    ):
        self.token = token
        self.lease_ms = int(lease_seconds * 1000)
        if self.lease_ms < 1:
            raise ValueError("lease duration must be positive")
        self.jobs = {}
        self.leases = {}
        self.receipts = {}
        self.attempt_counts = {}
        self.queued_after = {}
        self.done = set()
        self.changed = threading.Condition()
        self.events = []
        self.fail_results_before_commit = fail_results_before_commit
        self.fail_results_after_commit = fail_results_after_commit
        for job in jobs:
            self.enqueue(job)

    def enqueue(self, job):
        with self.changed:
            if not self.valid_fixture(job) or job["jobId"] in self.jobs:
                raise ValueError("invalid or duplicate job fixture")
            self.jobs[job["jobId"]] = dict(job)

    @staticmethod
    def valid_fixture(job):
        if not isinstance(job, dict) or set(job) != FIXTURE_FIELDS:
            return False
        prefix = job["outputPrefix"]
        if not isinstance(prefix, str) or not prefix.endswith(f"/{job['tier']}/"):
            return False
        # Validate the full key length including the UUID that claim() appends.
        lease_id = "0" * 32
        try:
            Job.parse({**job, "outputPrefix": prefix + lease_id + "/", "leaseId": lease_id, "leaseUntil": 1})
        except (TypeError, ValueError):
            return False
        return True

    def record(self, kind, **data):
        event = {"kind": kind, **data}
        self.events.append(event)
        self.changed.notify_all()

    def wait_for(self, predicate, timeout=15):
        with self.changed:
            found = self.changed.wait_for(lambda: predicate(self.events), timeout)
            return list(self.events) if found else []

    def expire(self, job_id, *, requeue=True):
        """Simulate server-side loss of the active lease."""
        with self.changed:
            self.leases[job_id]["leaseUntil"] = now_ms()
            if not requeue:
                self.done.add(job_id)

    def dispatch(self, action, body, *, tier=None):
        if not isinstance(body, dict):
            return 400, {"error": "invalid_request"}
        with self.changed:
            now = now_ms()
            if action == "claim":
                return self.claim(body, now, tier=tier)
            job_id = body.get("jobId")
            lease_id = body.get("leaseId")
            if not isinstance(job_id, str) or not isinstance(lease_id, str):
                return 400, {"error": "invalid_request"}
            receipt = self.receipts.get((job_id, lease_id))
            if action == "result" and receipt == body:
                self.record("result_replayed", result=body)
                return 204, None
            lease = self.leases.get(job_id)
            if lease is None or lease_id != lease["leaseId"] or lease["leaseUntil"] <= now:
                self.record(f"{action}_rejected", jobId=job_id, leaseId=lease_id)
                return 409, {"error": "stale_lease"}
            if action == "renew":
                if set(body) != {"jobId", "leaseId"}:
                    return 400, {"error": "invalid_request"}
                lease["leaseUntil"] = now + self.lease_ms
                self.record("renewed", jobId=job_id, leaseId=lease_id)
                return 200, {"leaseUntil": lease["leaseUntil"]}
            return self.result(body, lease, now)

    def claim(self, body, now, *, tier=None):
        preferred = body.get("sourceKey")
        if set(body) - {"sourceKey"} or ("sourceKey" in body and not isinstance(preferred, str)):
            return 400, {"error": "invalid_request"}
        if tier is not None and tier not in TIERS:
            return 400, {"error": "invalid_request"}
        candidates = self.jobs.items()
        if preferred:
            candidates = sorted(candidates, key=lambda entry: entry[1]["sourceKey"] != preferred)
        for job_id, job in candidates:
            if tier is not None and job["tier"] != tier:
                continue
            lease = self.leases.get(job_id)
            if job_id in self.done or self.queued_after.get(job_id, 0) > now:
                continue
            if lease and lease["leaseUntil"] > now:
                continue
            lease_id = uuid.uuid4().hex
            leased_job = {
                **job,
                "outputPrefix": f"{job['outputPrefix']}{lease_id}/",
                "leaseId": lease_id,
                "leaseUntil": now + self.lease_ms,
            }
            self.leases[job_id] = leased_job
            self.attempt_counts[job_id] = self.attempt_counts.get(job_id, 0) + 1
            self.record("claimed", job=dict(leased_job))
            return 200, dict(leased_job)
        return 204, None

    @staticmethod
    def valid_result(body, lease):
        status = body.get("status")
        basic = {"jobId", "leaseId", "status"}
        if status == "skipped":
            return (set(body) == basic | {"reason"} and lease["tier"] != BASE_TIER
                    and body["reason"] == "source_resolution")
        if status == "failed":
            error = body.get("error")
            return (
                set(body) == basic | {"error"} and isinstance(error, dict)
                and set(error) == {"code", "retryable"}
                and isinstance(error["code"], str) and bool(error["code"])
                and type(error["retryable"]) is bool
            )
        if status != "ready" or set(body) != basic | {"durationMs", "manifestKey", "objectKeys"}:
            return False
        prefix = lease["outputPrefix"]
        manifest_key = f"{prefix}manifest-{lease['tier']}.mpd"
        keys = body["objectKeys"]
        return (
            type(body["durationMs"]) is int and body["durationMs"] > 0
            and body["manifestKey"] == manifest_key
            and isinstance(keys, list) and len(keys) >= 3 and keys[-1] == manifest_key
            and all(
                isinstance(key, str) and key.startswith(prefix)
                and "/" not in key[len(prefix):] and key.endswith(".m4s")
                for key in keys[:-1]
            )
            and len(set(keys)) == len(keys)
        )

    def result(self, body, lease, now):
        if not self.valid_result(body, lease):
            return 400, {"error": "invalid_result"}
        if self.fail_results_before_commit:
            self.fail_results_before_commit -= 1
            self.record("result_unavailable", result=body)
            return 503, {"error": "temporary_unavailable"}
        job_id = lease["jobId"]
        lease_id = lease["leaseId"]
        self.receipts[(job_id, lease_id)] = body
        del self.leases[job_id]
        retryable = body["status"] == "failed" and body["error"]["retryable"]
        attempt = self.attempt_counts[job_id]
        if retryable and attempt < 3:
            self.queued_after[job_id] = now + 1000 * attempt
        else:
            self.done.add(job_id)
        self.record("result_committed", result=body, job=dict(lease))
        if self.fail_results_after_commit:
            self.fail_results_after_commit -= 1
            self.record("result_response_lost", result=body)
            return 503, {"error": "temporary_unavailable"}
        return 204, None


def job_handler(queue):
    class Handler(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def handle(self):
            try:
                super().handle()
            except ConnectionError:
                pass

        def respond(self, status, body):
            data = json.dumps(body).encode("utf-8") if body is not None else b""
            self.send_response(status)
            if data:
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            if data:
                self.wfile.write(data)

        def do_POST(self):
            actions = {f"{ROUTE}/{action}": action for action in ("claim", "renew", "result")}
            if self.path not in actions:
                self.respond(404, {"error": "unknown_route"})
                return
            auth = self.headers.get("Authorization", "")
            if not secrets.compare_digest(auth.encode(), f"Bearer {queue.token}".encode()):
                self.respond(403, {"error": "forbidden"})
                return
            try:
                length = int(self.headers["Content-Length"])
                if not 0 < length <= 16 * 1024 * 1024:
                    raise ValueError("invalid length")
                body = json.loads(self.rfile.read(length))
            except (TypeError, ValueError):
                self.respond(400, {"error": "invalid_json"})
                return
            action = actions[self.path]
            tier = self.headers.get("X-Carbon-Tier") if action == "claim" else None
            if tier is None:
                self.respond(*queue.dispatch(action, body))
            else:
                self.respond(*queue.dispatch(action, body, tier=tier))

    return Handler


@contextmanager
def running_server(handler):
    with ThreadingHTTPServer(("127.0.0.1", 0), handler) as server:
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{server.server_port}"
        finally:
            server.shutdown()
            thread.join()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("jobs", type=Path, help="JSON array of job fixtures")
    parser.add_argument("--port", type=int, default=8081)
    parser.add_argument("--token", default="carbon-local-test-token")
    parser.add_argument("--lease-seconds", type=float, default=30)
    parser.add_argument("--fail-results-before-commit", type=int, default=0)
    parser.add_argument("--fail-results-after-commit", type=int, default=0)
    args = parser.parse_args()
    jobs = json.loads(args.jobs.read_text(encoding="utf-8"))
    queue = JobQueue(
        jobs, args.token, lease_seconds=args.lease_seconds,
        fail_results_before_commit=args.fail_results_before_commit,
        fail_results_after_commit=args.fail_results_after_commit,
    )
    with ThreadingHTTPServer(("127.0.0.1", args.port), job_handler(queue)) as server:
        print(f"Mock Job API http://127.0.0.1:{server.server_port}{ROUTE}", flush=True)
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            pass


if __name__ == "__main__":
    main()
