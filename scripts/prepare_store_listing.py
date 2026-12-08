"""Prepare the AgyRelay store entry, preserving other authors' entries."""

import json
from pathlib import Path
import re
import sys
from textwrap import indent

ENTRY = {
    "id": "cpa-agy-relay",
    "name": "AgyRelay",
    "description": (
        "Use Google Antigravity models in CLIProxyAPI through the official agy CLI, "
        "with support for multiple accounts, streaming, and client tool calls."
    ),
    "author": "longafterx",
    "repository": "https://github.com/longafterx/cpa-agy-relay",
    "logo": "https://raw.githubusercontent.com/longafterx/cpa-agy-relay/main/internal/plugin/assets/agy-relay.svg",
    "homepage": "https://github.com/longafterx/cpa-agy-relay#readme",
    "license": "MIT",
    "tags": ["Provider", "OAuth", "Antigravity", "Gemini"],
    "locales": {
        "zh-CN": {
            "description": (
                "通过官方的 agy 命令行工具，在 CLIProxyAPI 中使用 Google Antigravity 模型，"
                "支持多账号、流式传输和客户端工具调用。"
            ),
        },
    },
}


def prepare(path):
    source = path.read_text(encoding="utf-8")
    registry = json.loads(source)
    plugins = registry["plugins"]
    if registry["schema_version"] != 1 or not isinstance(plugins, list):
        raise ValueError("Unsupported store registry format")

    # The upstream registry mixes JSON styles. Splice only our object into its original text.
    offset = re.search(r'"plugins"\s*:\s*\[', source).end()
    decoder = json.JSONDecoder()
    separator = re.compile(r'[\s,]*')
    for index, plugin in enumerate(plugins):
        start = separator.match(source, offset).end()
        _, offset = decoder.raw_decode(source, start)
        if plugin["id"] != ENTRY["id"]:
            continue
        if plugin["repository"].lower() != ENTRY["repository"].lower():
            raise ValueError(f"{ENTRY['id']} already belongs to {plugin['repository']}")

        locales = plugin.get("locales", {})
        listing = {
            **plugin,
            "description": ENTRY["description"],
            "logo": ENTRY["logo"],
            "homepage": ENTRY["homepage"],
            "tags": list(dict.fromkeys([*plugin.get("tags", []), *ENTRY["tags"]])),
            "locales": {
                **locales,
                "zh-CN": {**locales.get("zh-CN", {}), **ENTRY["locales"]["zh-CN"]},
            },
        }
        if listing == plugin:
            return "listed"
        entry = indent(json.dumps(listing, indent=2, ensure_ascii=False), "    ").lstrip()
        updated = source[:start] + entry + source[offset:]
        plugins[index] = listing
        status = "updated"
        break
    else:
        entry = indent(json.dumps(ENTRY, indent=2, ensure_ascii=False), "    ")
        updated = source[:offset] + ("," if plugins else "") + "\n" + entry + source[offset:]
        plugins.append(ENTRY)
        status = "added"

    if json.loads(updated) != registry:
        raise ValueError("Could not prepare the entry without changing other registry data")
    path.write_text(updated, encoding="utf-8")
    return status


if __name__ == "__main__":
    print(prepare(Path(sys.argv[1])))
