#!/usr/bin/env python3
# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Render the diagrams in docs/diagrams/ as SVGs, with AWS icons where a box has one.

GitLab and GitHub draw Mermaid without icon packs, so ARCHITECTURE.md shows each diagram as a picture. Its only source is docs/diagrams/<name>.mmd: this script gives each box its icon and writes docs/diagrams/<name>.svg. Needs Node.js 18.19 or later; run it with `make diagrams` after changing a diagram. Each SVG records the hash of its source, and `--check` (run in CI) fails when a source changed without a new render.
"""

import hashlib
import re
import subprocess
import sys
import tempfile
from pathlib import Path

from check_license_headers import header_block

REPO_ROOT = Path(__file__).resolve().parent.parent
DIAGRAMS_DIR = REPO_ROOT / "docs" / "diagrams"
MERMAID_CLI = "@mermaid-js/mermaid-cli@11.17.1"
# prefix#url: the prefix is the one the ICONS values use.
ICON_PACKS = [
    "logos#https://unpkg.com/@iconify-json/logos@1.2.21/icons.json",
    "mdi#https://unpkg.com/@iconify-json/mdi@1.2.3/icons.json",
]
# The fill colour of the "?" box Mermaid draws for an icon it could not load.
UNKNOWN_ICON_FILL = "#087ebf"

# Box id in the Mermaid source -> icon. A box with no entry keeps its plain shape.
ICONS = {
    "DEV": "mdi:chip",
    "SW": "mdi:radio-tower",
    "APP": "mdi:cellphone",
    "ADM": "mdi:view-dashboard",
    "VA": "mdi:microphone",
    "MCPC": "mdi:robot",
    "EU": "mdi:account-key",
    "AWS": "logos:aws",
    "IOT": "logos:aws",
    "IOTW": "logos:aws",
    "APIGW": "logos:aws-api-gateway",
    "L": "logos:aws-lambda",
    "FG": "logos:aws-fargate",
    "SQS": "logos:aws-sqs",
    "SNS": "logos:aws-sns",
    "DDB": "logos:aws-dynamodb",
    "S3": "logos:aws-s3",
    "WEB": "logos:aws-cloudfront",
    "COG": "logos:aws-cognito",
    "SES": "logos:aws-ses",
    "KMS": "logos:aws-kms",
}

BOX = re.compile(r'^(\s+)(\w+)\[\(?"(.*)"\)?\]$')


def with_icons(mermaid: str) -> str:
    lines = []
    for line in mermaid.splitlines():
        box = BOX.match(line)
        if box and box.group(2) in ICONS:
            indent, box_id, label = box.groups()
            label = label.replace("<br/>", ": ")
            line = f'{indent}{box_id}@{{ icon: "{ICONS[box_id]}", form: "square", label: "{label}", pos: "b" }}'
        lines.append(line)
    return "\n".join(lines) + "\n"


def source_stamp(diagram: Path) -> str:
    source_hash = hashlib.sha256(diagram.read_bytes()).hexdigest()
    return f"<!-- Rendered from {diagram.name} (sha256 {source_hash}) by make diagrams. Do not edit. -->\n"


def stale_pictures(sources: list[Path]) -> list[Path]:
    stale = []
    for diagram in sources:
        picture = diagram.with_suffix(".svg")
        if not picture.exists() or source_stamp(diagram) not in picture.read_text():
            stale.append(diagram)
    return stale


def render(sources: list[Path]) -> None:
    with tempfile.TemporaryDirectory() as work_dir:
        for diagram in sources:
            source = Path(work_dir) / diagram.name
            source.write_text(with_icons(diagram.read_text()))
            target = diagram.with_suffix(".svg")
            subprocess.run(
                ["npx", "-y", MERMAID_CLI, "-i", str(source), "-o", str(target), "-b", "white", "-q", "--iconPacksNamesAndUrls", *ICON_PACKS],
                check=True,
            )
            picture = target.read_text()
            if UNKNOWN_ICON_FILL in picture:
                target.unlink()
                raise SystemExit(f"{diagram.name}: an icon did not load; check ICON_PACKS and ICONS")
            target.write_text(header_block(str(target)) + source_stamp(diagram) + picture)
            print(f"wrote {target.relative_to(REPO_ROOT)}")


def main() -> int:
    sources = sorted(DIAGRAMS_DIR.glob("*.mmd"))
    if not sources:
        print(f"No .mmd file in {DIAGRAMS_DIR.relative_to(REPO_ROOT)}", file=sys.stderr)
        return 1
    if sys.argv[1:] == ["--check"]:
        stale = stale_pictures(sources)
        for diagram in stale:
            print(f"{diagram.relative_to(REPO_ROOT)} changed without a new picture", file=sys.stderr)
        if stale:
            print("Run `make diagrams` and commit the SVGs.", file=sys.stderr)
        return 1 if stale else 0
    render(sources)
    return 0


if __name__ == "__main__":
    sys.exit(main())
