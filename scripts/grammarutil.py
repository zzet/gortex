"""Check or regenerate the vendored Tree-sitter parser tables.

Supply the corresponding upstream checkout and Tree-sitter CLI. The checkout
only needs to contain the pinned Git object. The working tree is left alone.
The scanners are maintained separately from the generated parser tables.
"""

import argparse
import json
import subprocess
import tempfile
from pathlib import Path

VENDOR = Path(__file__).resolve().parents[1] / "internal/parser/tsitter"

def symbol(name):
    return {"type": "SYMBOL", "name": name}


def literal(text):
    return {"type": "STRING", "value": text}


def choice(*rules):
    return {"type": "CHOICE", "members": list(rules)}


def seq(*items):
    return {"type": "SEQ", "members": list(items)}


def opt(*items):
    return choice(items[0] if len(items) == 1 else seq(*items), {"type": "BLANK"})


def generate(language, repo, subdir, revision, version, flags, patch):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("checkout", type=Path)
    parser.add_argument("--tree-sitter", default="tree-sitter", help="CLI name or absolute path")
    parser.add_argument("--write", action="store_true", help="replace the generated files")
    args = parser.parse_args()
    cli = args.tree_sitter
    installed = subprocess.check_output([cli, "--version"], text=True).split()
    if installed[1] != version:
        parser.error(f"{repo} requires tree-sitter {version} for reproducible output")

    def upstream(path):
        return subprocess.check_output(
            ["git", "-C", args.checkout, "show", f"{revision}:{subdir}{path}"]
        )

    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        src = root / "src"
        src.mkdir()
        (root / "tree-sitter.json").write_bytes(upstream("tree-sitter.json"))
        grammar = json.loads(upstream("src/grammar.json"))
        patch(grammar)
        (src / "grammar.json").write_text(json.dumps(grammar), encoding="utf-8")
        subprocess.run([cli, "generate", *flags, "src/grammar.json"], cwd=root, check=True)
        for path in ("parser.c", "tree_sitter/parser.h"):
            target = VENDOR / language / path
            generated = (src / path).read_bytes()
            if args.write:
                target.write_bytes(generated)
            elif target.read_bytes() != generated:
                raise SystemExit(f"Generated {target} differs from the checked-in file")
            print(f"Verified {language}/{path}")
