"""Real end-to-end test: frontend API path -> R2 multipart upload -> Rosales -> Carbon on the GPU cluster -> R2 DASH.

Uses the same HTTP calls as Cerasus' composables/api/Video/R2Upload.ts (login, /video/asset/upload,
/video/asset/:id/part, PUT to the presigned R2 URL, /video/asset/:id/complete) through the local Nuxt dev
proxy. It then polls the GPU cluster API (read-only) and the job records (MongoDB via SSH) until every tier finishes,
verifies the AV1 DASH objects on R2 and Rosales' merged master MPD, and writes a benchmark CSV/JSON.
Billable seconds are measured from the cluster instance list (only "running" instances are billed, per second).
No secrets are printed.

  python scripts/e2e.py --video sample.mp4 --usd-cny 7.1 [--sigterm-after 20]
"""
from __future__ import annotations

import argparse
import csv
import hashlib
import json
import ssl
import subprocess
import sys
import tempfile
import time
import urllib.request
import xml.etree.ElementTree as ET
from datetime import datetime, timezone
from http.cookiejar import CookieJar
from pathlib import Path

import boto3
from botocore.config import Config

TIERS = ("540p", "720p", "1080p")
NS = "{urn:mpeg:dash:schema:mpd:2011}"


def env_file(path: str) -> dict[str, str]:
    values = {}
    for line in Path(path).read_text(encoding="utf-8").splitlines():
        if "=" in line and not line.lstrip().startswith("#"):
            key, value = line.split("=", 1)
            values[key.strip()] = value.strip().strip('"')
    return values


class Frontend:
    def __init__(self, base: str):
        self.base = base.rstrip("/") + "/"
        context = ssl.create_default_context()
        context.check_hostname = False  # local Nuxt dev server certificate
        context.verify_mode = ssl.CERT_NONE
        self.opener = urllib.request.build_opener(
            urllib.request.HTTPCookieProcessor(CookieJar()), urllib.request.HTTPSHandler(context=context),
            urllib.request.ProxyHandler({}),
        )

    def post(self, path: str, body: dict) -> dict:
        request = urllib.request.Request(self.base + path, data=json.dumps(body).encode(), method="POST",
                                         headers={"Content-Type": "application/json"})
        with self.opener.open(request, timeout=60) as response:
            return json.loads(response.read() or b"{}")


class Cluster:
    def __init__(self, settings: dict, prefix: str):
        self.key = settings["CARBON_CLUSTER_API_KEY"]
        self.header = settings["CARBON_CLUSTER_API_KEY_HEADER"]
        self.org = settings["CARBON_CLUSTER_API_URL"].rstrip("/")
        self.groups = f"{self.org}/projects/{settings['CARBON_CLUSTER_PROJECT']}/containers"
        self.prefix = prefix

    def get(self, url: str) -> dict:
        request = urllib.request.Request(url, headers={self.header: self.key})
        with urllib.request.urlopen(request, timeout=30) as response:
            return json.loads(response.read())

    def instances(self, tier: str) -> list[dict]:
        return self.get(f"{self.groups}/{self.prefix}-{tier}/instances").get("instances", [])

    def group(self, tier: str) -> dict:
        return self.get(f"{self.groups}/{self.prefix}-{tier}")

    def stop(self, tier: str) -> None:
        request = urllib.request.Request(f"{self.groups}/{self.prefix}-{tier}/stop", method="POST",
                                         headers={self.header: self.key})
        urllib.request.urlopen(request, timeout=30).close()

    def price_range(self, tier: str, priority: str) -> tuple[float, float]:
        """Live price bounds (USD/h) of the GPU classes configured on the group, read on the test day."""
        configured = set(self.group(tier)["container"]["resources"]["gpu_classes"])
        prices = [float(p["price"]) for item in self.get(f"{self.org}/gpu-classes")["items"] if item["id"] in configured
                  for p in item["prices"] if p["priority"] == priority]
        return min(prices), max(prices)


