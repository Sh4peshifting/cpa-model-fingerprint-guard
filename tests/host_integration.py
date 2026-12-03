"""Run the real CLIProxyAPI plugin ABI against two loopback-only Kimi fixtures."""
import argparse
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
import hashlib
from http.client import HTTPConnection
from http.cookies import SimpleCookie
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import re
import shutil
import socket
import subprocess
import tempfile
import threading
import time
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen
from uuid import uuid4
from zipfile import ZipFile


MANAGEMENT_KEY = "fixture-management-only"
CLIENT_KEY = "fixture-client-only"
PLUGIN_ID = "model-fingerprint-guard"
API = "/v0/management/" + PLUGIN_ID
RESOURCE = "/v0/resource/plugins/" + PLUGIN_ID
MODEL = "kimi-k3"


class Upstream(BaseHTTPRequestHandler):
    calls = []
    failures = set()
    sse_faults = set()
    challenge_barrier = None
    full_samples = False
    store_assets = {}

    def do_GET(self):
        asset = self.store_assets.get(self.path)
        if asset is None:
            self.send_error(404)
            return
        data, content_type = asset
        self.send_response(200)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        auth = self.headers.get("Authorization", "")
        probe = any(len(str(item.get("content", ""))) > 80 for item in body.get("messages", []))
        model = body.get("model")
        self.calls.append((auth, model, probe))
        barrier = self.challenge_barrier
        if probe and barrier is not None:
            barrier.wait()
        if body.get("stream") and auth in self.sse_faults:
            events = [
                'data: {"id":"chatcmpl-fixture","object":"chat.completion.chunk","created":1,"model":"k3","choices":[{"index":0,"delta":{"content":"sample"},"finish_reason":null}]}\n\n',
                'event: error\ndata: {"type":"error","error":{"code":"server_is_overloaded","message":"Our servers are currently overloaded. Please try again later."}}\n\n',
                'data: [DONE]\n\n',
            ]
            data = "".join(events).encode()
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.send_header("Content-Length", str(len(data)))
            self.end_headers()
            self.wfile.write(data)
            return
        if auth in self.failures:
            status = 503
            result = {"error": {"code": "server_is_overloaded", "message": "Our servers are currently overloaded. Please try again later."}}
        else:
            status = 200
            reply = ", ".join(str(1 + i * 7 % 150 + i % 2 * 200) for i in range(300)) if probe and self.full_samples else "1, 2"
            result = {
                "id": "chatcmpl-fixture", "object": "chat.completion", "created": 1,
                "model": model,
                "choices": [{"index": 0, "message": {"role": "assistant", "content": reply}, "finish_reason": "stop"}],
                "usage": {"prompt_tokens": 2, "completion_tokens": 2, "total_tokens": 4},
            }
        data = json.dumps(result).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def log_message(self, _format, *_args):
        pass


def available_port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def request(base, path, method="GET", payload=None, key=MANAGEMENT_KEY):
    headers = {"Authorization": f"Bearer {key}"} if key else {}
    data = None
    if payload is not None:
        data = json.dumps(payload).encode()
        headers["Content-Type"] = "application/json"
    req = Request(base + path, data=data, headers=headers, method=method)
    try:
        with urlopen(req, timeout=8) as response:
            return response.status, response.read()
    except HTTPError as response:
        return response.code, response.read()


def wait_for(fn, timeout=16):
    until = time.monotonic() + timeout
    while time.monotonic() < until:
        try:
            result = fn()
            if result:
                return result
        except (URLError, TimeoutError, ConnectionError):
            pass
        time.sleep(0.2)
    raise AssertionError("Timed out waiting for the pinned host")


