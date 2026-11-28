"""Build the pinned SDK locally from a verified module plus reviewed patches."""
from __future__ import annotations
import hashlib
import json
from pathlib import Path
import shutil
import stat
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
TARGET = ROOT / "runtime" / "advanced-sdk"

def sha(path): return hashlib.sha256(path.read_bytes()).hexdigest()

def verify_tree(root, expected, *, allow_marker=False):
    """Match every distributed source/Go module/license byte and reject additions."""
    actual={}
    for path in root.rglob("*"):
        info=path.lstat()
        if stat.S_ISLNK(info.st_mode) or getattr(info,"st_file_attributes",0)&getattr(stat,"FILE_ATTRIBUTE_REPARSE_POINT",0x400):
            raise ValueError("sdk_tree_link_not_allowed")
        if path.is_file():
            name=path.relative_to(root).as_posix()
            if name=="prepared.json" and allow_marker:continue
            actual[name]=sha(path)
    if actual!=expected:raise ValueError("sdk_full_tree_checksum_mismatch")

def prepare():
    manifest = json.loads((ROOT/"advanced/sdk-patch-manifest.json").read_text(encoding="utf-8"))
    patch = ROOT/"advanced/sdk.patch"
    if sha(patch) != manifest["patch_sha256"]: raise ValueError("sdk_patch_checksum_mismatch")
    if TARGET.exists():
        if TARGET.is_symlink() or getattr(TARGET,"is_junction",lambda:False)():raise ValueError("sdk_tree_link_not_allowed")
        verify_tree(TARGET,manifest["output_files"],allow_marker=True)
        return
    result = subprocess.run(["go","mod","download","-json",manifest["module"]+"@"+manifest["version"]],
        cwd=ROOT,capture_output=True,check=True)
    source = Path(json.loads(result.stdout)["Dir"])
    # Validate the pinned cache too: a module cache may have been edited locally.
    expected=manifest["source_files"]
    for name,digest in expected.items():
        path=source/name
        if not path.is_file() or path.is_symlink() or sha(path)!=digest:raise ValueError("sdk_baseline_checksum_mismatch")
    TARGET.mkdir(parents=True)
    for name in expected:
        destination=TARGET/name;destination.parent.mkdir(parents=True,exist_ok=True)
        shutil.copyfile(source/name,destination)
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
    verify_tree(TARGET,manifest["output_files"])
    (TARGET/"prepared.json").write_text(json.dumps({"generated_by":"muse2api-sdk-preparer",
        "upstream_commit":manifest["commit"],"patch_sha256":manifest["patch_sha256"]},indent=2)+"\n",encoding="utf-8")

if __name__=="__main__":
    try:
        prepare();print("Pinned advanced SDK prepared and checksummed; no account was accessed.")
    except Exception:
        print("Advanced SDK preparation failed; original source/cache preserved. Review the module and patch checksums.",file=sys.stderr)
        raise SystemExit(1)
