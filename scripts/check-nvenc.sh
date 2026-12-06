#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# Fast NVENC capability check for GPU cluster nodes. Prints one JSON line per step and exits
# non-zero when the GPU, the encoder or a real two-second AV1 hardware encode is unavailable.
# Usage: check-nvenc.sh [encoder]   (default: $CARBON_VIDEO_ENCODER or av1_nvenc)
set -u
encoder="${1:-${CARBON_VIDEO_ENCODER:-av1_nvenc}}"

fail() {
	printf '{"stage": "startup", "outcome": "failed", "code": "nvenc_unavailable", "step": "%s", "encoder": "%s"}\n' "$1" "$encoder"
	exit 3
}

if ! command -v nvidia-smi >/dev/null 2>&1; then
	fail nvidia_smi_missing
fi
gpu="$(nvidia-smi --query-gpu=name,driver_version,memory.total --format=csv,noheader 2>/dev/null | head -n 1)" || fail nvidia_smi_failed
[ -n "$gpu" ] || fail no_gpu
printf '{"stage": "startup", "outcome": "gpu", "gpu": "%s"}\n' "$(printf '%s' "$gpu" | tr -d '"\\')"

ffmpeg -hide_banner -encoders 2>/dev/null | grep -q " $encoder " || fail encoder_missing

pixel=p010le
case "$encoder" in
hevc_nvenc | h264_nvenc) pixel=yuv420p ;;
esac
if ! timeout 60 ffmpeg -nostdin -hide_banner -loglevel error \
	-f lavfi -i testsrc2=size=1280x720:rate=30 -t 2 \
	-vf "format=$pixel" -c:v "$encoder" -preset p5 -tune hq -rc vbr -cq 30 -b:v 0 \
	-f null - 2>/tmp/nvenc-check.log; then
	sed -n '1,5p' /tmp/nvenc-check.log >&2
	fail test_encode_failed
fi
printf '{"stage": "startup", "outcome": "nvenc_ready", "encoder": "%s"}\n' "$encoder"
