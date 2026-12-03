from __future__ import annotations

import signal
import threading

from .api import APIError
from .config import ConfigError, Settings
from .worker import Worker, log


def main() -> int:
    stop = threading.Event()

    def stop_worker(*_):
        stop.set()

    for name in ("SIGINT", "SIGTERM", "SIGBREAK"):
        if hasattr(signal, name):
            signal.signal(getattr(signal, name), stop_worker)
    try:
        Worker(Settings.from_env(), stop).run()
    except (ConfigError, APIError) as error:
        log("worker", "failed", code=str(error))
        return 1
    except Exception as error:
        log("worker", "failed", code=type(error).__name__)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
