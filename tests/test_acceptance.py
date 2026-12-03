"""Run with python -m unittest -v tests.test_acceptance from Carbon's root."""

import json
import os
import signal
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.error
import urllib.request
import xml.etree.ElementTree as ET
from contextlib import contextmanager
from pathlib import Path
from unittest.mock import patch

from src.api import APIError, JobAPI
from tests.mock_job_api import ROUTE, JobQueue, job_handler, now_ms, running_server
from tests.mock_s3 import DASH_BUCKET, PLAYBACK_ID, SOURCE_BUCKET, SOURCE_ID, S3Fixture, etag, s3_handler


TOKEN = "carbon-local-acceptance-token-0000"
SOURCE_SECRET = "carbon-local-source-secret"
PLAYBACK_SECRET = "carbon-local-playback-secret"
NS = "{urn:mpeg:dash:schema:mpd:2011}"


def make_sample(path, *, size, rate, seconds, audio=False):
    args = [
        "ffmpeg", "-hide_banner", "-v", "error", "-nostdin", "-f", "lavfi",
        "-i", f"testsrc2=size={size}:rate={rate}:duration={seconds}",
    ]
    if audio:
        args += ["-f", "lavfi", "-i", f"sine=frequency=440:sample_rate=48000:duration={seconds}"]
    args += ["-c:v", "mpeg4", "-q:v", "5"]
    if audio:
        args += ["-c:a", "aac", "-shortest"]
    subprocess.run([*args, str(path)], check=True, timeout=30)
    return path.read_bytes()


def make_job(job_id, tier, key, data, **overrides):
    asset_id = "a" * 32
    return {
        "jobId": job_id,
        "assetId": asset_id,
        "tier": tier,
        "sourceKey": key,
        "sourceSize": len(data),
        "sourceEtag": etag(data),
        "outputPrefix": f"dash/{asset_id}/{('b' * 32)}/{tier}/",
        **overrides,
    }


def post(base_url, action, body, token=TOKEN):
    request = urllib.request.Request(
        f"{base_url}{ROUTE}/{action}",
        data=json.dumps(body).encode(),
        headers={"Content-Type": "application/json", "Authorization": f"Bearer {token}"},
        method="POST",
    )
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
    try:
        with opener.open(request, timeout=4) as response:
            return response.status
    except urllib.error.HTTPError as exc:
        return exc.code


