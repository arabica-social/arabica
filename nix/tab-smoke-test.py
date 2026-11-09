import base64
import http.client
import json
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time


def request(port, path, authenticated=False, websocket=False):
    headers = {}
    if authenticated:
        token = base64.b64encode(b"admin:test-password").decode()
        headers["Authorization"] = "Basic " + token
    if websocket:
        headers.update({
            "Connection": "Upgrade",
            "Upgrade": "websocket",
            "Sec-WebSocket-Version": "13",
            "Sec-WebSocket-Key": base64.b64encode(b"0123456789abcdef").decode(),
            "Origin": "https://attacker.example",
        })
    connection = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
    try:
        connection.request("GET", path, headers=headers)
        response = connection.getresponse()
        return response.status, response.read() if response.status != 101 else b""
    finally:
        connection.close()


with tempfile.TemporaryDirectory() as directory:
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    database = str(Path(directory) / "tab.db")
    with open(Path(directory) / "tab.log", "w+") as log:
        process = subprocess.Popen([
            sys.argv[1], "run", "--outbox-only",
            "--bind", f"127.0.0.1:{port}",
            "--db-url", "sqlite://" + database,
        ], cwd=directory, env={**os.environ, "TAB_ADMIN_PASSWORD": "test-password"},
            stdout=log, stderr=subprocess.STDOUT)
        try:
            deadline = time.monotonic() + 20
            while True:
                assert process.poll() is None, "Tab exited before readiness"
                try:
                    status, body = request(port, "/health", authenticated=True)
                    assert status == 200 and json.loads(body) == {"status": "ok"}
                    break
                except (OSError, http.client.HTTPException):
                    if time.monotonic() >= deadline:
                        raise TimeoutError("Tab API did not become ready")
                    time.sleep(0.05)
            assert request(port, "/health")[0] == 401
            assert request(port, "/channel", websocket=True)[0] == 401
            assert request(port, "/channel", authenticated=True, websocket=True)[0] == 101
            print("Tab: authenticated health 200, unauthenticated health/channel 401, authenticated channel 101")
        except BaseException:
            log.seek(0)
            print(log.read(), file=sys.stderr)
            raise
        finally:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
    with sqlite3.connect(database) as connection:
        assert connection.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
    print("Tab SQLite integrity: ok")
