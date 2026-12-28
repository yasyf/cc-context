from __future__ import annotations

import json
import re
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[3]
SKILL_NAME_RE = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
MAX_SKILL_NAME_LENGTH = 64
MAX_SKILL_DESCRIPTION_LENGTH = 1024
PI_PACKAGE_MAX_LINES = 713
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
    REPO_ROOT / "scripts" / "headlabel_check.py",
    REPO_ROOT / "scripts" / "test_headlabel_check.py",
    REPO_ROOT / "scripts" / "testdata" / "headlabel-before.json",
    REPO_ROOT / "docs" / "stack-rebase.md",
    REPO_ROOT / "CHANGELOG.md",
)


def parse_frontmatter(text: str) -> dict[str, str]:
    lines = text.splitlines()
    assert lines and lines[0] == "---"
    end = lines.index("---", 1)
    fields: dict[str, str] = {}
    current_key: str | None = None
    block_lines: list[str] = []
    for line in lines[1:end]:
        if current_key is not None and (line.startswith("  ") or line == ""):
            block_lines.append(line.strip())
            continue
        if current_key is not None:
            fields[current_key] = " ".join(part for part in block_lines if part)
            current_key = None
            block_lines = []
        key, sep, value = line.partition(":")
        assert sep == ":"
        stripped = value.strip()
        if stripped in {">", ">-"}:
            current_key = key.strip()
            block_lines = []
        else:
            fields[key.strip()] = stripped
    if current_key is not None:
        fields[current_key] = " ".join(part for part in block_lines if part)
    return fields


def collect_skill_files(root: Path) -> list[Path]:
    if (skill := root / "SKILL.md").is_file():
        return [skill]
    return [
        found
        for child in sorted(root.iterdir())
        if child.is_dir() and not child.name.startswith(".")
        for found in collect_skill_files(child)
    ]


def test_pi_manifest_exposes_only_valid_skills() -> None:
    pkg = json.loads((REPO_ROOT / "package.json").read_text())
    assert pkg["private"] is True
    assert "version" not in pkg
    assert "pi-package" in pkg["keywords"]
    pi = pkg["pi"]
    assert "extensions" not in pi
    skills = pi["skills"]
    assert isinstance(skills, list) and skills

    skill_files = [
        found
        for entry in skills
        for found in collect_skill_files((REPO_ROOT / entry).resolve())
    ]
    assert len(skill_files) == 1
    for skill_file in skill_files:
        fm = parse_frontmatter(skill_file.read_text())
        name = fm["name"]
        description = fm["description"]
        assert SKILL_NAME_RE.fullmatch(name)
        assert len(name) <= MAX_SKILL_NAME_LENGTH
        assert name == skill_file.parent.name
        assert 0 < len(description) <= MAX_SKILL_DESCRIPTION_LENGTH


def test_skills_omit_claude_only_tool_names() -> None:
    pkg = json.loads((REPO_ROOT / "package.json").read_text())
    skill_files = [
        found
        for entry in pkg["pi"]["skills"]
        for found in collect_skill_files((REPO_ROOT / entry).resolve())
    ]
    docs = [
        doc
        for skill_file in skill_files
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
