"""The harness must call routes the eval-server has.

Runs the bridge scripts, the augmentation client and the container health
check against a stand-in server that, like ``gortex eval-server``, answers
only under ``/v1`` and returns 404 for anything else.
"""

from __future__ import annotations

import json
import os
import subprocess
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from types import SimpleNamespace
from typing import Iterator

import pytest

from eval.augmentation import augment_grep_output
from eval.environments import gortex_docker
from eval.environments.gortex_docker import GortexDockerEnvironment

BRIDGE_DIR = Path(__file__).resolve().parent.parent / "bridge"

# The argument each tool refuses to run without.
REQUIRED_ARG = {
    "search_symbols": "query",
    "find_usages": "id",
    "explain_change_impact": "ids",
    "smart_context": "task",
}

# Script, its argument, and the tool it should reach.
TOOL_SCRIPTS = [
    ("gortex-search", ["ValidateToken"], "search_symbols"),
    ("gortex-usages", ["auth.go::ValidateToken"], "find_usages"),
    ("gortex-impact", ["auth.go::ValidateToken"], "explain_change_impact"),
    ("gortex-context", ["fix login"], "smart_context"),
    ("gortex-overview", [], "graph_stats"),
]


class _EvalServer(BaseHTTPRequestHandler):
    def _reply(self, status: int, body: dict) -> None:
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self) -> None:
        if self.path == "/v1/health":
            self._reply(200, {"status": "ok"})
        else:
            self._reply(404, {"error": "not found"})

    def do_POST(self) -> None:
        body = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))))
        if self.path.startswith("/v1/tools/"):
            tool = self.path.removeprefix("/v1/tools/")
            required = REQUIRED_ARG.get(tool)
            text = f"{required} is required" if required and required not in body else f"called {tool}"
            self._reply(200, {"content": [{"type": "text", "text": text}]})
        elif self.path == "/v1/augment":
            self._reply(200, {"callers": ["Login"]})
        else:
            self._reply(404, {"error": "not found"})

    def log_message(self, *args: object) -> None:
        pass


@pytest.fixture
def port() -> Iterator[int]:
    server = HTTPServer(("127.0.0.1", 0), _EvalServer)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    yield server.server_port
    server.shutdown()
    server.server_close()
    thread.join()


def _run(script: str, args: list[str], port: int) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        ["bash", str(BRIDGE_DIR / script), *args],
        env={**os.environ, "GORTEX_EVAL_PORT": str(port)},
        capture_output=True,
        text=True,
        timeout=30,
    )


@pytest.mark.parametrize(("script", "args", "tool"), TOOL_SCRIPTS)
def test_bridge_script_reaches_its_tool(script: str, args: list[str], tool: str, port: int) -> None:
    result = _run(script, args, port)
    assert result.returncode == 0, result.stderr
    assert f"called {tool}" in result.stdout


def test_augment_script_reaches_the_server(port: int) -> None:
    # On a failed call it prints the raw output unchanged.
    result = _run("gortex-augment", ["ValidateToken", "raw line"], port)
    assert result.returncode == 0, result.stderr
    assert "Login" in result.stdout


def test_augment_client_reaches_the_server(port: int) -> None:
    out = augment_grep_output("raw line", 'grep -rn "ValidateToken" .', f"http://127.0.0.1:{port}")
    assert "[Gortex] callers: Login" in out


def test_health_check_reaches_the_server(port: int, monkeypatch: pytest.MonkeyPatch) -> None:
    def exec_run(cmd: list[str], **_: object) -> tuple[int, bytes]:
        done = subprocess.run(cmd, capture_output=True, timeout=30)
        return done.returncode, done.stdout

    monkeypatch.setattr(gortex_docker, "HEALTH_CHECK_INTERVAL", 0.05)
    env = GortexDockerEnvironment(image="unused", eval_server_port=port, gortex_timeout=2)
    env._container = SimpleNamespace(exec_run=exec_run)
    env._wait_for_health()  # raises on timeout