@contextmanager
def run_host(binary, directory, container_image=None):
    logfile = directory / "host.log"
    config = directory / "config" / "host.yaml"
    args = ["-config", str(config), "-local-model"]
    proxy = {"HTTP_PROXY": "http://127.0.0.1:1", "HTTPS_PROXY": "http://127.0.0.1:1",
             "NO_PROXY": "127.0.0.1,localhost", "http_proxy": "http://127.0.0.1:1",
             "https_proxy": "http://127.0.0.1:1", "no_proxy": "127.0.0.1,localhost",
             "ALL_PROXY": "", "all_proxy": ""}
    command = [binary, *args]
    env = {name: os.environ[name] for name in ("PATH", "SYSTEMROOT", "WINDIR") if name in os.environ}
    env.update(proxy)
    if container_image:
        container = f"mfg-test-{uuid4().hex}"
        command = ["docker", "run", "--rm", "--name", container, "--network", "host",
                   "--user", f"{os.getuid()}:{os.getgid()}",
                   "--workdir", str(directory), "--mount", f"type=bind,src={binary},dst=/fixture-cpa,readonly"]
        for name in ("config", "auth", "plugins", "state"):
            path = directory / name
            command.extend(["--mount", f"type=bind,src={path},dst={path}"])
        for name, value in proxy.items():
            command.extend(["--env", f"{name}={value}"])
        command.extend([container_image, "/fixture-cpa", *args])
        env = None

    with logfile.open("w+") as log:
        process = subprocess.Popen(command, cwd=directory, env=env, stdout=log, stderr=log)
        try:
            yield
        except BaseException:
            log.seek(0)
            print("\n".join(line for line in log.read().splitlines() if "/state" not in line)[-10000:])
            raise
        finally:
            if container_image and process.poll() is None:
                subprocess.run(["docker", "stop", "--time", "10", container], capture_output=True, timeout=15)
            if process.poll() is None:
                process.terminate()
            try:
                process.wait(15)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(5)


@contextmanager
def run_access_proxy(origin_port):
    """Require a browser session cookie before forwarding the login request."""
    class AccessProxy(BaseHTTPRequestHandler):
        def do_GET(self):
            self.forward()

        def do_POST(self):
            self.forward()

        def forward(self):
            if self.path == API + "/state" or self.path.startswith("/v0/management/auth-files?"):
                cookie = SimpleCookie(self.headers.get("Cookie", "")).get("CF_Authorization")
                if not cookie or cookie.value != "fixture-access-session":
                    self.send_response(302)
                    self.send_header("Location", "/access/login")
                    self.end_headers()
                    return
            connection = HTTPConnection("127.0.0.1", origin_port, timeout=8)
            try:
                headers = {name: self.headers[name] for name in ("Authorization", "Content-Type") if name in self.headers}
                body = self.rfile.read(int(self.headers.get("Content-Length", 0))) if self.command == "POST" else None
                connection.request(self.command, self.path, body=body, headers=headers)
                response = connection.getresponse()
                body = response.read()
                self.send_response(response.status)
                for name in ("Content-Type", "Content-Security-Policy", "Cache-Control", "Referrer-Policy", "X-Content-Type-Options"):
                    if (value := response.getheader(name)) is not None:
                        self.send_header(name, value)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            finally:
                connection.close()

        def log_message(self, _format, *_args):
            pass

    with ThreadingHTTPServer(("127.0.0.1", 0), AccessProxy) as proxy:
        thread = threading.Thread(target=proxy.serve_forever, daemon=True)
        thread.start()
        try:
            yield f"http://127.0.0.1:{proxy.server_port}"
        finally:
            proxy.shutdown()
            thread.join(timeout=5)


def get_state(base):
    code, body = request(base, API + "/state")
    if code == 200:
        return json.loads(body)
    return None


def plugin_info(base):
    code, body = request(base, "/v0/management/plugins")
    if code == 200:
        return next((item for item in json.loads(body)["plugins"] if item["id"] == PLUGIN_ID), None)
    return None


