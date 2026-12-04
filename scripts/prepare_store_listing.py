"""Append AgyRelay to the official store registry, preserving other authors' entries."""

import json
from pathlib import Path
import sys
from textwrap import indent

ENTRY = {
    "id": "cpa-agy-relay",
    "name": "AgyRelay",
    "description": "Use Google Antigravity accounts in CLIProxyAPI through the official agy CLI.",
    "author": "longafterx",
    "repository": "https://github.com/longafterx/cpa-agy-relay",
    "license": "MIT",
    "tags": ["Provider", "OAuth", "Antigravity"],
    "locales": {"zh-CN": {"description": "通过官方 agy CLI 在 CPA 中使用 Google Antigravity 账号。"}},
}


def prepare(path):
    source = path.read_text(encoding="utf-8")
    registry = json.loads(source)
    plugins = registry["plugins"]
    if registry["schema_version"] != 1 or not isinstance(plugins, list):
        raise ValueError("Unsupported store registry format")

    for plugin in plugins:
        if plugin["id"] == ENTRY["id"]:
            if plugin["repository"].lower() != ENTRY["repository"].lower():
                raise ValueError(f"{ENTRY['id']} already belongs to {plugin['repository']}")
            return "listed"

    # The upstream file mixes compact and expanded JSON. Insert only the new entry.
    before, closing, after = source.rpartition("]")
    prefix = before.rstrip()
    entry = indent(json.dumps(ENTRY, indent=2, ensure_ascii=False), "    ")
    updated = prefix + ("," if plugins else "") + "\n" + entry + "\n  " + closing + after
    if json.loads(updated) != {**registry, "plugins": [*plugins, ENTRY]}:
        raise ValueError("Could not append the entry without changing other registry data")
    path.write_text(updated, encoding="utf-8")
    return "added"


if __name__ == "__main__":
    print(prepare(Path(sys.argv[1])))
