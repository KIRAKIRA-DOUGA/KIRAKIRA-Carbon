# SPDX-License-Identifier: AGPL-3.0-only
"""Encode and validate a single DASH tier.

Adapted from KIRAKIRA-Rosales scripts/video/dash.py
(https://github.com/KIRAKIRA-DOUGA/KIRAKIRA-Rosales/blob/develop/scripts/video/dash.py).
Carbon adds cancellable subprocesses and local resource limits.
"""
from __future__ import annotations

import json
import math
import os
import re
import subprocess
import tempfile
import time
import xml.etree.ElementTree as ET
from copy import deepcopy
from dataclasses import dataclass
from fractions import Fraction
from pathlib import Path
from typing import Callable

# A source is a single local media object. Disallow playlists and network inputs.
INPUT = ["-protocol_whitelist", "file", "-format_whitelist", "mov,matroska,webm,avi,flv,mpegts,mpeg,ogg"]
SEG_DURATION = 6
HIGH_FPS_THRESHOLD = 32
AUDIO_LOSSLESS_CODECS = {"flac", "alac", "wavpack", "truehd", "mlp", "ape", "tta"}
AUDIO_BITRATE_RANGE = {1: (32, 80), 2: (48, 160)}
NS = "{urn:mpeg:dash:schema:mpd:2011}"
ET.register_namespace("", NS[1:-1])


@dataclass(frozen=True)
class TierProfile:
    name: str
    short_edge: int
    crf: int
    maxrate_kbps: int
    high_fps_maxrate_kbps: int
    preset: int
    max_fps: int
    max_qp: int


TIER_PROFILES = (
    TierProfile("1080p", 1080, 30, 4000, 6000, 6, 60, 48),
    TierProfile("720p", 720, 32, 2000, 3000, 6, 60, 48),
    TierProfile("540p", 540, 33, 1200, 1500, 6, 30, 50),
)
TIER_CONFIG = {profile.name: profile for profile in TIER_PROFILES}
TIERS = frozenset(TIER_CONFIG)
BASE_TIER = TIER_PROFILES[-1].name


