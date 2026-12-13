"""Exercise the release .so with CPA's exact C ABI and an isolated HTTPS fixture."""

import base64
import ctypes as C
import http.server
import json
import os
import ssl
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path


class Buffer(C.Structure):
    _fields_ = [("ptr", C.c_void_p), ("length", C.c_size_t)]


HOST_CALL = C.CFUNCTYPE(
    C.c_int, C.c_void_p, C.c_char_p, C.c_void_p, C.c_size_t, C.POINTER(Buffer)
)
FREE = C.CFUNCTYPE(None, C.c_void_p, C.c_size_t)
PLUGIN_CALL = C.CFUNCTYPE(
    C.c_int, C.c_char_p, C.c_void_p, C.c_size_t, C.POINTER(Buffer)
)
SHUTDOWN = C.CFUNCTYPE(None)


class HostAPI(C.Structure):
    _fields_ = [
        ("abi", C.c_uint32),
        ("context", C.c_void_p),
        ("call", HOST_CALL),
        ("free", FREE),
    ]


class PluginAPI(C.Structure):
    _fields_ = [
        ("abi", C.c_uint32),
        ("call", PLUGIN_CALL),
        ("free", FREE),
        ("shutdown", SHUTDOWN),
    ]


def main():
    library = Path(sys.argv[1]).resolve()
    assert os.environ.get("PLUGIN_ISOLATED_TEST") == "1", (
        "Run only inside the network-isolated test container"
    )
    libc = C.CDLL(None)
    libc.malloc.argtypes, libc.malloc.restype = [C.c_size_t], C.c_void_p
    libc.free.argtypes = [C.c_void_p]
    ids = ["a-seven-days", "b-two-days", "c-one-day", "z-five-hours"]
    durations = dict(zip(ids, [168, 48, 24, 5]))
    exhausted = set()
    allocations = set()
    callback_errors = []
    methods = set()
    upstream_requests = []

    class Fixture(http.server.BaseHTTPRequestHandler):
        def do_GET(self):
            token = self.headers.get("Authorization", "").removeprefix(
                "Bearer codex-token-"
            )
            assert (
                token in durations and self.headers.get("Chatgpt-Account-Id") == token
            )
            upstream_requests.append(token)
            assert self.path == "/backend-api/wham/usage"
            body = json.dumps(
                {
                    "plan_type": "plus",
                    "rate_limit": {
                        "primary_window": {
                            "used_percent": 100 if token in exhausted else 20,
                            "limit_window_seconds": 18000,
                            "reset_after_seconds": 3600 if token == ids[0] else 14400,
                        },
                        "secondary_window": {
                            "used_percent": 20,
                            "limit_window_seconds": 604800,
                            "reset_after_seconds": durations[token] * 3600,
                        },
                    },
                }
            ).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format, *args):
            pass

    @HOST_CALL
    def host_call(context, method, request, length, output):
        try:
            assert context == 0x123456
            method = method.decode()
            methods.add(method)
            data = json.loads(C.string_at(request, length))
            if method == "host.auth.list":
                result = {
                    "files": [
                        {
                            "id": i,
                            "name": i + ".json",
                            "auth_index": i,
                            "provider": "codex",
                        }
                        for i in ids
                    ]
                    + [{"id": "ignored", "auth_index": "ignored", "provider": "gemini"}]
                }
            elif method == "host.auth.get":
                i = data["auth_index"]
                assert i in ids
                result = {
                    "auth_index": i,
                    "json": {
                        "type": "codex",
                        "access_token": "codex-token-" + i,
                        "account_id": i,
                    },
                }
            else:
                raise AssertionError("Unexpected host capability: " + method)
            raw = json.dumps({"ok": True, "result": result}).encode()
            pointer = libc.malloc(len(raw))
            C.memmove(pointer, raw, len(raw))
            allocations.add(pointer)
            output[0] = Buffer(pointer, len(raw))
            return 0
        except BaseException as exc:  # noqa: BLE001 - exceptions cannot cross the C callback boundary
            callback_errors.append(str(exc))
            return 1

    @FREE
    def host_free(pointer, length):
        if pointer not in allocations:
            callback_errors.append("unrecognized host buffer freed")
            return
        allocations.remove(pointer)
        libc.free(pointer)

    with tempfile.TemporaryDirectory(prefix="quota-reset-router-native-") as tmp:
        cert, key = Path(os.environ["SSL_CERT_FILE"]), Path(tmp) / "key.pem"
        subprocess.run(
            [
                "openssl",
                "req",
                "-x509",
                "-newkey",
                "rsa:2048",
                "-nodes",
                "-days",
                "1",
                "-keyout",
                str(key),
                "-out",
                str(cert),
                "-subj",
                "/CN=chatgpt.com",
                "-addext",
                "subjectAltName=DNS:chatgpt.com",
            ],
            check=True,
            capture_output=True,
        )
        os.environ["SSL_CERT_FILE"] = str(cert)
        server = http.server.ThreadingHTTPServer(("127.0.0.1", 443), Fixture)
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(cert, key)
        server.socket = tls.wrap_socket(server.socket, server_side=True)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        lib = C.CDLL(str(library))
        init = lib.cliproxy_plugin_init
        init.argtypes, init.restype = (
            [C.POINTER(HostAPI), C.POINTER(PluginAPI)],
            C.c_int,
        )
        host, api = HostAPI(1, 0x123456, host_call, host_free), PluginAPI()
        invalid_host = HostAPI(999, 0x123456, host_call, host_free)
        assert init(C.byref(invalid_host), C.byref(api)) != 0
        assert init(C.byref(host), C.byref(api)) == 0
        assert api.abi == 1

        def call(method, request):
            raw = json.dumps(request).encode()
            input_buffer = C.create_string_buffer(raw)
            output = Buffer()
            code = api.call(method.encode(), input_buffer, len(raw), C.byref(output))
            assert output.ptr
            try:
                envelope = json.loads(C.string_at(output.ptr, output.length))
            finally:
                api.free(output.ptr, output.length)
            assert code == 0 and envelope["ok"], envelope
            return envelope["result"]

        def status():
            result = call(
                "management.handle",
                {
                    "Method": "GET",
                    "Path": "/v0/management/plugins/quota-reset-router-jg/status",
                },
            )
            return json.loads(base64.b64decode(result["Body"]))

        def configure(mode, method="plugin.reconfigure", interval="5m"):
            config = f"mode: {mode}\npoll_interval: {interval}"
            payload = {"config_yaml": base64.b64encode(config.encode()).decode()}
            reg = call(method, payload)
            assert reg["schema_version"] == 13
            assert reg["capabilities"] == {"scheduler": True, "management_api": True}
            end = time.monotonic() + 20
            while time.monotonic() < end:
                data = status()
                if len(data["accounts"]) == len(ids) and all(
                    a.get("quota") for a in data["accounts"].values()
                ):
                    return
                time.sleep(0.02)
            raise AssertionError(
                "quota refresh did not complete: "
                + json.dumps(status())
                + " callbacks="
                + repr(callback_errors)
                + " upstream="
                + repr(upstream_requests)
            )

        request = {
            "Provider": "codex",
            "Providers": ["codex"],
            "Model": "gpt-5.6-luna",
            "Candidates": [
                {
                    "ID": i,
                    "Provider": "codex",
                    "Status": "active",
                    "Metadata": {"account_id": i},
                }
                for i in ids
            ],
        }
        configure("shadow", "plugin.register")
        assert status()["selection_policy"] == "weekly_reset_first"
        assert not call("scheduler.pick", request)["Handled"]
        assert status()["last_decision"]["auth_id"] == "z-five-hours"
        assert status()["last_decision"]["reason"] == "earliest_weekly_reset"
        polls = len(upstream_requests)
        configure("active")
        assert len(upstream_requests) == polls, "mode switch dropped the quota cache"
        for expected in reversed(ids):
            result = call("scheduler.pick", request)
            assert result["Handled"] and result["AuthID"] == expected, result
            request["Candidates"] = [
                c for c in request["Candidates"] if c["ID"] != expected
            ]
        request["Candidates"] = [
            {"ID": i, "Provider": "codex", "Metadata": {"account_id": i}} for i in ids
        ]
        exhausted.add("z-five-hours")
        configure("active", interval="1m")
        assert call("scheduler.pick", request)["AuthID"] == "c-one-day"
        exhausted.clear()
        durations["z-five-hours"] = 169
        configure("active")
        assert call("scheduler.pick", request)["AuthID"] == "c-one-day"
        polls = len(upstream_requests)
        for _ in range(1000):
            assert call("scheduler.pick", request)["AuthID"] == "c-one-day"
        assert len(upstream_requests) == polls, "picks triggered extra polling"
        assert "codex-token-" not in json.dumps(status())
        call("plugin.quiesce", {})
        assert not call("scheduler.pick", request)["Handled"]
        api.shutdown()
        assert not allocations, "host response buffer leak"
        assert not callback_errors, callback_errors
        assert methods == {"host.auth.list", "host.auth.get"}, methods
        assert len(upstream_requests) == 3 * len(ids), upstream_requests
        server.shutdown()
        print(
            "PASS: release .so native ABI, TLS quota reads, shadow/active routing, reset rollover, exhaustion, 1000 picks, quiesce, buffer ownership; no host writes"
        )


if __name__ == "__main__":
    main()
