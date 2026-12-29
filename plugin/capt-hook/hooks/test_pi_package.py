from __future__ import annotations

import json
import re
from pathlib import Path

import yaml

REPO_ROOT = Path(__file__).resolve().parents[3]
FRONTMATTER_RE = re.compile(r"\A---\r?\n(.*?)\r?\n---(?:\r?\n|\Z)", re.DOTALL)
SKILL_NAME_RE = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
MAX_SKILL_NAME_LENGTH = 64
MAX_SKILL_DESCRIPTION_LENGTH = 1024
PI_PACKAGE_MAX_LINES = 735
PI_PACKAGE_SOURCES = (
    REPO_ROOT / "package.json",
    REPO_ROOT / "plugin" / "skills" / "ccx" / "SKILL.md",
    *sorted((REPO_ROOT / "plugin" / "skills" / "ccx" / "reference").glob("*.md")),
)
CLAUDE_ONLY_PATTERNS = (
    re.compile(r"\bWebFetch\b"),
    re.compile(r"\bWebSearch\b"),
    re.compile(r"`Read`"),
    re.compile(r"\bbefore Read,"),
    re.compile(r"\ba Claude session\b"),
    re.compile(r"\bmodel: sonnet\b"),
)
HOME_PATH_RE = re.compile(r"/Users/[a-zA-Z0-9._-]+/")
REAL_APP_CLIENT_ID_RE = re.compile(r"Iv23li(?!0{14}\b)[A-Za-z0-9]{14}\b")
SCRUBBED_PATHS = (
    REPO_ROOT / "internal" / "cli" / "vcsauth.go",
    REPO_ROOT / "docs" / "stack-rebase.md",
    REPO_ROOT / "CHANGELOG.md",
)


def parse_frontmatter(text: str) -> dict[str, object]:
    assert (match := FRONTMATTER_RE.match(text)) is not None
    assert isinstance(loaded := yaml.safe_load(match.group(1)), dict)
    return loaded


def collect_skill_files(root: Path) -> list[Path]:
    if (skill := root / "SKILL.md").is_file():
        return [skill]
    return [
        found
        for child in sorted(root.iterdir())
        if child.is_dir() and not child.name.startswith(".")
        for found in collect_skill_files(child)
    ]


def pi_skill_files() -> list[Path]:
    pkg = json.loads((REPO_ROOT / "package.json").read_text())
    return [
        found
        for entry in pkg["pi"]["skills"]
        for found in collect_skill_files((REPO_ROOT / entry).resolve())
    ]


def test_pi_manifest_skills_have_valid_frontmatter() -> None:
    assert (skill_files := pi_skill_files())
    for skill_file in skill_files:
        fm = parse_frontmatter(skill_file.read_text())
        name = fm["name"]
        description = fm["description"]
        assert isinstance(name, str) and SKILL_NAME_RE.fullmatch(name)
        assert len(name) <= MAX_SKILL_NAME_LENGTH
        assert name == skill_file.parent.name
        assert isinstance(description, str) and 0 < len(description) <= MAX_SKILL_DESCRIPTION_LENGTH


def test_skills_omit_claude_only_tool_names() -> None:
    docs = [
        doc
        for skill_file in pi_skill_files()
        for doc in (skill_file, *sorted((skill_file.parent / "reference").glob("*.md")))
    ]
    assert docs
    for doc in docs:
        text = doc.read_text()
        for pattern in CLAUDE_ONLY_PATTERNS:
            assert not pattern.search(text), f"{doc}: matched {pattern.pattern}"


def test_scrubbed_files_contain_no_home_paths_or_app_client_ids() -> None:
    for path in SCRUBBED_PATHS:
        text = path.read_text()
        assert not HOME_PATH_RE.search(text), path
        assert not REAL_APP_CLIENT_ID_RE.search(text), path


def test_pi_package_line_budget() -> None:
    total = sum(len(path.read_text().splitlines()) for path in PI_PACKAGE_SOURCES)
    assert total <= PI_PACKAGE_MAX_LINES