def store_fixture(archive, upstream_port):
    name = archive.name
    match = re.fullmatch(r"model-fingerprint-guard_(\d+\.\d+\.\d+)_linux_amd64\.zip", name)
    if match is None:
        raise ValueError(f"Expected a versioned Linux amd64 release ZIP: {name}")
    package = archive.read_bytes()
    checksum = hashlib.sha256(package).hexdigest()
    checksums = archive.with_name("checksums.txt").read_text().splitlines()
    assert f"{checksum}  {name}" in checksums, f"Missing or incorrect checksum for {name}"
    version = match[1]
    entry = json.loads((Path(__file__).resolve().parents[1] / "docs" / "plugin-store-entry.json").read_text())
    origin = f"http://127.0.0.1:{upstream_port}"
    entry.update(version=version, install={"type": "direct", "artifacts": [{
        "goos": "linux", "goarch": "amd64", "url": f"{origin}/{name}", "sha256": checksum,
    }]})
    Upstream.store_assets = {
        "/registry.json": (json.dumps({"schema_version": 2, "plugins": [entry]}).encode(), "application/json"),
        f"/{name}": (package, "application/zip"),
    }
    return origin + "/registry.json", version


def install_store_package(base, directory, archive, source, version):
    store = "/v8/management/plugins/store"
    wait_for(lambda: request(base, "/v0/management/plugins")[0] == 200)
    assert not list((directory / "plugins").rglob("*.so")), "Fixture already contains a plugin library"
    source_id = "source-" + hashlib.sha256(source.encode()).hexdigest()[:12]
    code, body = request(base, f"{store}/{PLUGIN_ID}/install?source={source_id}", "POST", {"version": version})
    assert code == 200, (code, body)
    installed = json.loads(body)
    assert installed["status"] == "installed" and installed["source_id"] == source_id and installed["version"] == version, installed
    path = directory / "plugins" / "linux" / "amd64" / f"{PLUGIN_ID}-v{version}.so"
    with ZipFile(archive) as package:
        assert path.read_bytes() == package.read(f"{PLUGIN_ID}.so"), "Installed library differs from the release archive"


def test_live_plugin_config(base, isolated_id):
    path = "/v8/management/config/plugins/configs/model-fingerprint-guard"
    before = get_state(base)

    def apply(changes, expected, probeable):
        code, body = request(base, path)
        assert code == 200, (code, body)
        # The configuration sheet saves a replacement of this plugin's object.
        config = {key: value for key, value in {**json.loads(body), **changes}.items() if value is not None}
        code, body = request(base, path, "PUT", config)
        assert code == 200, (code, body)

        def matching_state():
            state = get_state(base)
            if (state and state["runtime_settings"] == expected and len(state["auths"]) == 2
                    and all(auth["probeable"] == probeable for auth in state["auths"])):
                return state

        state = wait_for(matching_state)
        assert state["revision"] == before["revision"]
        assert any(auth["id"] == isolated_id and auth["isolated"] for auth in state["auths"])
        assert state["history"]
        assert state["reference"]["auto_update"] == expected["reference_auto_update"]

    changed = dict(native_diagnostics=False, reference_auto_update=True, reference_refresh_interval="5m0s")
    apply({"native-diagnostics": False, "reference-auto-update": "true", "reference-refresh-interval": "5m"}, changed, False)
    apply({"reference-refresh-interval": "5s"}, {**changed, "config_rejected": True}, False)
    apply({"native-diagnostics": True, "reference-auto-update": "false", "reference-refresh-interval": None},
          before["runtime_settings"], True)


def main():
    args = argparse.ArgumentParser()
    args.add_argument("--host", type=Path, required=True)
    plugin = args.add_mutually_exclusive_group(required=True)
    plugin.add_argument("--plugin", type=Path, help="load an unpacked plugin library")
    plugin.add_argument("--store-package", type=Path, help="install a release ZIP via the host's plugin store")
    args.add_argument("--browser-test", action="store_true")
    args.add_argument("--container-image", help="run and recreate the pinned host in a Linux Docker image")
    opts = args.parse_args()
    host = opts.host.resolve()
    with tempfile.TemporaryDirectory(prefix="mfg-host-") as temp, ThreadingHTTPServer(("127.0.0.1", 0), Upstream) as upstream:
        tmp = Path(temp)
        for name in ("config", "auth", "plugins", "state"):
            (tmp / name).mkdir()
        if opts.plugin:
            shutil.copy(opts.plugin, tmp / "plugins" / opts.plugin.name)
        th = threading.Thread(target=upstream.serve_forever, daemon=True)
        th.start()
        try:
            test_host(host, tmp, upstream.server_port, opts.browser_test, opts.store_package, opts.container_image)
        finally:
            upstream.shutdown()
            th.join(timeout=5)


