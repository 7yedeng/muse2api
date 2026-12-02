"""Build/run the opt-in native project gateway using the private local config."""
from __future__ import annotations
import argparse
import base64
import ipaddress
import os
from pathlib import Path
import subprocess
import sys
from urllib.parse import urlsplit

from config_utils import read_env, private_path
from prepare_advanced_sdk import prepare

ROOT=Path(__file__).resolve().parents[1]

def advanced_listener(value):
    if any(character in value for character in ("?", "#", "/", "\\", "%")):
        raise ValueError("invalid_advanced_listener")
    parsed = urlsplit("//" + value)
    if parsed.username or parsed.password or parsed.path or parsed.query or parsed.fragment:
        raise ValueError("invalid_advanced_listener")
    address = ipaddress.ip_address(parsed.hostname or "")
    if not address.is_loopback or parsed.port is None or not 1 <= parsed.port <= 65535:
        raise ValueError("invalid_advanced_listener")
    host = "[" + address.compressed + "]" if address.version == 6 else address.compressed
    return host + ":" + str(parsed.port)

def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--config",type=Path,default=ROOT/".env")
    parser.add_argument("--build-only",action="store_true")
    parser.add_argument("--import-legacy",action="store_true",help="Read only this instance's existing encrypted browser handoff once.")
    args=parser.parse_args()
    environment=os.environ.copy()
    for name in ("MUSE_EMAIL","MUSE_PASSWORD","MUSE_LEGACY_SESSION_FILE","MUSE_PYTHON_EXE","MUSE_SESSION_STORE_HELPER"):
        environment.pop(name,None)
    environment.setdefault("GOMAXPROCS","1")
    environment.setdefault("GOMEMLIMIT","256MiB")
    try:
        prepare()
        binary=ROOT/"bin"/("muse2api-advanced.exe" if os.name=="nt" else "muse2api-advanced")
        binary.parent.mkdir(exist_ok=True)
        result=subprocess.run(["go","build","-p","1","-trimpath","-o",str(binary),"."],cwd=ROOT/"advanced/gateway",env=environment)
        if result.returncode:return result.returncode
        if args.build_only:
            print("Advanced gateway built; no login or model request was made.");return 0
        values=read_env(args.config)
        listener=advanced_listener(values.get("MUSE2API_ADVANCED_LISTEN","127.0.0.1:18688"))
        key=values.get("MUSE2API_API_KEY","");session_key=values.get("MUSE2API_SESSION_KEY","")
        if len(key)<32 or len(base64.b64decode(session_key,validate=True))!=32:raise ValueError("invalid_config")
        original=Path(values.get("MUSE2API_DATA_DIR",str(ROOT/"runtime"))).expanduser().resolve()
        run_dir=original/"advanced";run_dir.mkdir(mode=0o700,parents=True,exist_ok=True);private_path(run_dir,directory=True)
        email=values.get("MUSE2API_EMAIL","")
        environment.update(MUSE_API_KEY=key,MUSE_SESSION_KEY=session_key,MUSE_PROXY=values.get("MUSE2API_PROXY_URL",""),MUSE_EXPECTED_EMAIL=email)
        trust=values.get("MUSE2API_TRUST_RELAY_OWNER","false")
        if trust not in ("true","false"):raise ValueError("invalid_relay_owner_mode")
        environment["MUSE_TRUST_RELAY_OWNER"]=trust
        environment["MUSE_LISTEN_ADDRESS"]=listener
        environment.pop("MUSE_LEGACY_SESSION_FILE",None)
        if args.import_legacy:
            if not email:raise ValueError("account_email_required_for_legacy_import")
            path=original/"private/session.enc"
            if not path.is_file():raise ValueError("legacy_browser_handoff_not_found")
            environment["MUSE_LEGACY_SESSION_FILE"]=str(path)
        print("Advanced API/setup: http://"+listener+"/setup (loopback). Keep the original configuration and encrypted data.")
        return subprocess.run([str(binary)],cwd=run_dir,env=environment).returncode
    except KeyboardInterrupt:return 130
    except Exception:
        print("Advanced startup failed. Check the private config, SDK patch and local listener; no credentials were printed.",file=sys.stderr);return 1

if __name__=="__main__":raise SystemExit(main())
