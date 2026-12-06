"""Read recent GPU cluster logs of a Carbon container group (container stdout + instance system events).

  python scripts/cluster_logs.py kirakira-carbon-1080p --minutes 30
Uses POST <CARBON_CLUSTER_API_URL>/log-entries (daily query limits apply).
"""
import argparse
import json
import urllib.request
from datetime import datetime, timedelta, timezone
from pathlib import Path


def env(path):
    return {k.strip(): v.strip().strip('"') for k, v in
            (line.split("=", 1) for line in Path(path).read_text().splitlines() if "=" in line and not line.startswith("#"))}


parser = argparse.ArgumentParser()
parser.add_argument("group")
parser.add_argument("--minutes", type=int, default=30)
parser.add_argument("--env", default=".carbon-work/cluster.env")
parser.add_argument("--limit", type=int, default=100)
args = parser.parse_args()
settings = env(args.env)
now = datetime.now(timezone.utc).replace(microsecond=0)
body = {
    "query": f'resource.labels.project_name = "{settings["CARBON_CLUSTER_PROJECT"]}" and resource.labels.container_group_name = "{args.group}"',
    "start_time": (now - timedelta(minutes=args.minutes)).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "end_time": now.strftime("%Y-%m-%dT%H:%M:%SZ"),
    "page_size": args.limit, "sort_order": "asc",
}
request = urllib.request.Request(
    settings["CARBON_CLUSTER_API_URL"].rstrip("/") + "/log-entries",
    data=json.dumps(body).encode(), method="POST",
    headers={settings["CARBON_CLUSTER_API_KEY_HEADER"]: settings["CARBON_CLUSTER_API_KEY"], "Content-Type": "application/json"})
items = json.loads(urllib.request.urlopen(request, timeout=30).read()).get("items", [])
for item in items:
    labels = item.get("resource", {}).get("labels", {})
    text = item.get("text_log") or json.dumps(item.get("json_log"), ensure_ascii=False)
    print(item.get("time", "")[11:19], item.get("resource", {}).get("type", "")[:10], labels.get("instance_id", "")[:8], text)