def plan_output(tier: str, short: int) -> int | None:
    """Return the output short edge, or None when the tier should be skipped."""
    profile = TIER_CONFIG.get(tier)
    if profile is None:
        raise ValueError("unsupported tier")
    if short >= profile.short_edge:
        return profile.short_edge
    if tier != BASE_TIER:
        next_profile = TIER_PROFILES[TIER_PROFILES.index(profile) + 1]
        # Compare against 1.15 times the next short edge with exact arithmetic.
        if short * 100 < next_profile.short_edge * 115:
            return None
    aligned = short // 8 * 8
    return aligned if aligned >= 8 else max(2, short // 2 * 2)


def display_short_edge(video: dict) -> int:
    sar = Fraction(1)
    value = video.get("sample_aspect_ratio")
    if isinstance(value, str):
        try:
            numerator, denominator = map(int, value.split(":"))
        except ValueError:
            pass
        else:
            if numerator > 0 and denominator > 0:
                sar = Fraction(numerator, denominator)
    return int(min(int(video["width"]) * sar, int(video["height"])))


def scaled_maxrate(profile: TierProfile, out_short: int, fps: float | Fraction) -> int:
    maxrate = profile.high_fps_maxrate_kbps if fps > HIGH_FPS_THRESHOLD else profile.maxrate_kbps
    if out_short < profile.short_edge:
        return max(300, round(maxrate * (out_short / profile.short_edge) ** 2))
    return maxrate


class InvalidVideo(ValueError):
    pass


class VideoDurationLimit(ValueError):
    pass


class ProcessingTimeout(TimeoutError):
    pass


class InvalidOutput(ValueError):
    pass


def _noop() -> None:
    pass


def _run_media(
    args: list[str],
    cwd: Path,
    check: Callable[[], None],
    *,
    capture_output: bool = False,
) -> tuple[int, bytes, bytes]:
    # Spool locally so media processes can write freely and input metadata stays
    # out of worker logs.
    environment = {"PATH": os.environ.get("PATH", os.defpath)}
    if os.name == "nt":
        # Windows side-by-side assemblies need SystemRoot during process creation.
        environment["SystemRoot"] = os.environ["SystemRoot"]
    with tempfile.TemporaryFile(dir=cwd) as output, tempfile.TemporaryFile(dir=cwd) as errors:
        with subprocess.Popen(
            args,
            cwd=cwd,
            stdin=subprocess.DEVNULL,
            stdout=output if capture_output else subprocess.DEVNULL,
            stderr=errors,
            env=environment,
        ) as process:
            try:
                while True:
                    check()
                    if os.fstat(output.fileno()).st_size > 8 * 1024 * 1024:
                        raise InvalidVideo("probe output exceeds limit")
                    if os.fstat(errors.fileno()).st_size > 1024 * 1024:
                        raise InvalidVideo("media diagnostics exceed limit")
                    try:
                        code = process.wait(timeout=0.2)
                        break
                    except subprocess.TimeoutExpired:
                        continue
            finally:
                if process.poll() is None:
                    process.kill()
                    process.wait()
            check()
        output.seek(0)
        errors.seek(0)
        return code, output.read(8 * 1024 * 1024), errors.read(1024 * 1024)


def inspect_source(source: Path, check: Callable[[], None] = _noop) -> tuple[dict, dict | None, float]:
    code, stdout, _ = _run_media(
        ["ffprobe", "-v", "error", *INPUT, "-show_streams", "-show_format", "-of", "json", str(source.resolve())],
        source.parent,
        check,
        capture_output=True,
    )
    if code < 0:
        raise InvalidOutput("ffprobe terminated unexpectedly")
    if code:
        raise InvalidVideo("ffprobe rejected the source")
    try:
        info = json.loads(stdout)
        video = next(
            s for s in info["streams"]
            if s["codec_type"] == "video" and not s.get("disposition", {}).get("attached_pic")
        )
        audio = next((s for s in info["streams"] if s["codec_type"] == "audio"), None)
        duration = float(info["format"]["duration"])
    except (ValueError, TypeError, KeyError, StopIteration):
        raise InvalidVideo("source has no usable video stream or duration") from None
    if not math.isfinite(duration) or duration <= 0:
        raise InvalidVideo("source duration is invalid")
    return video, audio, duration


def is_supported_audio_codec(codec: str) -> bool:
    return codec.startswith("mp4a") or codec.lower() == "opus"


def parse_audio_bitrate_bps(audio: dict) -> int | None:
    values = [audio.get("bit_rate")]
    values.extend(
        value for key, value in (audio.get("tags") or {}).items()
        if key.lower() == "bps" or key.lower().startswith("bps-")
    )
    for value in values:
        try:
            parsed = int(float(value))
        except (TypeError, ValueError, OverflowError):
            continue
        if parsed > 0:
            return parsed
    return None


def select_audio_encoding(audio: dict) -> tuple[int, int]:
    """Use the source channel count and bitrate to select an Opus profile."""
    try:
        raw_channels = int(audio.get("channels") or 0)
    except (TypeError, ValueError):
        raw_channels = 0
    channels = 1 if raw_channels == 1 else 2
    min_kbps, max_kbps = AUDIO_BITRATE_RANGE[channels]
    codec = (audio.get("codec_name") or "").lower()
    if codec in AUDIO_LOSSLESS_CODECS or codec.startswith("pcm_"):
        return channels, max_kbps
    source_bps = parse_audio_bitrate_bps(audio)
    if source_bps is None:
        return channels, max_kbps
    source_kbps = round(source_bps / 1000)
    return channels, min(max_kbps, max(min_kbps, source_kbps))


def normalize_tier_manifest(xml_bytes: bytes, tier: str) -> bytes:
    """Expand segment references and use stable Representation IDs for merging."""
    root = ET.fromstring(xml_bytes)
    for group in root.iter(NS + "AdaptationSet"):
        content_type = group.get("contentType", "")
        group_frame_rate = group.get("frameRate")
        group_template = group.find(NS + "SegmentTemplate")
        for rep in group.findall(NS + "Representation"):
            orig_id = rep.attrib["id"]
            codec = rep.get("codecs", group.get("codecs", ""))
            template = rep.find(NS + "SegmentTemplate")
            if template is None and group_template is not None:
                template = deepcopy(group_template)
                rep.append(template)
            if template is not None:
                for attr in ("initialization", "media"):
                    if attr in template.attrib:
                        template.attrib[attr] = template.attrib[attr].replace("$RepresentationID$", orig_id)
            if content_type == "video" or codec.startswith("av01"):
                rep.attrib["id"] = tier
                if group_frame_rate and "frameRate" not in rep.attrib:
                    rep.attrib["frameRate"] = group_frame_rate
            elif content_type == "audio" or is_supported_audio_codec(codec):
                rep.attrib["id"] = "audio"
        if content_type == "video" and group_frame_rate is not None:
            del group.attrib["frameRate"]
        if group_template is not None:
            group.remove(group_template)
    return ET.tostring(root, encoding="utf-8", xml_declaration=True)


def representation_segments(root: ET.Element):
    """Resolve a static DASH manifest's local initialization and media files."""
    if root.tag != NS + "MPD" or root.get("type", "static") != "static" or root.findall(".//" + NS + "BaseURL"):
        raise InvalidOutput("expected a static DASH manifest with relative paths")
    video_count = 0
    for group in root.iter(NS + "AdaptationSet"):
        for rep in group.findall(NS + "Representation"):
            codec = rep.get("codecs", group.get("codecs", ""))
            if codec.startswith("av01"):
                video_count += 1
            elif not is_supported_audio_codec(codec):
                raise InvalidOutput("unsupported manifest codec")
            template = rep.find(NS + "SegmentTemplate")
            if template is None:
                template = group.find(NS + "SegmentTemplate")
            if template is None or not template.get("media", "").endswith(".m4s"):
                raise InvalidOutput("missing DASH M4S template")

            def filename(pattern: str, number: int, time_value: int) -> str:
                value = pattern.replace("$RepresentationID$", rep.attrib["id"]).replace("$Time$", str(time_value))
                value = value.replace("$Bandwidth$", rep.attrib["bandwidth"])
                value = re.sub(r"\$Number(?:%0(\d{1,2})d)?\$", lambda m: str(number).zfill(int(m[1] or 0)), value)
                if not re.fullmatch(r"[\w-]+\.(?:m4s|mp4)", value, re.ASCII):
                    raise InvalidOutput("invalid segment path")
                return value

            number = int(template.get("startNumber", "1"))
            initialization = filename(template.attrib["initialization"], number, 0)
            segments = []
            timeline = template.find(NS + "SegmentTimeline")
            if timeline is None:
                match = re.fullmatch(r"PT(?:(\d+)H)?(?:(\d+)M)?(?:([\d.]+)S)?", root.get("mediaPresentationDuration", ""))
                if not match:
                    raise InvalidOutput("missing DASH duration")
                seconds = int(match[1] or 0) * 3600 + int(match[2] or 0) * 60 + float(match[3] or 0)
                step = int(template.attrib["duration"])
                if step <= 0:
                    raise InvalidOutput("invalid segment duration")
                runs = [(0, step, math.ceil(seconds * int(template.get("timescale", "1")) / step))]
            else:
                runs = [
                    (int(s.attrib["t"]) if "t" in s.attrib else None, int(s.attrib["d"]), int(s.get("r", "0")) + 1)
                    for s in timeline.findall(NS + "S")
                ]
            time_pos = 0
            if not runs:
                raise InvalidOutput("missing media segments")
            for start, step, count in runs:
                if count < 1 or step < 1:
                    raise InvalidOutput("invalid segment timeline")
                if start is not None:
                    time_pos = start
                for _ in range(count):
                    segments.append(filename(template.attrib["media"], number, time_pos))
                    number += 1
                    time_pos += step
            yield group, rep, template, initialization, segments
    if not video_count:
        raise InvalidOutput("missing AV1 video representation")


def encode_tier(
    source: Path,
    output: Path,
    tier: str,
    *,
    check: Callable[[], None] = _noop,
    timeout_seconds: float | None = None,
    max_duration_seconds: float | None = None,
) -> tuple[str, float | None, set[str]]:
    if tier not in TIER_CONFIG:
        raise ValueError("unsupported tier")
    deadline = None if timeout_seconds is None else time.monotonic() + timeout_seconds

    def check_processing() -> None:
        check()
        if deadline is not None and time.monotonic() >= deadline:
            raise ProcessingTimeout("media processing exceeded its time limit")

    check_processing()
    video, audio, duration = inspect_source(source, check_processing)
    if max_duration_seconds is not None and duration > max_duration_seconds:
        raise VideoDurationLimit("source exceeds duration limit")
    try:
        short = display_short_edge(video)
        source_fps = Fraction(video["avg_frame_rate"]) if video["avg_frame_rate"] != "0/0" else Fraction(30)
    except (ValueError, TypeError, KeyError, ZeroDivisionError):
        raise InvalidVideo("invalid source dimensions or frame rate") from None
    if source_fps <= 0 or short <= 0:
        raise InvalidVideo("invalid source dimensions or frame rate")
    out_short = plan_output(tier, short)
    if out_short is None:
        return "skipped", None, set()

    profile = TIER_CONFIG[tier]
    fps = min(source_fps, profile.max_fps)
    maxrate = scaled_maxrate(profile, out_short, fps)
    display_width = "iw*sar"
    landscape = f"gte({display_width},ih)"
    scale = (
        r"setsar=sar=if(gt(sar\,0)\,sar\,1):max=65535,"
        f"scale='if({landscape},2*round({out_short}*{display_width}/(2*ih)),{out_short})':"
        f"'if({landscape},{out_short},2*round({out_short}*ih/(2*{display_width})))',"
        f"setsar=1,fps={fps},format=yuv420p10le"
    )
    args = [
        "ffmpeg", "-nostdin", "-v", "warning", *INPUT, "-i", str(source.resolve()),
        "-map", f"0:{video['index']}", "-filter:v:0", scale,
        "-crf:v:0", str(profile.crf), "-maxrate:v:0", f"{maxrate}k",
        "-force_key_frames:v:0", f"expr:gte(t,n_forced*{SEG_DURATION})",
        "-c:v", "libsvtav1", "-preset", str(profile.preset),
        "-svtav1-params", f"rc=0:mbr-overshoot-pct=50:tune=0:enable-qm=1:qm-min=8:max-qp={profile.max_qp}",
        "-g", str(max(1, round(float(fps) * SEG_DURATION))),
    ]

    sets = "id=0,streams=v"
    has_audio = tier == BASE_TIER and audio is not None
    if has_audio:
        audio_channels, audio_kbps = select_audio_encoding(audio)
        args += [
            "-map", f"0:{audio['index']}",
            "-c:a", "libopus", "-b:a", f"{audio_kbps}k", "-vbr", "on",
            "-ac", str(audio_channels), "-ar", "48000",
        ]
        sets += " id=1,streams=a"
    else:
        args += ["-an"]

    manifest_path = (output / f"manifest-{tier}.mpd").resolve()
    args += [
        "-f", "dash", "-adaptation_sets", sets, "-seg_duration", str(SEG_DURATION),
        "-use_template", "1", "-use_timeline", "1", "-dash_segment_type", "mp4",
        "-init_seg_name", f"init-{tier}-$RepresentationID$.m4s",
        "-media_seg_name", f"chunk-{tier}-$RepresentationID$-$Number$.m4s",
        str(manifest_path),
    ]

    output.mkdir(parents=True, exist_ok=True)
    code, _, diagnostics = _run_media(args, output, check_processing)
    # The wrapper can log an unsupported SVT option and continue encoding.
    if b"Error parsing option" in diagnostics:
        raise InvalidOutput("FFmpeg rejected an SVT-AV1 option")
    if code < 0:
        raise InvalidOutput("FFmpeg terminated unexpectedly")
    if code:
        raise InvalidVideo("FFmpeg failed to encode the source")

    try:
        normalized = normalize_tier_manifest(manifest_path.read_bytes(), tier)
        representations = list(representation_segments(ET.fromstring(normalized)))
        codecs = {rep.get("id"): rep.get("codecs", group.get("codecs", "")) for group, rep, *_ in representations}
        if (
            len(representations) != (2 if has_audio else 1)
            or not codecs.get(tier, "").startswith("av01")
            or (has_audio and codecs.get("audio") != "opus")
        ):
            raise InvalidOutput("unexpected DASH representations")
        objects = set()
        for _, _, _, initialization, segments in representations:
            objects.add(initialization)
            objects.update(segments)
        for name in objects:
            check_processing()
            if (output / name).stat().st_size <= 0:
                raise InvalidOutput("empty DASH segment")
        manifest_path.write_bytes(normalized)
    except InvalidOutput:
        raise
    except (ET.ParseError, FileNotFoundError, KeyError, OverflowError, ValueError) as exc:
        raise InvalidOutput("missing or invalid DASH output") from exc
    return "ready", duration, objects
