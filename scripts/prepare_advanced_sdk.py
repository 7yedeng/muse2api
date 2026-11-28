"""Build the pinned SDK locally from a verified module plus reviewed patches."""
from __future__ import annotations
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import uuid

ROOT = Path(__file__).resolve().parents[1]
TARGET = ROOT / "runtime" / "advanced-sdk"

def sha(path): return hashlib.sha256(path.read_bytes()).hexdigest()

def prepare():
    manifest = json.loads((ROOT/"advanced/sdk-patch-manifest.json").read_text(encoding="utf-8"))
    patch = ROOT/"advanced/sdk.patch"
    if sha(patch) != manifest["patch_sha256"]: raise ValueError("sdk_patch_checksum_mismatch")
    if TARGET.exists():
        if all((TARGET/row["path"]).is_file() and sha(TARGET/row["path"]) == row["after_sha256"] for row in manifest["files"]):
            return
        marker = TARGET/"prepared.json"
        if not marker.is_file() or json.loads(marker.read_text()).get("generated_by") != "muse2api-sdk-preparer":
            raise ValueError("existing_sdk_directory_requires_review")
        TARGET.rename(TARGET.with_name("advanced-sdk-previous-"+uuid.uuid4().hex))
    result = subprocess.run(["go","mod","download","-json",manifest["module"]+"@"+manifest["version"]],
        cwd=ROOT,capture_output=True,check=True)
    source = Path(json.loads(result.stdout)["Dir"])
    TARGET.mkdir(parents=True)
    for path in source.rglob("*"):
        relative = path.relative_to(source)
        if path.is_file() and (path.suffix==".go" or path.name in ("go.mod","go.sum","LICENSE","THIRD_PARTY_NOTICES.md") or relative.parts[0]=="LICENSES"):
            destination=TARGET/relative;destination.parent.mkdir(parents=True,exist_ok=True)
            shutil.copyfile(path,destination)
    for row in manifest["files"]:
        path=TARGET/row["path"]
        if row["before_sha256"] is None:
            if path.exists(): raise ValueError("unexpected_sdk_file")
        elif sha(path)!=row["before_sha256"]: raise ValueError("sdk_baseline_checksum_mismatch")
    relative=TARGET.relative_to(ROOT).as_posix()
    subprocess.run(["git","apply","--check","--directory="+relative,str(patch)],cwd=ROOT,capture_output=True,check=True)
    subprocess.run(["git","apply","--directory="+relative,str(patch)],cwd=ROOT,capture_output=True,check=True)
    for row in manifest["files"]:
        if sha(TARGET/row["path"])!=row["after_sha256"]: raise ValueError("prepared_sdk_checksum_mismatch")
    (TARGET/"prepared.json").write_text(json.dumps({"generated_by":"muse2api-sdk-preparer",
        "upstream_commit":manifest["commit"],"patch_sha256":manifest["patch_sha256"]},indent=2)+"\n",encoding="utf-8")

if __name__=="__main__":
    try:
        prepare();print("Pinned advanced SDK prepared and checksummed; no account was accessed.")
    except Exception:
        print("Advanced SDK preparation failed; original source/cache preserved. Review the module and patch checksums.",file=sys.stderr)
        raise SystemExit(1)