def mongo(ssh: str, expression: str):
    script = (
        "set -e; C=kirakira-rosales-infra-mongodb-1; "
        "U=$(docker inspect $C --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^MONGO_INITDB_ROOT_USERNAME=//p'); "
        "W=$(docker inspect $C --format '{{range .Config.Env}}{{println .}}{{end}}' | sed -n 's/^MONGO_INITDB_ROOT_PASSWORD=//p'); "
        "docker exec $C mongosh --quiet -u \"$U\" -p \"$W\" --authenticationDatabase admin kirakira-mongodb --eval "
        f"'EJSON.stringify({expression})'\n"
    )
    output = subprocess.run(["ssh", "-o", "BatchMode=yes", ssh, "bash -s"], input=script.encode(),
                            capture_output=True, timeout=60, check=True).stdout
    return json.loads(output.decode().strip().splitlines()[-1])


def upload(frontend: Frontend, video: Path) -> str:
    size = video.stat().st_size
    target = frontend.post("video/asset/upload", {"kind": "video", "size": size})
    assert target.get("success") and target.get("provider") == "r2", target.get("message")
    asset_id, upload_id, part_size = target["assetId"], target["uploadId"], target["partSize"]
    parts = []
    with video.open("rb") as file:
        for number in range(1, target["partCount"] + 1):
            chunk = file.read(part_size)
            signed = frontend.post(f"video/asset/{asset_id}/part", {"uploadId": upload_id, "partNumber": number})
            assert signed.get("success"), signed.get("message")
            put = urllib.request.Request(signed["uploadUrl"], data=chunk, method="PUT")
            with urllib.request.urlopen(put, timeout=600) as response:
                parts.append({"partNumber": number, "etag": response.headers["ETag"].strip('"')})
    done = frontend.post(f"video/asset/{asset_id}/complete", {"uploadId": upload_id, "size": size, "parts": parts})
    assert done.get("success") and done.get("queued"), done.get("message")
    return asset_id


def probe(path: Path) -> dict:
    out = subprocess.run(["ffprobe", "-v", "error", "-show_entries", "format=duration:stream=codec_name,width,height,avg_frame_rate",
                          "-of", "json", str(path)], capture_output=True, text=True, check=True).stdout
    return json.loads(out)


