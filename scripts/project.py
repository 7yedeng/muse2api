"""Own local instance: use its private API key without copying it into a prompt."""
from __future__ import annotations
import argparse
import importlib.util
import os
from pathlib import Path
import sys

from config_utils import read_env
ROOT=Path(__file__).resolve().parents[1]

def load(path,name):
    spec=importlib.util.spec_from_file_location(name,path)
    module=importlib.util.module_from_spec(spec);spec.loader.exec_module(module);return module

def main(argv=None,*,_reader=None,_client_factory=None):
    args=list(sys.argv[1:] if argv is None else argv)
    try:
        parent=argparse.ArgumentParser(add_help=False)
        parent.add_argument("--config",type=Path,default=ROOT/".env")
        parent.error=lambda _: (_ for _ in ()).throw(ValueError("invalid_arguments"))
        options,remaining=parent.parse_known_args(args)
        scripts=ROOT/"skills/muse2api-project/scripts"
        # Local owner tooling never adopts a caller-provided remote origin.
        previous=os.environ.pop("MUSE_BASE_URL",None)
        try:cloud=load(scripts/"muse_cloud.py","_local_project_cloud")
        finally:
            if previous is not None:os.environ["MUSE_BASE_URL"]=previous
        cloud.BASE_URL="http://127.0.0.1:18688"
        old=sys.modules.get("muse_cloud");sys.modules["muse_cloud"]=cloud
        try:project=load(scripts/"muse_project.py","_local_project_runner")
        finally:
            if old is None:sys.modules.pop("muse_cloud",None)
            else:sys.modules["muse_cloud"]=old
        builder=project.build_parser
        def parser():
            value=builder()
            def restrict(current):
                current.error=lambda _: (_ for _ in ()).throw(ValueError("invalid_arguments"))
                for action in current._actions:
                    if isinstance(getattr(action,"choices",None),dict):
                        for child in action.choices.values():restrict(child)
            restrict(value);return value
        project.build_parser=parser
        parser().parse_args(remaining) # Help/invalid arguments need no private config.
        def key():
            values=(_reader or read_env)(options.config)
            return values.get("MUSE2API_API_KEY","")
        client=(_client_factory or cloud.Client)(key_loader=key)
        return project.main(remaining,client=client)
    except SystemExit as result:return int(result.code or 0)
    except KeyboardInterrupt:return 130
    except Exception:
        print('{"error":"local_project_configuration_or_arguments","automatic_retry":false}',file=sys.stderr);return 1

if __name__=="__main__":raise SystemExit(main())
