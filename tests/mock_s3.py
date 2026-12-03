"""Small HTTP fixture for Carbon's S3 GetObject and PutObject calls."""

import hashlib
import threading
from http.server import BaseHTTPRequestHandler
from urllib.parse import unquote, urlsplit


SOURCE_BUCKET = "carbon-source-test"
DASH_BUCKET = "carbon-dash-test"
SOURCE_ID = "carbon-test-source"
PLAYBACK_ID = "carbon-test-playback"


def etag(data):
    return f'"{hashlib.md5(data, usedforsecurity=False).hexdigest()}"'


class S3Fixture:
    def __init__(self):
        self.sources = {}
        self.outputs = {}
        self.fail_get_count = 0
        self.downloads = []
        self.uploads = []
        self.changed = threading.Condition()
        self.allow_get = threading.Event()
        self.allow_get.set()

    def wait_for_downloads(self, count, timeout=15):
        with self.changed:
            return self.changed.wait_for(lambda: len(self.downloads) >= count, timeout)


def s3_handler(storage):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_):
            pass

        def handle(self):
            try:
                super().handle()
            except ConnectionError:
                pass

        def coordinates(self):
            path = unquote(urlsplit(self.path).path).lstrip("/")
            bucket, _, key = path.partition("/")
            return bucket, key

        def authenticated(self, access_key):
            return f"Credential={access_key}/" in self.headers.get("Authorization", "")

        def respond(self, status, content=b"", **headers):
            self.send_response(status)
            self.send_header("Content-Length", str(len(content)))
            self.send_header("Connection", "close")
            for key, value in headers.items():
                self.send_header(key.replace("_", "-"), value)
            self.end_headers()
            self.close_connection = True
            if self.command != "HEAD" and content:
                self.wfile.write(content)

        def error(self, status, code):
            self.respond(
                status, f"<Error><Code>{code}</Code></Error>".encode(),
                Content_Type="application/xml",
            )

        def do_GET(self):
            self.read_source()

        def do_HEAD(self):
            self.read_source()

        def read_source(self):
            bucket, key = self.coordinates()
            if bucket != SOURCE_BUCKET or not key.startswith("source/") or not self.authenticated(SOURCE_ID):
                self.error(403, "AccessDenied")
                return
            data = storage.sources.get(key)
            if data is None:
                self.error(404, "NoSuchKey")
                return
            object_etag = etag(data)
            condition = self.headers.get("If-Match")
            if condition is not None and condition != object_etag:
                self.error(412, "PreconditionFailed")
                return
            if self.command == "GET":
                with storage.changed:
                    storage.downloads.append((key, condition))
                    fail = storage.fail_get_count > 0
                    if fail:
                        storage.fail_get_count -= 1
                    storage.changed.notify_all()
                if fail or not storage.allow_get.wait(15):
                    self.error(503, "SlowDown")
                    return
            self.respond(200, data, ETag=object_etag, Content_Type="application/octet-stream")

        def do_PUT(self):
            bucket, key = self.coordinates()
            length = self.headers.get("Content-Length")
            if length is None:
                self.close_connection = True
                self.error(400, "MissingContentLength")
                return
            data = self.rfile.read(int(length))
            if bucket != DASH_BUCKET or not key.startswith("dash/") or not self.authenticated(PLAYBACK_ID):
                self.error(403, "AccessDenied")
                return
            with storage.changed:
                storage.uploads.append(key)
                storage.outputs[key] = (data, self.headers.get("Content-Type"))
            self.respond(200, ETag=etag(data))

    return Handler
