import base64
import http.client
import json
import os
from pathlib import Path
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request


def free_port():
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        return listener.getsockname()[1]


def request(port, path, password=None):
    headers = {}
    if password:
        headers["Authorization"] = "Basic " + base64.b64encode(
            ("arabica:" + password).encode()).decode()
    return urllib.request.urlopen(urllib.request.Request(
        f"http://127.0.0.1:{port}{path}", headers=headers), timeout=1)


with tempfile.TemporaryDirectory() as directory:
    root = Path(directory)
    tab_port, index_port = free_port(), free_port()
    while index_port == tab_port:
        index_port = free_port()
    env = dict(os.environ, ARABICA_BACKFILL_STATE_DIR=directory,
               ARABICA_BACKFILL_TAB_PORT=str(tab_port),
               ARABICA_BACKFILL_INDEX_PORT=str(index_port),
               TAB_JETSTREAM_URL="http://127.0.0.1:1",
               TAB_LIGHT_RAIL_URL="http://127.0.0.1:1",
               TAB_WEBHOOK_URL="http://127.0.0.1:1/old-webhook",
               TAB_OUTBOX_ONLY="true", TAB_SIGNAL_COLLECTION="org.example.other")
    with (root / "test.log").open("w+") as log:
        def start():
            return subprocess.Popen([sys.argv[1]], env=env, stdout=log,
                                    stderr=subprocess.STDOUT)

        def ready(process):
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                assert process.poll() is None, "stack exited before readiness"
                try:
                    password = (root / "reader-password").read_text().strip()
                    with request(index_port, "/health", password) as response:
                        assert json.load(response) == {"status": "ok"}
                    with request(index_port, "/v1/snapshot", password) as response:
                        assert response.status == 200
                    with socket.create_connection(("127.0.0.1", tab_port), timeout=1):
                        pass
                    log.flush()
                    text = (root / "test.log").read_text()
                    if "starting jetstream consumer" not in text:
                        time.sleep(0.05)
                        continue
                    tab_password = (root / "tab-password").read_text().strip()
                    token = base64.b64encode(("admin:" + tab_password).encode()).decode()
                    websocket = http.client.HTTPConnection("127.0.0.1", tab_port, timeout=1)
                    try:
                        websocket.request("GET", "/channel", headers={
                            "Authorization": "Basic " + token,
                            "Connection": "Upgrade", "Upgrade": "websocket",
                            "Sec-WebSocket-Version": "13",
                            "Sec-WebSocket-Key": base64.b64encode(b"0123456789abcdef").decode(),
                        })
                        assert websocket.getresponse().status == 101, "TAB is not in WebSocket mode"
                    finally:
                        websocket.close()
                    return
                except (OSError, urllib.error.URLError):
                    time.sleep(0.05)
            raise AssertionError("stack readiness timed out")

        process = start()
        try:
            ready(process)
            passwords = [(root / name).read_bytes() for name in
                         ["reader-password", "tab-password"]]
            assert passwords[0] != passwords[1]
            assert (root / "reader-password").stat().st_mode & 0o077 == 0
            try:
                request(index_port, "/health")
                raise AssertionError("unauthenticated health accepted")
            except urllib.error.HTTPError as error:
                assert error.code == 401
            duplicate = subprocess.run([sys.argv[1]], env=env, capture_output=True, timeout=5)
            assert duplicate.returncode != 0
            assert b"already running" in duplicate.stderr
            process.send_signal(signal.SIGTERM)
            assert process.wait(timeout=40) == 143
            for port in [tab_port, index_port]:
                try:
                    with socket.create_connection(("127.0.0.1", port), timeout=1):
                        raise AssertionError("service survived shutdown")
                except ConnectionRefusedError:
                    pass
            for name in ["tab.db", "index.db"]:
                with sqlite3.connect(root / name) as db:
                    assert db.execute("PRAGMA integrity_check").fetchone() == ("ok",)
            process = start()
            ready(process)
            assert [(root / name).read_bytes() for name in
                    ["reader-password", "tab-password"]] == passwords
            process.send_signal(signal.SIGINT)
            assert process.wait(timeout=40) == 130
            with socket.socket() as blocker:
                blocker.bind(("127.0.0.1", tab_port))
                blocker.listen()
                failed = subprocess.run([sys.argv[1]], env=env, capture_output=True, timeout=40)
                assert failed.returncode != 0
                assert b"stopping the stack" in failed.stderr
            try:
                with socket.create_connection(("127.0.0.1", index_port), timeout=1):
                    raise AssertionError("reader survived TAB failure")
            except ConnectionRefusedError:
                pass
            (root / "reader-password").write_text("")
            failed = subprocess.run([sys.argv[1]], env=env, capture_output=True, timeout=5)
            assert failed.returncode != 0 and b"Empty credential" in failed.stderr
            (root / "reader-password").write_bytes(passwords[1].rstrip(b"\n") + b"\r\n")
            failed = subprocess.run([sys.argv[1]], env=env, capture_output=True, timeout=5)
            assert failed.returncode != 0 and b"LF line endings" in failed.stderr
            (root / "reader-password").write_bytes(passwords[0])
            (root / "index.db").unlink()
            failed = subprocess.run([sys.argv[1]], env=env, capture_output=True, timeout=5)
            assert failed.returncode != 0 and b"index.db is missing" in failed.stderr
            print("Backfill: authenticated API, private separate secrets, lock, restart persistence, SIGTERM/SIGINT cleanup, empty credentials and missing-index refusal passed")
        except BaseException:
            log.flush()
            log.seek(0)
            print(log.read(), file=sys.stderr)
            raise
        finally:
            if process.poll() is None:
                process.terminate()
                process.wait(timeout=40)
