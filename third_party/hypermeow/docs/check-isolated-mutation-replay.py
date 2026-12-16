"""Exercise all five receipts across a process restart with a fresh, disconnected Go server."""
import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import secrets
import socket
import subprocess
import tempfile
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen
from uuid import uuid4

COMMANDS = {
    "delete-newsletter": {"id": "123@newsletter"},
    "del-collection": {"collectionIds": ["fixture"]},
    "add-product": {"product": {"name": "fixture", "image_urls": ["https://mmg.whatsapp.net/fixture"]}},
    "edit-product": {"productId": "p", "product": {"name": "fixture", "is_hidden": True,
                                                  "image_urls": ["https://mmg.whatsapp.net/fixture"]}},
    "del-products": {"productIds": ["p"]},
}


def call(url, method, expected, body=None, headers=None):
    data = json.dumps(body).encode() if body is not None else None
    request = Request(url, data=data, method=method, headers=headers or {})
    try:
        response = urlopen(request, timeout=5)
    except HTTPError as err:
        response = err
    with response:
        if response.status != expected:
            raise RuntimeError(f"{method} expected {expected}, got {response.status}")
        return json.load(response), response.headers


@contextmanager
def process_server(executable, directory, env, base):
    proc = subprocess.Popen([executable], cwd=directory, env=env,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        wait_ready(base, lambda: proc.poll() is not None)
        yield base
    finally:
        proc.kill()
        proc.wait(timeout=15)


def wait_ready(base, exited):
    for _ in range(100):
        if exited():
            raise RuntimeError("isolated server exited before readiness")
        try:
            with urlopen(base + "/readyz", timeout=1) as result:
                if result.status == 200:
                    return
        except (URLError, OSError):
            time.sleep(0.1)
    raise RuntimeError("isolated server did not become ready")


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True, timeout=30).strip()


@contextmanager
def image_server(image, platform, network, volume, secret):
    container = docker(
        "run", "-d", "--pull=never", "--platform", platform, "--network", network,
        "-p", "127.0.0.1::21466", "-v", volume + ":/data",
        "-e", "PORT=21466", "-e", "SECRET_KEY=" + secret,
        "-e", "AUTO_RESTORE_SESSIONS=false", "-e", "ENABLE_MANAGER=false", image,
    )
    try:
        base = "http://" + docker("port", container, "21466/tcp")
        wait_ready(base, lambda: docker("inspect", "-f", "{{.State.Running}}", container) != "true")
        yield base
    finally:
        docker("rm", "-f", container)


def check_image(image, secret):
    fixture = "parity-replay-" + uuid4().hex
    platform = docker("image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", image)
    docker("network", "create", fixture)
    try:
        docker("volume", "create", fixture)
        try:
            check_replay(lambda: image_server(image, platform, fixture, fixture, secret), secret)
        finally:
            docker("volume", "rm", fixture)
    finally:
        docker("network", "rm", fixture)


def check_process(checkout, secret):
    with tempfile.TemporaryDirectory() as directory:
        executable = Path(directory) / ("server.exe" if os.name == "nt" else "server")
        subprocess.run(["go", "build", "-o", executable, "./cmd/server"], cwd=checkout, check=True)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        base = f"http://127.0.0.1:{port}"
        env = {k: os.environ[k] for k in ("SystemRoot", "TEMP", "TMP", "PATH") if k in os.environ}
        env.update(PORT=str(port), SECRET_KEY=secret, DATA_DIR=str(Path(directory) / "data"),
                   AUTO_RESTORE_SESSIONS="false", ENABLE_MANAGER="false")
        check_replay(lambda: process_server(executable, directory, env, base), secret)


def check_replay(start, secret):
    original = {}
    with start() as base:
        session = base + "/api/fixture/"
        auth, _ = call(session + secret + "/generate-token", "POST", 201)
        other, _ = call(base + "/api/other/" + secret + "/generate-token", "POST", 201)
        headers = {"Authorization": "Bearer " + auth["token"], "Content-Type": "application/json"}
        other_headers = {"Authorization": "Bearer " + other["token"]}
        for command, body in COMMANDS.items():
            call(session + command, "POST", 400, body, headers)
            result, _ = call(session + command, "POST", 404, body, {**headers, "Idempotency-Key": command})
            if result.get("status") != "disconnected":
                raise RuntimeError(f"{command}: expected disconnected session")
            original[command] = result
    with start() as base:
        session = base + "/api/fixture/"
        for command, body in COMMANDS.items():
            keyed = {**headers, "Idempotency-Key": command}
            lookup = "newsletter-admin-result" if command == "delete-newsletter" else "catalog-write-result"
            stored, _ = call(session + lookup, "GET", 200, headers=keyed)
            result, replay = call(session + command, "POST", 404, body, keyed)
            if (replay.get("Idempotency-Replayed") != "true" or stored.get("httpStatus") != 404
                    or stored.get("response") != original[command] or result != original[command]):
                raise RuntimeError(f"{command}: original receipt was not recovered")
            call(session + command, "POST", 409, {}, keyed)
            other_keyed = {**other_headers, "Idempotency-Key": command}
            call(session + lookup, "GET", 401, headers=other_keyed)
            call(base + "/api/other/" + lookup, "GET", 404, headers=other_keyed)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("server_checkout", type=Path, nargs="?")
    source.add_argument("--image", help="locally available OCI image pinned by digest")
    args = parser.parse_args()
    secret = secrets.token_hex(16)
    if args.image:
        if not re.fullmatch(r"[^\s@]+@sha256:[0-9a-f]{64}", args.image):
            parser.error("--image must end in an immutable @sha256 digest")
        check_image(args.image, secret)
    else:
        check_process(args.server_checkout, secret)
    print("Five disconnected commands retained their original receipts after restart, rejected changes and isolated sessions.")


if __name__ == "__main__":
    main()
