# SPDX-License-Identifier: AGPL-3.0-only
"""Build-time verification of the pinned FFmpeg and the actual encoder options."""
from __future__ import annotations

import os
import subprocess
import tempfile
from pathlib import Path
from xml.etree import ElementTree as ET

from .media import BASE_TIER, NS, TIER_PROFILES, encode_tier, representation_segments


def make_sample(path: Path, size: str, seconds: int, audio: bool) -> None:
    args = [
        "ffmpeg", "-nostdin", "-v", "error",
        "-f", "lavfi", "-i", f"testsrc2=size={size}:rate=12",
    ]
    if audio:
        args += ["-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000", "-c:a", "aac"]
    subprocess.run([*args, "-t", str(seconds), "-c:v", "mpeg4", str(path)], check=True)


def main() -> None:
    encoders = subprocess.check_output(["ffmpeg", "-hide_banner", "-encoders"], text=True)
    if not all(name in encoders for name in ("libsvtav1", "libopus")):
        raise RuntimeError("FFmpeg is missing libsvtav1 or libopus")
    # Windows' app sandbox prefixes can exceed FFmpeg's path handling limit.
    # Keep this under the configured worker scratch directory when provided.
    scratch = Path(os.getenv("CARBON_SMOKE_DIR", ".")).resolve()
    scratch.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=scratch) as directory:
        root = Path(directory)
        base = root / "base.mp4"
        hd = root / "hd.mp4"
        base_short = 480
        high_short = TIER_PROFILES[0].short_edge
        make_sample(base, f"640x{base_short}", 7, audio=True)
        make_sample(hd, f"{high_short * 16 // 9}x{high_short}", 1, audio=False)
        for profile in reversed(TIER_PROFILES):
            tier = profile.name
            source = base if tier == BASE_TIER else hd
            output = root / tier
            status, duration, objects = encode_tier(source, output, tier, timeout_seconds=180)
            manifest = output / f"manifest-{tier}.mpd"
            representations = list(representation_segments(ET.parse(manifest).getroot()))
            if status != "ready" or not duration or not objects:
                raise RuntimeError(f"{tier} sample produced no DASH output")
            if tier == BASE_TIER:
                if not any(item[1].get("codecs") == "opus" for item in representations):
                    raise RuntimeError(f"{tier} sample lacks the encoded Opus track")
                _, video, template, _, segments = next(item for item in representations if item[1].get("id") == tier)
                if min(int(video.attrib["width"]), int(video.attrib["height"])) != base_short:
                    raise RuntimeError(f"{tier} sample did not retain its short edge")
                first_segment = template.find(f"{NS}SegmentTimeline/{NS}S")
                if (
                    len(segments) != 2
                    or first_segment is None
                    or int(first_segment.attrib["d"]) != 6 * int(template.attrib["timescale"])
                ):
                    raise RuntimeError("7-second sample lacks the expected six-second cut")
            print(f"{tier}: {len(representations)} DASH representations, {len(objects)} verified segment files")


if __name__ == "__main__":
    main()