def verify_r2(r2, dash_bucket: str, jobs: list[dict], asset: dict) -> list[str]:
    problems = []
    for job in jobs:
        if job["state"] != "ready":
            continue
        manifest = r2.get_object(Bucket=dash_bucket, Key=job["manifestKey"])["Body"].read()
        root = ET.fromstring(manifest)
        codecs = [rep.get("codecs", "") for rep in root.iter(NS + "Representation")]
        if not any(codec.startswith("av01") for codec in codecs):
            problems.append(f"{job['tier']}: no av01 Representation ({codecs})")
        for key in job["objectKeys"]:
            head = r2.head_object(Bucket=dash_bucket, Key=key)
            if head["ContentLength"] <= 0:
                problems.append(f"{key}: empty")
        media = next(key for key in job["objectKeys"] if key.endswith("-0.mp4"))
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "media.mp4"
            path.write_bytes(r2.get_object(Bucket=dash_bucket, Key=media)["Body"].read())
            stream = probe(path)["streams"][0]
            job["output"] = {"codec": stream["codec_name"], "width": stream["width"], "height": stream["height"],
                             "fps": stream["avg_frame_rate"], "bytes": path.stat().st_size}
            if stream["codec_name"] != "av1":
                problems.append(f"{media}: codec {stream['codec_name']}")
    published = asset.get("publishedManifestKey")
    if not published:
        problems.append("no published master MPD")
    else:
        master = ET.fromstring(r2.get_object(Bucket=dash_bucket, Key=published)["Body"].read())
        ids = sorted(rep.get("id") for rep in master.iter(NS + "Representation"))
        expected = sorted([job["tier"] for job in jobs if job["state"] == "ready"] + ["audio"])
        if ids != expected and ids != sorted(set(expected) - {"audio"}):
            problems.append(f"master MPD Representations {ids}, expected {expected}")
    return problems


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--video", required=True, type=Path)
    parser.add_argument("--frontend", default="https://localhost:3000/api/indev/")
    parser.add_argument("--email", default="uid1@kirakira.test")
    parser.add_argument("--password", default="uid1-test-password")
    parser.add_argument("--cluster-env", default=".carbon-work/cluster.env")
    parser.add_argument("--r2-env", default=".env.deploy.local", help="R2 parent key, used only to verify outputs")
    parser.add_argument("--carbon-env", default=".env")
    parser.add_argument("--ssh", default="root@60.204.172.164")
    parser.add_argument("--prefix", default="kirakira-carbon")
    parser.add_argument("--priority", default="batch")
    parser.add_argument("--usd-cny", type=float, required=True, help="USD->CNY rate on the test day")
    parser.add_argument("--timeout", type=float, default=3600)
    parser.add_argument("--sigterm-after", type=float, default=0,
                        help="stop the 1080p group this many seconds into its lease (interruption test)")
    parser.add_argument("--out", default=".carbon-work/benchmark")
    args = parser.parse_args()
    cluster = Cluster(env_file(args.cluster_env), args.prefix)
    frontend = Frontend(args.frontend)
    source = probe(args.video)
    source_seconds = float(source["format"]["duration"])
    video_stream = next(s for s in source["streams"] if s.get("width"))

    login = frontend.post("user/login", {"email": args.email, "passwordHash": hashlib.sha256(args.password.encode()).hexdigest()})
    assert login.get("success"), login.get("message")
    started = time.time()
    asset_id = upload(frontend, args.video)
    print(json.dumps({"step": "uploaded", "assetId": asset_id, "seconds": round(time.time() - started, 1)}), flush=True)

    running_since: dict[str, float] = {}
    billable = {tier: 0.0 for tier in TIERS}
    first_running: dict[str, float] = {}
    leases: dict[str, set] = {tier: set() for tier in TIERS}
    sigterm = None
    jobs: list[dict] = []
    deadline = time.time() + args.timeout
    while time.time() < deadline:
        now = time.time()
        for tier in TIERS:
            running = [i for i in cluster.instances(tier) if i["state"] == "running"]
            if running and tier not in running_since:
                running_since[tier] = now
                first_running.setdefault(tier, now)
            elif not running and tier in running_since:
                billable[tier] += now - running_since.pop(tier)
        jobs = mongo(args.ssh, f'db.getCollection("video-asset-jobs").find({{assetId:"{asset_id}"}},'
                               '{_id:0,tier:1,state:1,attempts:1,leaseId:1,startedAt:1,updatedAt:1,durationMs:1,'
                               'manifestKey:1,objectKeys:1,outputPrefix:1,error:1}).toArray()')
        for job in jobs:
            if job.get("leaseId"):
                leases[job["tier"]].add(job["leaseId"])
        states = {job["tier"]: job["state"] for job in jobs}
        print(json.dumps({"t": round(now - started), "jobs": states, "running": sorted(running_since)}), flush=True)
        hd = next((job for job in jobs if job["tier"] == "1080p"), None)
        if args.sigterm_after and sigterm is None and hd and hd["state"] == "processing" \
                and now * 1000 - hd["startedAt"] > args.sigterm_after * 1000:
            cluster.stop("1080p")  # the cluster sends SIGTERM to the container while it encodes
            sigterm = {"leaseId": hd["leaseId"], "at": round(now - started)}
            print(json.dumps({"step": "sigterm", **sigterm}), flush=True)
        if jobs and all(job["state"] in ("ready", "skipped") for job in jobs) and not running_since:
            break
        if any(job["state"] == "failed" and (job.get("attempts") or 0) >= 3 for job in jobs):
            break
        time.sleep(10)

    asset = mongo(args.ssh, f'db.getCollection("video-assets").findOne({{assetId:"{asset_id}"}},'
                            '{_id:0,state:1,publishedManifestKey:1,manifestRevision:1,tiers:1})')
    r2_parent, carbon = env_file(args.r2_env), env_file(args.carbon_env)
    r2 = boto3.client("s3", endpoint_url=carbon["R2_ENDPOINT_URL"], region_name="auto",
                      aws_access_key_id=r2_parent["VIDEO_R2_ACCESS_KEY_ID"],
                      aws_secret_access_key=r2_parent["VIDEO_R2_SECRET_ACCESS_KEY"],
                      config=Config(signature_version="s3v4"))
    problems = verify_r2(r2, carbon["R2_DASH_BUCKET"], jobs, asset)
    if sigterm:
        hd = next(job for job in jobs if job["tier"] == "1080p")
        stale = r2.list_objects_v2(Bucket=carbon["R2_DASH_BUCKET"],
                                   Prefix=hd["outputPrefix"].rsplit("/", 2)[0] + "/" + sigterm["leaseId"] + "/").get("KeyCount", 0)
        sigterm.update({"finalLeaseId": hd.get("leaseId"), "attempts": hd.get("attempts"), "staleLeaseObjects": stale,
                        "staleLeaseCommitted": hd.get("leaseId") == sigterm["leaseId"]})
        if sigterm["staleLeaseCommitted"]:
            problems.append("interrupted lease committed the result")

    rows = []
    for job in jobs:
        tier = job["tier"]
        low, high = cluster.price_range(tier, args.priority)
        seconds = billable[tier]
        cost_low, cost_high = seconds / 3600 * low * args.usd_cny, seconds / 3600 * high * args.usd_cny
        rows.append({
            "tier": tier, "state": job["state"], "attempts": job.get("attempts"),
            "source": f"{video_stream['width']}x{video_stream['height']}@{video_stream['avg_frame_rate']}",
            "output": json.dumps(job.get("output", {})),
            "source_seconds": round(source_seconds, 2),
            "lease_wall_seconds": round((job.get("updatedAt", 0) - job.get("startedAt", 0)) / 1000, 1),
            "billable_seconds": round(seconds, 1),
            "realtime_factor": round(source_seconds / seconds, 2) if seconds else None,
            "price_usd_hour_min": low, "price_usd_hour_max": high, "usd_cny_rate": args.usd_cny,
            "cost_cny_min": round(cost_low, 5), "cost_cny_max": round(cost_high, 5),
            "cost_cny_per_source_minute_max": round(cost_high / (source_seconds / 60), 5),
        })
    final = {tier: cluster.group(tier)["current_state"]["status"] for tier in TIERS}
    instances = {tier: len(cluster.instances(tier)) for tier in TIERS}
    result = {"assetId": asset_id, "assetState": asset.get("state"), "manifestRevision": asset.get("manifestRevision"),
              "publishedManifestKey": asset.get("publishedManifestKey"), "rows": rows, "sigterm": sigterm,
              "leasesSeen": {k: len(v) for k, v in leases.items()}, "groupsAtEnd": final, "instancesAtEnd": instances,
              "problems": problems}
    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)
    stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
    (out / f"e2e-{stamp}.json").write_text(json.dumps(result, indent=2), encoding="utf-8")
    with (out / f"e2e-{stamp}.csv").open("w", newline="", encoding="utf-8") as file:
        writer = csv.DictWriter(file, fieldnames=list(rows[0]))
        writer.writeheader()
        writer.writerows(rows)
    print(json.dumps(result, indent=2))
    return 0 if not problems and jobs and all(job["state"] in ("ready", "skipped") for job in jobs) else 1


if __name__ == "__main__":
    sys.exit(main())
