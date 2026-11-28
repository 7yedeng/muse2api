#!/usr/bin/env python3
"""Explicit offline integration: real HTTP to a Go test server, synthetic media only."""
from __future__ import annotations

import argparse
from contextlib import redirect_stdout
from io import StringIO
import json
import os
from pathlib import Path
import subprocess
import tempfile
import time
from urllib.request import Request, urlopen

import muse_cloud as cloud
import muse_project as project


def verify(binary: Path) -> dict:
    with tempfile.TemporaryDirectory(prefix="muse-project-integration-") as directory:
        root = Path(directory)
        ready = root / "ready.json"
        env = {**os.environ, "MUSE_CREATIVE_FIXTURE_READY": str(ready)}
        with (root / "fixture.log").open("wb") as log:
            process = subprocess.Popen([str(binary.resolve()), "-test.run=^TestCreativeHTTPFixture$", "-test.v"],
                env=env, stdout=log, stderr=subprocess.STDOUT)
            fixture = None
            try:
                deadline = time.monotonic() + 30
                while not ready.exists():
                    if process.poll() is not None or time.monotonic() >= deadline:
                        raise RuntimeError("local fixture did not become ready")
                    time.sleep(0.05)
                fixture = json.loads(ready.read_text())
                assert fixture["fixture_only"] and fixture["url"].startswith("http://127.0.0.1:")
                # This override is confined to the test process. Production CLI
                # has no origin override or private owner header option.
                cloud.BASE_URL = fixture["url"]
                client = cloud.Client(key_loader=lambda: fixture["key"], state_dir=root / "canonical")
                first, second = root / "first" / "project.json", root / "second" / "project.json"

                def command(manifest, *args):
                    output = StringIO()
                    with redirect_stdout(output):
                        code = project.main(["--manifest", str(manifest), *args], client=client)
                    assert code == 0, (args, output.getvalue())
                    return json.loads(output.getvalue())

                def state():
                    request = Request(fixture["url"] + "/__fixture/state",
                        headers={"Authorization": "Bearer " + fixture["key"]})
                    with urlopen(request, timeout=5) as response:
                        return json.load(response)

                command(first, "create", "--title", "synthetic project one")
                assert state()["model_calls"] == 0
                command(first, "image", "Synthetic blue block.", "--request-id", "integration-image-001")
                first_data = json.loads(first.read_text())
                file_id = first_data["assets"][0]["file_id"]
                command(first, "edit", "Synthetic gray background.", "--file-id", file_id,
                    "--request-id", "integration-edit-001")
                # Reopening a fresh Project object uses persisted binding.
                command(first, "open")
                edited = json.loads(first.read_text())["assets"][-1]["file_id"]
                command(first, "video", "Synthetic fixed camera movement.", "--file-id", edited,
                    "--request-id", "integration-video-001")
                command(first, "resume", "--request-id", "integration-video-001", "--wait", "--timeout", "15")
                command(second, "create", "--title", "synthetic project two")
                command(second, "image", "Synthetic green block.", "--request-id", "integration-image-002")
                before = state()
                # Old-turn lookup after three newer revisions must not be
                # rejected due to mixing current conversation/turn versions.
                command(first, "resume", "--request-id", "integration-image-001")
                command(first, "image", "Synthetic blue block.", "--request-id", "integration-image-001")
                after = state()
                assert before["model_calls"] == after["model_calls"] == 4
                rows = after["conversations"]
                assert len(rows) == 2 and len({row["sid_sha256"] for row in rows}) == 2
                first_data = json.loads(first.read_text())
                operations = first_data["operations"]
                assert all(operation["state"] == "completed" for operation in operations.values())
                assert len(first_data["assets"]) == 3
                assert first_data["assets"][1]["parents"] == [first_data["assets"][0]["asset_id"]]
                assert first_data["assets"][2]["parents"] == [first_data["assets"][1]["asset_id"]]
                assert len({op["binding"]["conversation_id"] for op in operations.values()}) == 1
                return {"passed": True, "scope": "offline_real_http_go_gateway_python_client",
                    "fixture_only": True, "real_upstream_requests": 0,
                    "synthetic_model_calls": after["model_calls"], "projects": 2,
                    "checks": ["zero-model project creation", "image-edit-video same native SID",
                        "exact file parents", "persisted manifest reopen", "independent project SID",
                        "old-turn resume after newer revision", "same-RID GET-only replay",
                        "synthetic PNG/MP4 download and SHA"]}
            finally:
                if fixture:
                    try:
                        with urlopen(Request(fixture["url"] + "/__fixture/stop",
                            headers={"Authorization": "Bearer " + fixture["key"]}), timeout=5):
                            pass
                    except OSError:
                        pass
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.terminate()
                    process.wait(timeout=5)
                if process.returncode:
                    raise RuntimeError((root / "fixture.log").read_text(errors="replace"))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--fixture-binary", type=Path, required=True)
    parser.add_argument("--report", type=Path, required=True)
    args = parser.parse_args()
    report = verify(args.fixture_binary)
    args.report.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report, ensure_ascii=False))