class CarbonAcceptance(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="carbon-acceptance-")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.work = self.root / "work"
        self.work.mkdir()

    @contextmanager
    def worker(self, jobs_url, s3_url, name="worker", **overrides):
        env = {
            **os.environ,
            "NO_PROXY": "127.0.0.1,localhost",
            "no_proxy": "127.0.0.1,localhost",
            "ROSALES_BASE_URL": jobs_url,
            "ROSALES_WORKER_TOKEN": TOKEN,
            "R2_ENDPOINT_URL": s3_url,
            "R2_SOURCE_BUCKET": SOURCE_BUCKET,
            "R2_DASH_BUCKET": DASH_BUCKET,
            "R2_SOURCE_ACCESS_KEY_ID": SOURCE_ID,
            "R2_SOURCE_SECRET_ACCESS_KEY": SOURCE_SECRET,
            "R2_PLAYBACK_ACCESS_KEY_ID": PLAYBACK_ID,
            "R2_PLAYBACK_SECRET_ACCESS_KEY": PLAYBACK_SECRET,
            "CARBON_ALLOW_LOCAL_HTTP": "true",
            "CARBON_WORK_DIR": str(self.work),
            "CARBON_MAX_SOURCE_BYTES": str(64 * 1024 * 1024),
            "CARBON_MAX_OUTPUT_BYTES": str(64 * 1024 * 1024),
            "CARBON_MIN_FREE_BYTES": str(1024 * 1024),
            "CARBON_MAX_SOURCE_SECONDS": "60",
            "CARBON_MAX_JOB_SECONDS": "90",
            "CARBON_RENEW_SECONDS": "0.2",
            "CARBON_HTTP_TIMEOUT_SECONDS": "5",
            **overrides,
        }
        logfile = self.root / f"{name}.log"
        with logfile.open("wb") as log:
            process = subprocess.Popen(
                [sys.executable, "-m", "src"], env=env, stdout=log, stderr=subprocess.STDOUT,
                creationflags=subprocess.CREATE_NEW_PROCESS_GROUP if os.name == "nt" else 0,
            )
        try:
            yield process, logfile
        finally:
            if process.poll() is None:
                process.kill()
                process.wait(timeout=10)

    def wait_for_events(self, queue, predicate, logfile, timeout=35):
        events = queue.wait_for(predicate, timeout)
        if not events:
            tail = "\n".join(logfile.read_text(errors="replace").splitlines()[-20:])
            self.fail(f"missing Job API event\n{tail}")
        return events

    def wait_for_cleanup(self, logfile):
        deadline = time.monotonic() + 8
        while list(path for path in self.work.iterdir() if path.is_dir()):
            if time.monotonic() >= deadline:
                self.fail(f"task directory still present\n{logfile.read_text(errors='replace')}")
            time.sleep(0.05)

    def assert_ready(self, job, result, storage, *, audio=False, multi_segment=False, short_edge=None):
        self.assertEqual(result["status"], "ready")
        prefix = job["outputPrefix"]
        manifest_key = f"{prefix}manifest-{job['tier']}.mpd"
        self.assertEqual(result["manifestKey"], manifest_key)
        manifest, content_type = storage.outputs[manifest_key]
        self.assertEqual(content_type, "application/dash+xml")
        mpd = ET.fromstring(manifest)
        self.assertEqual(mpd.tag, NS + "MPD")
        self.assertEqual(mpd.get("type"), "static")
        self.assertFalse(mpd.findall(".//" + NS + "BaseURL"))
        representations = list(mpd.iter(NS + "Representation"))
        self.assertEqual(len(representations), 2 if audio else 1)
        expected_objects = {manifest_key}
        for rep in representations:
            rep_id, codec = rep.attrib["id"], rep.attrib["codecs"]
            video = rep_id == job["tier"]
            if video:
                self.assertTrue(codec.startswith("av01"), codec)
                self.assertEqual(min(int(rep.attrib["width"]), int(rep.attrib["height"])),
                                 short_edge or {"480p": 180, "720p": 720, "1080p": 1080}[job["tier"]])
            else:
                self.assertEqual(rep_id, "audio")
                self.assertEqual(codec.lower(), "opus")
            template = rep.find(NS + "SegmentTemplate")
            self.assertIsNotNone(template)
            init_key = f'{prefix}{template.attrib["initialization"]}'
            init = storage.outputs[init_key][0]
            self.assertIn(b"ftyp", init)
            self.assertIn(b"av01" if video else b"Opus", init)
            expected_objects.add(init_key)
            number = int(template.get("startNumber", "1"))
            starting_number = number
            timeline = template.find(NS + "SegmentTimeline")
            self.assertIsNotNone(timeline)
            if video and multi_segment:
                self.assertEqual(
                    int(timeline[0].attrib["d"]), 6 * int(template.attrib["timescale"]),
                )
            for entry in timeline:
                for _ in range(int(entry.get("r", "0")) + 1):
                    name = template.attrib["media"].replace("$Number$", str(number))
                    self.assertNotIn("$", name)
                    key = f"{prefix}{name}"
                    self.assertIn(b"moof", storage.outputs[key][0])
                    expected_objects.add(key)
                    number += 1
            self.assertGreater(number - starting_number, 1 if video and multi_segment else 0)
        uploaded = [key for key in storage.uploads if key.startswith(prefix)]
        self.assertEqual(uploaded[-1], manifest_key)
        self.assertCountEqual(uploaded, expected_objects)
        self.assertCountEqual(result["objectKeys"], expected_objects)
        self.assertEqual(result["objectKeys"][-1], manifest_key)

    def assert_credentials_redacted(self, logfile):
        log = logfile.read_text(errors="replace")
        for secret in (TOKEN, SOURCE_SECRET, PLAYBACK_SECRET):
            self.assertNotIn(secret, log)
        self.assertNotIn("X-Amz-Signature", log)

    def test_enqueue_during_empty_reply_runs_on_next_start(self):
        data = make_sample(self.root / "wake.mp4", size="320x180", rate=12, seconds=1)
        key = "source/wake-upload"
        storage = S3Fixture()
        storage.sources[key] = data
        queue = JobQueue([], TOKEN)
        job = make_job("wake", "480p", key, data)
        dispatch = queue.dispatch

        def enqueue_after_empty_claim(action, body):
            response = dispatch(action, body)
            if response[0] == 204 and action == "claim" and not queue.jobs:
                queue.enqueue(job)
            return response

        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            # Enqueue after the claim decision but before the worker receives HTTP 204.
            with patch.object(queue, "dispatch", side_effect=enqueue_after_empty_claim) as calls:
                with self.worker(jobs_url, s3_url, "idle") as (first, logfile):
                    self.assertEqual(first.wait(timeout=15), 0, logfile.read_text(errors="replace"))
                calls.assert_called_once_with("claim", {})
            self.assertFalse(storage.downloads)
            self.assertFalse(storage.uploads)
            self.assertIn("wake", queue.jobs)

            with self.worker(jobs_url, s3_url, "woken") as (second, logfile):
                self.assertEqual(second.wait(timeout=30), 0, logfile.read_text(errors="replace"))
                self.wait_for_cleanup(logfile)
            commits = [e for e in queue.events if e["kind"] == "result_committed"]
            self.assertEqual(len(commits), 1)
            self.assert_ready(commits[0]["job"], commits[0]["result"], storage)

    def test_unavailable_claim_api_exits_after_one_request(self):
        queue = JobQueue([], TOKEN)
        storage = S3Fixture()
        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            with patch.object(queue, "dispatch", return_value=(503, {"error": "unavailable"})) as calls:
                with self.worker(jobs_url, s3_url) as (process, logfile):
                    self.assertEqual(process.wait(timeout=15), 1, logfile.read_text(errors="replace"))
                calls.assert_called_once_with("claim", {})
        self.assertFalse(storage.downloads)
        self.assertFalse(storage.uploads)

    def test_claim_requires_separate_source_and_dash_prefixes(self):
        fixture = make_job("prefixes", "480p", "source/上传/画面 01.mp4", b"sample")
        queue = JobQueue([fixture], TOKEN)
        _, claimed = queue.dispatch("claim", {})
        api = JobAPI("https://rosales.example", TOKEN, 1)
        with patch.object(api, "_post", return_value=(200, claimed)):
            self.assertEqual(api.claim().source_key, fixture["sourceKey"])

        for key in ("dash/movie.mp4", "/source/movie.mp4", "source/", "source/file/",
                    "source//file", "source/./file", "source/../file", r"source/dir\file"):
            with self.subTest(sourceKey=key):
                self.assertFalse(JobQueue.valid_fixture({**fixture, "sourceKey": key}))
                with patch.object(api, "_post", return_value=(200, {**claimed, "sourceKey": key})):
                    with self.assertRaisesRegex(APIError, "invalid_claim"):
                        api.claim()

        for base in ("source/480p/", "/dash/480p/", "dash-other/480p/", "dash/../480p/"):
            with self.subTest(outputPrefix=base):
                self.assertFalse(JobQueue.valid_fixture({**fixture, "outputPrefix": base}))
                prefix = f"{base}{claimed['leaseId']}/"
                with patch.object(api, "_post", return_value=(200, {**claimed, "outputPrefix": prefix})):
                    with self.assertRaisesRegex(APIError, "invalid_claim"):
                        api.claim()
        with patch.object(api, "_post", return_value=(200, {**claimed, "outputPrefix": "dash/", "leaseId": "dash"})):
            with self.assertRaisesRegex(APIError, "invalid_claim"):
                api.claim()

    def test_real_dash_audio_silent_high_tiers_and_report_retry(self):
        audio_data = make_sample(self.root / "audio.mp4", size="320x180", rate=12, seconds=7.25, audio=True)
        silent_data = make_sample(self.root / "silent.mp4", size="320x180", rate=12, seconds=1)
        high_data = make_sample(self.root / "high.mp4", size="1920x1080", rate=4, seconds=1, audio=True)
        storage = S3Fixture()
        silent_key = "source/upload-b/无声 01.mp4"
        storage.sources.update({"source/upload-a": audio_data, silent_key: silent_data,
                                "source/upload-c": high_data})
        jobs = [
            make_job("audio", "480p", "source/upload-a", audio_data),
            make_job("silent", "480p", silent_key, silent_data),
            make_job("high-base", "480p", "source/upload-c", high_data),
            make_job("skip", "1080p", "source/upload-a", audio_data),
            make_job("720p", "720p", "source/upload-c", high_data),
            make_job("1080p", "1080p", "source/upload-c", high_data),
        ]
        queue = JobQueue(jobs, TOKEN, fail_results_before_commit=1, fail_results_after_commit=1)
        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            with self.worker(jobs_url, s3_url) as (process, logfile):
                events = self.wait_for_events(
                    queue, lambda records: sum(e["kind"] == "result_committed" for e in records) == len(jobs),
                    logfile, timeout=100,
                )
                self.assertEqual(process.wait(timeout=15), 0, logfile.read_text(errors="replace"))
                self.wait_for_cleanup(logfile)
                self.assert_credentials_redacted(logfile)
        results = {e["job"]["jobId"]: e for e in events if e["kind"] == "result_committed"}
        self.assert_ready(results["audio"]["job"], results["audio"]["result"], storage,
                          audio=True, multi_segment=True)
        self.assert_ready(results["high-base"]["job"], results["high-base"]["result"], storage,
                          audio=True, short_edge=480)
        for job_id in ("silent", "720p", "1080p"):
            self.assert_ready(results[job_id]["job"], results[job_id]["result"], storage)
        skipped = results["skip"]
        self.assertEqual(skipped["result"]["status"], "skipped")
        self.assertEqual(skipped["result"]["reason"], "source_resolution")
        self.assertFalse(any(k.startswith(skipped["job"]["outputPrefix"]) for k in storage.uploads))
        first_attempt = [e["kind"] for e in events if e.get("result", {}).get("jobId") == "audio"]
        self.assertEqual(first_attempt, [
            "result_unavailable", "result_committed", "result_response_lost", "result_replayed",
        ])
        self.assertTrue(all(condition == etag(storage.sources[key]) for key, condition in storage.downloads))
        self.assertCountEqual([key for key, _ in storage.downloads], storage.sources.keys())

    def test_restart_reclaims_and_rejects_old_lease(self):
        data = make_sample(self.root / "sample.mp4", size="320x180", rate=12, seconds=1)
        storage = S3Fixture()
        storage.sources["source/restart-upload"] = data
        storage.allow_get.clear()
        queue = JobQueue([make_job("restart", "480p", "source/restart-upload", data)], TOKEN, lease_seconds=3)
        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            try:
                self.assertEqual(post(jobs_url, "claim", {}, token="wrong"), 403)
                with self.worker(jobs_url, s3_url, "first") as (first, logfile):
                    events = self.wait_for_events(
                        queue, lambda records: any(e["kind"] == "renewed" for e in records), logfile,
                    )
                    self.assertTrue(storage.wait_for_downloads(1))
                    original = next(e["job"] for e in events if e["kind"] == "claimed")
                    first.kill()
                    first.wait(timeout=10)
                    orphaned = {p.name for p in self.work.iterdir() if p.is_dir()}
                    self.assertTrue(orphaned)
                # A dispatcher wakes the Machine when the interrupted lease is eligible again.
                time.sleep(max(0, queue.leases["restart"]["leaseUntil"] - now_ms()) / 1000)
                with self.worker(jobs_url, s3_url, "second") as (_, logfile):
                    events = self.wait_for_events(
                        queue, lambda records: sum(e["kind"] == "claimed" for e in records) == 2,
                        logfile,
                    )
                    claimed = [e["job"] for e in events if e["kind"] == "claimed"]
                    replacement = claimed[1]
                    self.assertEqual(replacement["jobId"], original["jobId"])
                    self.assertNotEqual(replacement["leaseId"], original["leaseId"])
                    self.assertNotEqual(replacement["outputPrefix"], original["outputPrefix"])
                    self.assertFalse(any((self.work / name).exists() for name in orphaned))
                    identity = {"jobId": "restart", "leaseId": original["leaseId"]}
                    self.assertEqual(post(jobs_url, "renew", identity), 409)
                    self.assertEqual(post(jobs_url, "result", {
                        **identity, "status": "failed", "error": {"code": "invalid_video", "retryable": False},
                    }), 409)
                    storage.allow_get.set()
                    events = self.wait_for_events(
                        queue, lambda records: any(e["kind"] == "result_committed" for e in records), logfile,
                    )
                    finished = next(e["result"] for e in events if e["kind"] == "result_committed")
                    self.assert_ready(replacement, finished, storage)
                    self.assertFalse(any(k.startswith(original["outputPrefix"]) for k in storage.uploads))
                    self.wait_for_cleanup(logfile)
            finally:
                storage.allow_get.set()

    def test_lost_lease_terminates_active_ffmpeg(self):
        data = make_sample(self.root / "sample.mp4", size="1280x720", rate=30, seconds=15)
        storage = S3Fixture()
        storage.sources["source/lease-lost-upload"] = data
        queue = JobQueue([make_job("lease-lost", "720p", "source/lease-lost-upload", data)], TOKEN)

        def renewed_during_encode(records):
            return (records and records[-1]["kind"] == "renewed"
                    and any(self.work.glob("job-*/dash/init-720p-*.m4s"))
                    and not storage.uploads)

        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            with self.worker(jobs_url, s3_url) as (_, logfile):
                self.wait_for_events(queue, renewed_during_encode, logfile)
                queue.expire("lease-lost", requeue=False)
                self.wait_for_events(
                    queue, lambda records: any(e["kind"] == "renew_rejected" for e in records), logfile,
                )
                self.wait_for_cleanup(logfile)
                log = [json.loads(line) for line in logfile.read_text().splitlines()]
                self.assertTrue(any(
                    e["stage"] == "encode" and e["outcome"] == "interrupted" and e["code"] == "LeaseLost"
                    for e in log
                ))
                self.assertFalse(storage.uploads)
        self.assertFalse(any(event["kind"].startswith("result") for event in queue.events))

    def test_bad_source_integrity_and_invalid_container(self):
        storage = S3Fixture()
        data = b"this object is neither a video container nor a supported playlist"
        storage.sources.update({"source/bad-etag": data, "source/bad-size": data, "source/invalid": data})
        jobs = [
            make_job("etag", "480p", "source/bad-etag", data, sourceEtag=etag(b"different")),
            make_job("size", "480p", "source/bad-size", data, sourceSize=len(data) + 1),
            make_job("invalid", "480p", "source/invalid", data),
        ]
        queue = JobQueue(jobs, TOKEN)
        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            with self.worker(jobs_url, s3_url) as (_, logfile):
                events = self.wait_for_events(
                    queue, lambda records: sum(e["kind"] == "result_committed" for e in records) == 3, logfile,
                )
                self.wait_for_cleanup(logfile)
        results = {e["job"]["jobId"]: e["result"] for e in events if e["kind"] == "result_committed"}
        for result in results.values():
            self.assertEqual(result["status"], "failed")
            self.assertFalse(result["error"]["retryable"])
        self.assertEqual(results["invalid"]["error"]["code"], "invalid_video")
        self.assertEqual(results["etag"]["error"]["code"], "source_mismatch")
        self.assertEqual(results["size"]["error"]["code"], "source_mismatch")
        self.assertFalse(storage.uploads)

    def test_transient_storage_failure_is_requeued(self):
        data = make_sample(self.root / "sample.mp4", size="320x180", rate=12, seconds=1)
        storage = S3Fixture()
        storage.sources["source/retry-upload"] = data
        storage.fail_get_count = 1
        queue = JobQueue([make_job("network", "480p", "source/retry-upload", data)], TOKEN)
        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            with patch("tests.mock_job_api.now_ms", return_value=now_ms()):
                with self.worker(jobs_url, s3_url, "first-attempt") as (first, logfile):
                    self.assertEqual(first.wait(timeout=15), 0, logfile.read_text(errors="replace"))
            self.assertEqual(len([e for e in queue.events if e["kind"] == "result_committed"]), 1)
            with patch("tests.mock_job_api.now_ms", return_value=queue.queued_after["network"]):
                with self.worker(jobs_url, s3_url, "retry") as (retry, logfile):
                    self.assertEqual(retry.wait(timeout=30), 0, logfile.read_text(errors="replace"))
                    self.wait_for_cleanup(logfile)
        failure, success = [e for e in queue.events if e["kind"] == "result_committed"]
        self.assertEqual(failure["result"]["status"], "failed")
        self.assertEqual(failure["result"]["error"], {"code": "storage_unavailable", "retryable": True})
        self.assertNotEqual(failure["job"]["outputPrefix"], success["job"]["outputPrefix"])
        self.assert_ready(success["job"], success["result"], storage)

    def test_input_disk_output_and_processing_limits(self):
        data = make_sample(self.root / "sample.mp4", size="320x180", rate=12, seconds=1)
        storage = S3Fixture()
        storage.sources["source/limits-upload"] = data
        job = make_job("limits", "480p", "source/limits-upload", data)
        cases = [
            ("CARBON_MAX_SOURCE_BYTES", "1", "source_too_large", False, 0),
            ("CARBON_MAX_SOURCE_SECONDS", "0.01", "source_duration_limit", False, 1),
            ("CARBON_MIN_FREE_BYTES", str(2**63), "disk_space", True, 0),
            ("CARBON_MAX_OUTPUT_BYTES", "1", "output_too_large", False, 1),
            ("CARBON_MAX_JOB_SECONDS", "0.000001", "job_timeout", False, None),
        ]
        with running_server(s3_handler(storage)) as s3_url:
            for variable, value, code, retryable, downloads in cases:
                with self.subTest(limit=variable):
                    initial_downloads = len(storage.downloads)
                    queue = JobQueue([job], TOKEN)
                    with running_server(job_handler(queue)) as jobs_url:
                        with self.worker(jobs_url, s3_url, code, **{variable: value}) as (_, logfile):
                            events = self.wait_for_events(
                                queue, lambda records: any(e["kind"] == "result_committed" for e in records),
                                logfile,
                            )
                            self.wait_for_cleanup(logfile)
                    result = next(e["result"] for e in events if e["kind"] == "result_committed")
                    self.assertEqual(result["status"], "failed")
                    self.assertEqual(result["error"], {"code": code, "retryable": retryable})
                    if downloads is not None:
                        self.assertEqual(len(storage.downloads) - initial_downloads, downloads)
        self.assertFalse(storage.uploads)

    def test_shutdown_signal_stops_claiming_and_cleans_current_job(self):
        data = make_sample(self.root / "sample.mp4", size="320x180", rate=12, seconds=1)
        storage = S3Fixture()
        storage.sources["source/stop-upload"] = data
        storage.allow_get.clear()
        queue = JobQueue([
            make_job("one", "480p", "source/stop-upload", data),
            make_job("two", "480p", "source/stop-upload", data),
        ], TOKEN)
        with running_server(job_handler(queue)) as jobs_url, running_server(s3_handler(storage)) as s3_url:
            try:
                with self.worker(jobs_url, s3_url) as (process, logfile):
                    self.assertTrue(storage.wait_for_downloads(1), logfile.read_text(errors="replace"))
                    if os.name == "nt":
                        process.send_signal(signal.CTRL_BREAK_EVENT)
                    else:
                        process.terminate()
                    storage.allow_get.set()
                    self.assertEqual(process.wait(timeout=20), 0, logfile.read_text(errors="replace"))
                    self.wait_for_cleanup(logfile)
                claimed = [e["job"]["jobId"] for e in queue.events if e["kind"] == "claimed"]
                self.assertEqual(claimed, ["one"])
            finally:
                storage.allow_get.set()


if __name__ == "__main__":
    unittest.main()
