# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Offline tests for the cached KVS channel and node-group lookups."""

import asyncio
import time

import pytest
from esp_morpheus.sdk import kvs_cache, kvs_viewer


@pytest.fixture(autouse=True)
def cache_in_tmp(tmp_path, monkeypatch):
    monkeypatch.setattr(kvs_cache.paths, 'test_config_dir', lambda: tmp_path)


def test_a_value_is_kept_for_a_day_and_can_be_dropped(monkeypatch):
    kvs_cache.put('k', {'arn': 'a'})
    assert kvs_cache.get('k') == {'arn': 'a'}
    later = time.time() + kvs_cache.MAX_AGE_SECONDS + 1
    monkeypatch.setattr(kvs_cache.time, 'time', lambda: later)
    assert kvs_cache.get('k') is None
    kvs_cache.drop('k')
    assert kvs_cache._load() == {}


class FakeClient:
    """Stands in for KVSStreamingClient: the first run fails before the offer with cached lookups."""
    made = []

    def __init__(self, **kwargs):
        self.fresh_lookup = False
        self.used_cached_channel = False
        self.offer_sent = False
        self.show_video = False
        self.stopped = False
        type(self).made.append(self)

    def channel_cache_key(self):
        return 'channel/r/c'

    async def run(self, duration=None):
        if not self.fresh_lookup:
            self.used_cached_channel = True
            raise ConnectionError('stale endpoint')

    async def stop(self):
        self.stopped = True


def test_stale_cached_lookups_are_dropped_and_looked_up_again(monkeypatch):
    FakeClient.made = []
    monkeypatch.setattr(kvs_viewer, 'KVSStreamingClient', FakeClient)
    kvs_cache.put('channel/r/c', {'arn': 'old'})
    asyncio.run(kvs_viewer.start_kvs_streaming(None, 'c', stats_only=True))
    first, second = FakeClient.made
    assert first.stopped and second.fresh_lookup
    assert kvs_cache.get('channel/r/c') is None


def test_a_failure_after_the_offer_is_not_retried(monkeypatch):
    class SentClient(FakeClient):
        async def run(self, duration=None):
            self.used_cached_channel = self.offer_sent = True
            raise ConnectionError('no answer')

    SentClient.made = []
    monkeypatch.setattr(kvs_viewer, 'KVSStreamingClient', SentClient)
    asyncio.run(kvs_viewer.start_kvs_streaming(None, 'c', stats_only=True))  # logs the error
    assert len(SentClient.made) == 1


def test_camera_stream_caches_the_group_and_refreshes_a_stale_one(monkeypatch):
    from esp_morpheus.cli import (
        nodes,  # noqa: F401  (the command module that does the lookups)
    )

    class User:
        region, username = 'r', 'u'

        def __init__(self, stale=None):
            self.lookups, self.calls, self.stale = 0, [], stale

        def node_group(self, node_id):
            self.lookups += 1
            return 'g-new'

        def get_node_service_credentials(self, node_id, services, group_id=None):
            self.calls.append(group_id)
            assert group_id != self.stale, 'not in that group'
            return {'access_key': 'a', 'secret_key': 's', 'session_token': 't'}

    kvs_cache.put('group/r/u/n-1', 'g-old')
    user = User(stale='g-old')
    nodes._kvs_credentials(user, 'n-1', None)
    assert user.calls == ['g-old', 'g-new'] and kvs_cache.get('group/r/u/n-1') == 'g-new'
    user = User()
    nodes._kvs_credentials(user, 'n-1', None)
    assert user.lookups == 0 and user.calls == ['g-new']