def test_host(host, tmp, upstream_port, browser_test, archive, container_image):
    host_port = available_port()
    base = f"http://127.0.0.1:{host_port}"
    expires = (datetime.now(timezone.utc) + timedelta(days=8)).isoformat()
    for id, priority in (("a", 20), ("b", 10)):
        (tmp / "auth" / f"fixture-{id}.json").write_text(json.dumps({
            "type": "kimi", "access_token": f"fixture-upstream-{id}", "refresh_token": f"fixture-refresh-{id}",
            "email": f"fixture-{id}@invalid", "expired": expires, "priority": priority,
            "base_url": f"http://127.0.0.1:{upstream_port}",
            "note": "fixture private note",
        }))
    store_source, store_version = store_fixture(archive, upstream_port) if archive else (None, None)
    store_config = ""
    if store_source:
        # Allow HTTP only for this loopback fixture, with no store credentials.
        store_config = f"""  store-sources: ["{store_source}"]
  store-auth:
    - match: "http://127.0.0.1:{upstream_port}/"
      apply-to: [registry, artifact]
      type: none
      allow-insecure: true
"""
    (tmp / "config" / "host.yaml").write_text(f"""
config-version: 8
server:
  host: 127.0.0.1
  port: {host_port}
management:
  allow-remote: false
  secret-key: {MANAGEMENT_KEY}
  disable-control-panel: true
access:
  api-keys: [{CLIENT_KEY}]
oauth:
  auth-dir: "{(tmp / "auth").as_posix()}"
routing:
  retry:
    request-retry: 0
plugins:
  enabled: true
  dir: "{(tmp / "plugins").as_posix()}"
{store_config}  configs:
    model-fingerprint-guard:
      enabled: true
      native-diagnostics: true
      reference-auto-update: false
      state-dir: "{(tmp / "state").as_posix()}"
      settings:
        enabled: true
        default:
          idle: false
          model: {MODEL}
          expected: {MODEL}
        scan_seconds: 3600
        parallel_challenges: true
        min_probability: 1
        retry_seconds: 30
        jitter_seconds: 0
""")
    with run_host(host, tmp, container_image):
        if archive:
            install_store_package(base, tmp, archive, store_source, store_version)
        initial = wait_for(lambda: next((s for s in [get_state(base)] if s and len(s["auths"]) == 2), None))
        assert plugin_info(base)["registered"], plugin_info(base)
        auths = {a["name"]: a for a in initial["auths"]}
        a, b = auths["fixture-a.json"]["id"], auths["fixture-b.json"]["id"]
        assert all(x["probeable"] for x in auths.values()), initial
        assert request(base, API + "/state", key=None)[0] in {401, 403}
        assert request(base, API + "/state", "POST", {}, key=None)[0] in {401, 403}
        assert request(base, API + "/state", "POST", {"auth": {"page_size": 101}})[0] == 400
        code, body = request(base, API + "/state", "POST", {
            "auth": {"page": 2, "page_size": 1, "provider": "kimi"},
            "history": {"page_size": 1}, "selected_ids": [a, b, "missing-auth"],
        })
        assert code == 200, body
        paged = json.loads(body)
        assert [auth["id"] for auth in paged["auths"]] == [b], paged
        assert paged["auth_page"]["pages"] == 2 and paged["auth_page"]["matching_ids"] == [a, b], paged
        assert paged["valid_selected_ids"] == [a, b] and paged["overview"]["total"] == 2, paged
        assert request(base, API + "/action", "POST", {"action": "isolate", "ids": [a]}, key="wrong")[0] in {401, 403}
        page_status, page = request(base, RESOURCE + "/index.html", key=None)
        assert page_status == 200 and "模型指纹守卫".encode() in page, (page_status, page[:100])
        assert request(base, RESOURCE + "/app.js", key=None)[0] == 200
        plugins_status, plugins = request(base, "/v0/management/plugins")
        assert plugins_status == 200 and RESOURCE.encode() in plugins
        metadata = next(plugin for plugin in json.loads(plugins)["plugins"] if plugin["id"] == PLUGIN_ID)
        fields = {field["name"]: field for field in metadata["config_fields"]}
        assert fields["native-diagnostics"]["type"] == "boolean"
        assert fields["reference-auto-update"]["enum_values"] == ["true", "false"]
        assert fields["reference-refresh-interval"]["default"] == "24h"
        assert [menu["path"] for menu in metadata["menus"]] == [RESOURCE + "/index.html"], metadata["menus"]
        assert metadata["metadata"]["author"] == "Sh4peshifting"
        assert metadata["metadata"]["github_repository"] == "https://github.com/Sh4peshifting/cpa-model-fingerprint-guard"
        serialized = json.dumps(initial)
        assert all(secret not in serialized for secret in ["fixture-upstream", "fixture-refresh", "fixture private note", MANAGEMENT_KEY])
        revision = initial["revision"]
        assert request(base, API + "/settings", "PUT", {"revision": revision, "settings": {"scan_seconds": 0}})[0] == 400
        assert request(base, API + "/auth-settings", "PUT", {"revision": revision, "auths": {a: {"idle": False}}})[0] == 200

        # The host may persist inference verification on the first business success.
        # Let the watcher publish that new credential snapshot before probing.
        assert call_business(base)[0] == 200
        time.sleep(1.5)
        before_probe = wait_for(lambda: next((item for item in get_state(base)["auths"]
                                             if item["id"] == a and item.get("last_business") and not item.get("active")), None))
        Upstream.calls.clear()
        barrier = threading.Barrier(3, timeout=5)
        Upstream.challenge_barrier = barrier
        code, body = request(base, API + "/action", "POST", {"action": "check", "ids": [a]})
        assert code == 200 and json.loads(body)["results"][a] == "", (code, body)
        try:
            after_probe = wait_for(lambda: next((s for s in [get_state(base)] if s and s["history"]), None))
        except AssertionError:
            current = get_state(base)
            print("probe diagnostics", current and current["auths"], Upstream.calls)
            raise
        finally:
            Upstream.challenge_barrier = None
        assert not barrier.broken, "CPA did not issue all three challenges in parallel"
        assert after_probe["history"][0]["result"]["status"] == "inconclusive", after_probe["history"][0]
        assert next(x for x in after_probe["auths"] if x["id"] == a)["last_business"] == before_probe["last_business"]
        assert len(Upstream.calls) == 3 and all(auth == "Bearer fixture-upstream-a" and model == "k3" and probe
                                               for auth, model, probe in Upstream.calls), Upstream.calls

        Upstream.full_samples = True
        code, body = request(base, API + "/action", "POST", {"action": "check", "ids": [a]})
        assert code == 200 and json.loads(body)["results"][a] == "", (code, body)
        wait_for(lambda: len(get_state(base)["history"]) >= 2)
        Upstream.full_samples = False
        inspected = get_state(base)["history"][0]["result"]
        assert inspected["status"] == "inconclusive" and inspected["detected"] and inspected["probability"] < 1, inspected
        assert len(inspected["samples"]) == 3 and all(s["accepted"] for s in inspected["samples"]), inspected

        Upstream.failures.add("Bearer fixture-upstream-a")
        call_business(base)
        isolated = wait_for(lambda: next((s for s in [get_state(base)] if s and any(
            x["id"] == a and x["isolated"] for x in s["auths"])), None))
        assert not next(x for x in isolated["auths"] if x["id"] == b)["isolated"]
        assert next(x for x in isolated["auths"] if x["id"] == a).get("last_business")
        call_count = len(Upstream.calls)
        assert call_business(base)[0] == 200
        assert any(auth == "Bearer fixture-upstream-b" and not probe for auth, _, probe in Upstream.calls[call_count:])
        def pending_during_cooldown():
            auth = next(x for x in get_state(base)["auths"] if x["id"] == a)
            next_probe = auth.get("next_probe")
            if not auth["running"] and next_probe and datetime.fromisoformat(next_probe) > datetime.now(timezone.utc):
                return auth
            return None
        cooling = wait_for(pending_during_cooldown)
        # Usage can reach the plugin before the native cooldown is visible.
        # At most the initial round can reach the upstream before cooldown.
        probes_before_wait = sum(auth == "Bearer fixture-upstream-a" and probe for auth, _, probe in Upstream.calls[call_count:])
        assert cooling["pending"] == "error" and cooling["retries"] == int(probes_before_wait > 0), cooling
        assert probes_before_wait <= 3, Upstream.calls[call_count:]
        time.sleep(1.1)
        assert sum(auth == "Bearer fixture-upstream-a" and probe for auth, _, probe in Upstream.calls[call_count:]) == probes_before_wait
        code, raw = request(base, "/v0/management/auth-files?page=1&page_size=300")
        assert code == 200, raw
        native_cooling = [x["id"] for x in json.loads(raw)["files"]
                          if any(r["remaining_seconds"] > 0 for r in x["cooldowns"])]
        code, raw = request(base, API + "/state", "POST", {
            "auth": {"status": "cooling"}, "native_cooling_ids": native_cooling,
        })
        assert code == 200 and set(x["id"] for x in json.loads(raw)["auths"]) == set(native_cooling), raw
        code, body = request(base, API + "/action", "POST", {"action": "cancel", "ids": [a]})
        assert code == 200 and json.loads(body)["results"][a] == "", (code, body)
        cancelled = next(x for x in get_state(base)["auths"] if x["id"] == a)
        assert not cancelled["isolated"] and not cancelled.get("pending") and not cancelled["can_cancel"], cancelled
        code, body = request(base, API + "/action", "POST", {"action": "cancel", "ids": [a]})
        assert code == 200 and json.loads(body)["results"][a] == "该认证没有可取消的检测任务", (code, body)
        code, body = request(base, API + "/action", "POST", {"action": "isolate", "ids": [a]})
        assert code == 200 and json.loads(body)["results"][a] == "", (code, body)
        test_live_plugin_config(base, a)

    # Start with an already scheduled gateway recheck so the browser can cancel
    # it without waiting for CPA's native cooldown and the short retries.
    state_file = tmp / "state" / "state.json"
    fixture = json.loads(state_file.read_text())
    fixture["auths"][a].update(
        trigger=cooling["trigger"], pending="gateway_recheck",
        due=(datetime.now(timezone.utc) + timedelta(hours=1)).isoformat(),
    )
    state_file.write_text(json.dumps(fixture))
    with run_host(host, tmp, container_image):
        def scheduled_gateway():
            state = get_state(base)
            return state and next((x for x in state["auths"] if x["id"] == a and x.get("pending") == "gateway_recheck"), None)

        assert wait_for(scheduled_gateway)["can_cancel"]
        if browser_test:
            script = Path(__file__).with_name("browser.mjs")
            with run_access_proxy(host_port) as access_base:
                subprocess.run(["node", str(script), base, access_base], check=True, timeout=55)
        else:
            code, body = request(base, API + "/action", "POST", {"action": "cancel", "ids": [a]})
            assert code == 200 and json.loads(body)["results"][a] == "", (code, body)
        before_restart = get_state(base)
        held = next(x for x in before_restart["auths"] if x["id"] == a)
        assert held["isolated"] and held["held"] and held["cancelled_recheck"] == "gateway_recheck", held
        assert not any(held.get(field) for field in ("pending", "running", "can_cancel", "next_probe", "next_recheck")), held
    with run_host(host, tmp, container_image):
        restored = wait_for(lambda: next((s for s in [get_state(base)] if s and len(s["auths"]) == 2), None))
        assert plugin_info(base)["registered"], plugin_info(base)
        assert restored["history"] and restored["history"] == before_restart["history"], "Plugin history did not survive restart"
        assert restored["revision"] == before_restart["revision"], "Plugin configuration did not survive restart"
        held = next(x for x in restored["auths"] if x["id"] == a)
        assert held["isolated"] and held["cancelled_recheck"] == "gateway_recheck" and not held.get("next_probe"), held
        assert call_business(base)[0] == 200
        assert Upstream.calls[-1][0] == "Bearer fixture-upstream-b"
        Upstream.sse_faults.add("Bearer fixture-upstream-b")
        status, stream = call_business(base, stream=True)
        assert status == 200, (status, stream[:120])
        assert b"server_is_overloaded" in stream, stream[:500]
        sse = wait_for(lambda: next((item for item in get_state(base)["auths"]
                                     if item["id"] == b and item["isolated"]), None))
        # Newer Kimi executors can publish a redacted 502 usage failure ahead of
        # the client-facing SSE frame. Both must isolate the selected credential.
        trigger = sse["trigger"]
        assert (trigger.get("error_code") == "server_is_overloaded"
                or (trigger["reason"] == "http_status" and trigger.get("http_status") == 502)), sse
        code, body = request(base, API + "/action", "POST", {"action": "release", "ids": [a]})
        assert code == 200 and json.loads(body)["results"][a] == "", (code, body)
        test_inventory_changes(base, upstream_port)
    if archive:
        print(f"Store: {archive.name} installed and registered, management resources and hot reconfiguration passed")
    if container_image:
        print("Docker: recreated containers discovered the installed plugin and restored configuration, history, and isolation")
    print("Pinned CLIProxyAPI: plugin ABI, pinned challenges, HTTP 503 cooldown, gateway recheck cancellation and restart, and SSE isolation passed")


