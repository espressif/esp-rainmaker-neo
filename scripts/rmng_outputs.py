# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Stable alias for :mod:`esp_morpheus.outputs`, where the code now lives.

The CDK apps and the pytest suite import this path, so it is supported rather than transitional.
Binding the module object itself, rather than re-exporting its names, keeps the two paths the same
module: one class object, so isinstance holds across them, and private names stay reachable.

Because this file's own location identifies the checkout, it puts cli/src on `sys.path` when esp-morpheus is not installed, so a deploy needs no CLI install, and pins the repo root, which the package otherwise infers from the CWD.
"""

import importlib.util
import os
import sys

_REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))

if importlib.util.find_spec('esp_morpheus') is None:
    sys.path.insert(0, os.path.join(_REPO_ROOT, 'cli', 'src'))

from esp_morpheus import paths as _paths  # noqa: E402

_paths.set_repo_root(_REPO_ROOT)

import esp_morpheus.outputs as _target  # noqa: E402
from esp_morpheus.outputs import *  # noqa: E402,F401,F403

sys.modules[__name__] = _target
