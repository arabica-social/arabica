import base64
import json
import os
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path

binary = sys.argv[1]
with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    reader = root / "reader"
    tab = root / "tab"
    reader.write_text("reader-test-password\n")
    tab.write_text("separate-tab-test-password\n")
    with socket.socket() as reservation:
        reservation.bind(("127.0.0.1", 0))
        port = reservation.getsockname()[1]
    env = dict(os.environ, ARABICA_INDEX_LISTEN=f"127.0.0.1:{port}",
               ARABICA_INDEX_DB_PATH=str(root / "state" / "index.db"),
               ARABICA_INDEX_PASSWORD_FILE=str(reader),
               ARABICA_INDEX_TAB_PASSWORD_FILE=str(tab),
               ARABICA_INDEX_TAB_URL="ws://127.0.0.1:1/channel")
    process = subprocess.Popen([binary], env=env)
    try:
        url = f"http://127.0.0.1:{port}"
        token = base64.b64encode(b"arabica:reader-test-password").decode()
        for attempt in range(100):
            if process.poll() is not None:
                raise AssertionError("index exited before readiness")
            try:
                request = urllib.request.Request(url + "/health", headers={"Authorization": "Basic " + token})
                with urllib.request.urlopen(request, timeout=1) as response:
                    assert json.load(response) == {"status": "ok"}
                break
            except urllib.error.URLError:
                time.sleep(0.05)
        else:
            raise AssertionError("index did not become ready")
        for path in ["/health", "/v1/snapshot", "/v1/changes"]:
            try:
                urllib.request.urlopen(url + path, timeout=1)
            except urllib.error.HTTPError as error:
                assert error.code == 401, error.code
            else:
                raise AssertionError("unauthenticated request accepted")
        request = urllib.request.Request(url + "/v1/snapshot", headers={"Authorization": "Basic " + token})
        with urllib.request.urlopen(request, timeout=1) as response:
            assert response.status == 200
            json.load(response)
    finally:
        process.send_signal(signal.SIGTERM)
        assert process.wait(timeout=15) == 0
    with sqlite3.connect(root / "state" / "index.db") as database:
        assert database.execute("PRAGMA integrity_check").fetchone() == ("ok",)
    reader.write_text("")
    failed = subprocess.run([binary], env=env, capture_output=True, timeout=5)
    assert failed.returncode != 0, "empty credential was accepted"
