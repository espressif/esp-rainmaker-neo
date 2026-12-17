# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Values the Go code and the CDK each declare and that must be equal: a drift deploys cleanly and then drops messages or denies calls."""
import os
import re
import sys

import pytest

REPO_ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "../.."))
sys.path.insert(0, os.path.join(REPO_ROOT, "cdk/apps"))

import _bootstrap  # noqa: E402,F401

from src.rmneo.stacks import base_res_constants as core  # noqa: E402


def go_source(path):
    full = os.path.join(REPO_ROOT, path)
    if not os.path.exists(full):
        pytest.skip(f"{path} is not in this checkout")
    with open(full, encoding="utf-8") as f:
        return f.read()


def go_value(path, pattern):
    found = re.search(pattern, go_source(path))
    assert found, f"{path} declares nothing matching {pattern}"
    return found.group(1)


def test_lifecycle_hook_names_match():
    hooks = re.findall(r'Hook\w+\s+Hook = "([a-z-]+)"', go_source("src/rmneo/node/transport/transport.go"))
    assert sorted(hooks) == sorted(core.NODE_LIFECYCLE_HOOK_EVENTS.values())


def test_plugin_name_patterns_match():
    assert go_value("src/rmneo/node/transport/transport.go", r"pluginNameRE = regexp\.MustCompile\(`([^`]+)`\)") == core._NAME_TOKEN.pattern


def test_to_node_function_names_match():
    prefix, suffix = re.search(r'return "([a-z-]+)" \+ name \+ "([a-z-]+)"', go_source("src/rmneo/node/transport/to_plugin.go")).groups()
    assert core.transport_to_node_function_name("custom") == f"{prefix}custom{suffix}"


def test_sidewalk_values_match():
    sidewalk = pytest.importorskip("src.sidewalk.handlers.core")
    transport = "src/sidewalk/transport/transport.go"
    assert go_value(transport, r'\bName = "(\w+)"') == sidewalk.SIDEWALK_TRANSPORT
    assert int(go_value(transport, r"ToNodeMaxAge = (\d+) \* time\.Second")) == sidewalk.SIDEWALK_TO_NODE_MAX_AGE.to_seconds()
    assert go_value("src/sidewalk/handlers/sidewalk_claim/sidewalk_claim_main.go", r'deploymentTagKey = "(\w+)"') == sidewalk.DEPLOYMENT_TAG_KEY
