# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Offline tests for the camera-stream start-up shortcuts."""

import asyncio
import os
import time

import aioice
from esp_morpheus.cli import context
from esp_morpheus.sdk import kvs_viewer
from esp_morpheus.sdk.user import User


def test_cors_check_is_skipped_when_turned_off():
    user = User.__new__(User)
    user.verify_cors = False
    # Returns before any request: there is no API URL or session to use.
    assert user._verify_cors('/v1/user/nodes', intended_method='GET') is None


def test_a_missed_config_fetch_is_not_retried_for_a_day(tmp_path):
    path = tmp_path / 'test_config.json'
    assert not context._recently_missed(path)
    context._note_miss(path)
    assert context._recently_missed(path)
    stale = time.time() - context.CONFIG_FETCH_RETRY_SECONDS - 60
    os.utime(context._miss_marker(path), (stale, stale))
    assert not context._recently_missed(path)


def test_ice_gathering_waits_at_most_the_cap(monkeypatch):
    seen = []

    async def fake_gather(self, component, addresses, timeout=5):
        seen.append(timeout)
        return []

    monkeypatch.setattr(aioice.Connection, 'get_component_candidates', fake_gather)
    kvs_viewer._cap_ice_gathering()
    kvs_viewer._cap_ice_gathering()  # a second call does not wrap twice
    asyncio.run(aioice.Connection.get_component_candidates(None, component=1, addresses=[]))
    assert seen == [kvs_viewer.ICE_GATHER_TIMEOUT_S]
