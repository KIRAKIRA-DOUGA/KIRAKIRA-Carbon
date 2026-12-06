FROM mwader/static-ffmpeg:8.1.2 AS ffmpeg

FROM golang:1.27.4-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/carbon ./cmd/carbon \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/carbon-smoke ./cmd/carbon-smoke

FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 carbon \
    && useradd --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin carbon \
    && install -d -o 10001 -g 10001 -m 0700 /data/work
WORKDIR /app

COPY --from=ffmpeg /ffmpeg /ffprobe /usr/local/bin/
COPY --from=ffmpeg /doc/ /usr/local/share/doc/ffmpeg/
COPY --from=ffmpeg /versions.json /usr/local/share/doc/ffmpeg/versions.json
COPY --from=build /out/carbon /out/carbon-smoke /usr/local/bin/
COPY LICENSE ./
USER 10001:10001
RUN CARBON_SMOKE_DIR=/data/work carbon-smoke

CMD ["carbon"]
