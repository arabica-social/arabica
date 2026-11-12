"""Build and smoke-test an isolated backfill stack; removes only its test volumes."""
import argparse
import base64
import json
import os
from pathlib import Path
import secrets
import socket
import sqlite3
import subprocess
import tempfile
import time
import urllib.error
import urllib.request


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--no-build", action="store_true")
    args = parser.parse_args()
    root = Path(__file__).resolve().parent.parent
    project = "arabica-backfill-test-" + secrets.token_hex(4)
    command = ["docker", "compose", "-p", project, "-f", str(root / "deploy/compose.backfill.yaml")]
    with tempfile.TemporaryDirectory(prefix=project) as temporary:
        directory = Path(temporary)
        passwords = {name: secrets.token_hex(32) for name in ("tab", "reader")}
        for name, value in passwords.items():
            path = directory / name
            path.write_text(value + "\n")
            path.chmod(0o444)
        with socket.socket() as listener:
            listener.bind(("127.0.0.1", 0))
            port = listener.getsockname()[1]
        env = {**os.environ, "TAB_ADMIN_PASSWORD_FILE": str(directory / "tab"),
               "ARABICA_INDEX_PASSWORD_FILE": str(directory / "reader"),
               "ARABICA_INDEX_HOST_PORT": str(port)}

        def compose(*arguments, check=True):
            result = subprocess.run([*command, *arguments], cwd=root, env=env,
                                    text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
            if check and result.returncode:
                raise AssertionError(result.stdout)
            return result

        def request(path, password=None):
            headers = {}
            if password is not None:
                token = base64.b64encode(("arabica:" + password).encode()).decode()
                headers["Authorization"] = "Basic " + token
            try:
                with urllib.request.urlopen(urllib.request.Request(
                        f"http://127.0.0.1:{port}" + path, headers=headers), timeout=2) as response:
                    return response.status, json.load(response)
            except urllib.error.HTTPError as error:
                return error.code, None

        def ready():
            deadline = time.monotonic() + 30
            while time.monotonic() < deadline:
                try:
                    assert request("/health", passwords["reader"]) == (200, {"status": "ok"})
                    return
                except (OSError, AssertionError):
                    time.sleep(0.1)
            raise AssertionError("Index did not become ready")

        try:
            compose("config", "--quiet")
            if not args.no_build:
                print(compose("build").stdout)
            compose("up", "-d", "--no-build")
            ready()
            assert request("/health")[0] == 401
            assert request("/health", passwords["tab"])[0] == 401
            assert request("/v1/stats", passwords["reader"])[0] == 200
            status, snapshot = request("/v1/snapshot", passwords["reader"])
            assert status == 200 and snapshot["cursor"]
            for service in ("tab", "arabica-index"):
                assert compose("exec", "-T", service, "id", "-u").stdout.strip() == "10001"
                compose("exec", "-T", service, "sh", "-c", "printf retained > /data/smoke-marker")
            tab_id = compose("ps", "-q", "tab").stdout.strip()
            bindings = json.loads(subprocess.check_output([
                "docker", "inspect", "--format", "{{json .HostConfig.PortBindings}}", tab_id], text=True))
            assert not bindings, bindings
            compose("stop")
            for service, database in (("tab", "tab.db"), ("arabica-index", "index.db")):
                container = compose("ps", "-a", "-q", service).stdout.strip()
                destination = directory / (service + ".db")
                subprocess.run(["docker", "cp", container + ":/data/" + database, str(destination)],
                               check=True, stdout=subprocess.DEVNULL)
                with sqlite3.connect(destination) as database_connection:
                    assert database_connection.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
            compose("down")
            compose("up", "-d", "--no-build")
            ready()
            for service in ("tab", "arabica-index"):
                assert compose("exec", "-T", service, "cat", "/data/smoke-marker").stdout == "retained"
            assert request("/v1/changes?cursor=" + snapshot["cursor"], passwords["reader"])[0] == 200
            (directory / "tab").chmod(0o644)
            (directory / "tab").write_text("\n")
            failure = compose("run", "--rm", "--no-deps", "tab", "tab", "--version", check=False)
            assert failure.returncode != 0 and "must not be empty" in failure.stdout
            (directory / "tab").write_text(passwords["reader"] + "\n")
            failure = compose("run", "--rm", "--no-deps", "arabica-index", check=False)
            assert failure.returncode != 0 and "must be different" in failure.stdout
            (directory / "tab").write_text(passwords["tab"] + "\n")
            (directory / "reader").chmod(0o644)
            (directory / "reader").write_bytes(passwords["tab"].encode() + b"\r\n")
            failure = compose("run", "--rm", "--no-deps", "arabica-index", check=False)
            assert failure.returncode != 0 and "LF line endings" in failure.stdout
            (directory / "tab").write_bytes(passwords["tab"].encode() + b"\r\n")
            failure = compose("run", "--rm", "--no-deps", "tab", "tab", "--version", check=False)
            assert failure.returncode != 0 and "LF line endings" in failure.stdout
            print("PASS: config/startup, reader auth, non-root, Tab unpublished, SQLite integrity,")
            print("      stop/down/up volume + cursor persistence, empty/equal secrets fail closed")
        except BaseException:
            print(compose("logs", "--tail", "60", check=False).stdout)
            raise
        finally:
            compose("down", "--volumes", "--remove-orphans")


if __name__ == "__main__":
    main()
