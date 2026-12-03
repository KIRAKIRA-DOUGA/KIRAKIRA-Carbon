FROM mwader/static-ffmpeg:8.1.2 AS ffmpeg

FROM python:3.12.12-slim-bookworm
ENV PYTHONUNBUFFERED=1 PYTHONDONTWRITEBYTECODE=1
WORKDIR /app

COPY --from=ffmpeg /ffmpeg /ffprobe /usr/local/bin/
COPY --from=ffmpeg /doc/ /usr/local/share/doc/ffmpeg/
COPY --from=ffmpeg /versions.json /usr/local/share/doc/ffmpeg/versions.json
COPY requirements.txt ./
RUN python -m pip install --no-cache-dir -r requirements.txt \
    && groupadd --gid 10001 carbon \
    && useradd --uid 10001 --gid 10001 --no-create-home --shell /usr/sbin/nologin carbon \
    && install -d -o 10001 -g 10001 -m 0700 /data/work

COPY src/ ./src/
COPY LICENSE ./
USER 10001:10001
RUN CARBON_SMOKE_DIR=/data/work python -m src.image_smoke

CMD ["python", "-m", "src"]