def test_inventory_changes(base, upstream_port):
    auth_files = "/v0/management/auth-files"
    expires = (datetime.now(timezone.utc) + timedelta(days=8)).isoformat()
    for name, disabled in (("new", False), ("reenabled", True)):
        filename = f"fixture-{name}.json"
        token = f"fixture-upstream-{name}"
        status, data = request(base, auth_files + "?name=" + filename, "POST", {
            "type": "kimi", "access_token": token, "refresh_token": f"fixture-refresh-{name}",
            "email": f"fixture-{name}@invalid", "expired": expires, "priority": 100,
            "base_url": f"http://127.0.0.1:{upstream_port}", "disabled": disabled,
        })
        assert status == 200, (status, data)

        def auth_from_state():
            return next((x for x in get_state(base)["auths"] if x["name"] == filename), None)

        if disabled:
            auth = wait_for(auth_from_state, timeout=4)
            assert auth["disabled"], auth
            status, data = request(base, auth_files + "/status", "PATCH", {"name": filename, "disabled": False})
            assert status == 200, (status, data)

        Upstream.failures.add(f"Bearer {token}")
        call_count = len(Upstream.calls)
        call_business(base)
        assert any(auth == f"Bearer {token}" and not probe for auth, _, probe in Upstream.calls[call_count:]), Upstream.calls[call_count:]
        def isolated():
            auth = auth_from_state()
            return auth if auth and auth["isolated"] else None
        auth = wait_for(isolated, timeout=4)
        assert not auth["disabled"] and auth["trigger"]["http_status"] == 503, auth

        status, data = request(base, auth_files + "?name=" + filename, "DELETE")
        assert status == 200, (status, data)
        wait_for(lambda: auth_from_state() is None, timeout=4)


def call_business(base, stream=False):
    return request(base, "/v1/chat/completions", "POST", {
        "model": MODEL, "stream": stream, "messages": [{"role": "user", "content": "hello"}],
    }, CLIENT_KEY)


if __name__ == "__main__":
    main()
