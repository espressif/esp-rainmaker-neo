# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""KVS lookups that rarely change, kept between runs: a signaling channel's ARN and
endpoints, and the group that holds a node.

Only values that are not secret are kept. Each one is used for up to MAX_AGE_SECONDS;
the caller drops it when a call that used it fails, and looks it up again.
"""

import json
import os
import time

from .. import paths

MAX_AGE_SECONDS = 24 * 3600


def _path():
    return paths.test_config_dir() / 'kvs_cache.json'


def _load():
    try:
        return json.loads(_path().read_text())
    except (OSError, ValueError):
        return {}


def _write(data):
    try:
        path = _path()
        path.parent.mkdir(parents=True, exist_ok=True)
        tmp = path.with_name(path.name + '.tmp')
        tmp.write_text(json.dumps(data))
        os.replace(tmp, path)
    except OSError:
        pass


def get(key):
    """The value stored under key, or None when there is none or it is too old."""
    entry = _load().get(key)
    if not entry or time.time() - entry.get('at', 0) > MAX_AGE_SECONDS:
        return None
    return entry.get('value')


def put(key, value):
    data = _load()
    data[key] = {'at': time.time(), 'value': value}
    _write(data)


def drop(key):
    data = _load()
    if data.pop(key, None) is not None:
        _write(data)
