"""Keep optional Skill references derived from the canonical HTTP documents."""
from __future__ import annotations

import argparse
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
DOCUMENTS = {
    "advanced-calling.md": "calling.md",
    "advanced-protocol.md": "protocol.md",
    "advanced-inputs.md": "inputs.md",
    "advanced-ai-prompt.md": "ai-prompt.md",
}


def rendered(source: str) -> str:
    for original, target in DOCUMENTS.items():
        source = source.replace("](" + original, "](" + target)
    source = source.replace("](../advanced/router/README.md)", "](https://github.com/anagnoraxis/muse2api/tree/main/advanced/router#readme)")
    return source


def sync(*, check: bool = False) -> list[str]:
    drift = []
    folder = ROOT / "skills/muse2api-project/references"
    for source, target in DOCUMENTS.items():
        expected = rendered((ROOT / "docs" / source).read_text(encoding="utf-8"))
        path = folder / target
        if not path.exists() or path.read_text(encoding="utf-8") != expected:
            drift.append(target)
            if not check:
                path.write_text(expected, encoding="utf-8", newline="\n")
    return drift


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true")
    args = parser.parse_args()
    drift = sync(check=args.check)
    if drift:
        print(("Outdated" if args.check else "Updated") + " Skill references: " + ", ".join(drift))
    else:
        print("Advanced Skill references match the canonical HTTP documents.")
    raise SystemExit(1 if args.check and drift else 0)
