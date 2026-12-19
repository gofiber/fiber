"""Check the Fiber plugin's marketplace paths and skill frontmatter."""

import json
from pathlib import Path
import sys

import yaml


def read_json(path):
    return json.loads(Path(path).read_text(encoding="utf-8"))


def validate():
    root = Path("plugins/fiber")
    agents = read_json(".agents/plugins/marketplace.json")
    claude = read_json(".claude-plugin/marketplace.json")
    codex = read_json(root / ".codex-plugin/plugin.json")
    claude_plugin = read_json(root / ".claude-plugin/plugin.json")
    version = codex.get("version")
    if not isinstance(version, str) or not version.strip() or claude_plugin.get("version") != version:
        raise ValueError("Codex and Claude Fiber plugin versions must be nonempty and match")
    for manifest in (agents, claude, codex, claude_plugin):
        if manifest["name"] != "fiber":
            raise ValueError("manifest name must be fiber")

    for manifest, codex_marketplace in ((agents, True), (claude, False)):
        entries = [entry for entry in manifest["plugins"] if entry["name"] == "fiber"]
        if len(entries) != 1:
            raise ValueError("marketplace must list exactly one Fiber plugin")
        source = entries[0]["source"]
        if codex_marketplace:
            if not isinstance(source, dict) or source.get("source") != "local":
                raise ValueError("Fiber plugin source must be local")
            source = source["path"]
        if not isinstance(source, str) or Path(source) != root:
            raise ValueError(f"wrong Fiber plugin path: {source}")

    if Path(codex["skills"]) != Path("skills"):
        raise ValueError(f"wrong Codex skills path: {codex['skills']}")

    folders = sorted(path for path in (root / "skills").iterdir() if path.is_dir())
    if not folders:
        raise ValueError("no skill folders found")
    for folder in folders:
        path = folder / "SKILL.md"
        lines = path.read_text(encoding="utf-8").splitlines()
        try:
            if not lines or lines[0] != "---":
                raise ValueError("missing opening delimiter")
            frontmatter = yaml.safe_load("\n".join(lines[1:lines.index("---", 1)]))
        except (ValueError, yaml.YAMLError) as error:
            raise ValueError(f"{path}: invalid frontmatter: {error}") from error
        if not isinstance(frontmatter, dict) or frontmatter.get("name") != folder.name:
            raise ValueError(f"{path}: skill name must match its folder")
        description = frontmatter.get("description")
        if not isinstance(description, str) or not description.strip():
            raise ValueError(f"{path}: description must be nonempty text")
    return len(folders)


if __name__ == "__main__":
    try:
        print(f"Validated {validate()} Fiber skills.")
    except (OSError, ValueError, KeyError, TypeError) as error:
        sys.exit(f"Skills validation failed: {error}")
