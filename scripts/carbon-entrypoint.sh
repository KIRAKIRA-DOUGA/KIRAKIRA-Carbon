#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-only
# GPU node entrypoint. With CARBON_REQUIRE_NVENC=true the node must pass a real NVENC encode before
# Carbon may claim a job; a broken node exits non-zero instead of falling back to slow CPU encoding.
# When CARBON_NODE_REJECT_URL is set (a node-local metadata endpoint of the GPU cluster that moves the
# instance to another node), it is called first so the scheduler does not retry on the same broken GPU.
set -u
if [ "${CARBON_REQUIRE_NVENC:-false}" = "true" ]; then
	if ! /usr/local/bin/check-nvenc.sh; then
		if [ -n "${CARBON_NODE_REJECT_URL:-}" ]; then
			# Best effort. Moving the instance does not end billing for good: the scheduler still stops
			# the container group once the queue is empty.
			curl -s -m 5 -X POST -H 'Metadata: true' -H 'Content-Type: application/json' \
				--data '{"reason":"carbon: NVENC unavailable on this node"}' \
				"$CARBON_NODE_REJECT_URL" >/dev/null 2>&1 || true
		fi
		exit 3
	fi
	export CARBON_SKIP_STARTUP_PROBE=true
fi
# exec keeps carbon as PID 1 so SIGTERM reaches it directly and FFmpeg is stopped and cleaned up.
exec /usr/local/bin/carbon "$@"
