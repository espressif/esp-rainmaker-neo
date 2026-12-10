# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Offline tests for the KVS viewer's bitrate and loss statistics."""

from types import SimpleNamespace

from esp_morpheus.sdk.kvs_viewer import VideoStatistics, inbound_rtp_stats


def _report(packets, lost, nbytes):
    # The shape of aiortc's receiver.getStats(): three entries carry packetsReceived.
    return {
        'in': SimpleNamespace(type='inbound-rtp', packetsReceived=packets, packetsLost=lost, bytesReceived=nbytes),
        'tr': SimpleNamespace(type='transport', packetsReceived=packets + 40, bytesReceived=nbytes + 9000),
        'cp': SimpleNamespace(type='candidate-pair', packetsReceived=0),
    }


def test_only_the_inbound_rtp_entry_is_used():
    assert inbound_rtp_stats(_report(10, 0, 1000)).type == 'inbound-rtp'
    assert inbound_rtp_stats({'tr': SimpleNamespace(type='transport', packetsReceived=5)}) is None


def test_bitrate_and_loss_come_from_the_interval(monkeypatch):
    clock = [100.0]
    monkeypatch.setattr('esp_morpheus.sdk.kvs_viewer.time.time', lambda: clock[0])
    stats = VideoStatistics()

    first = inbound_rtp_stats(_report(1000, 10, 1_000_000))
    stats.update_rtp_stats(first.packetsReceived, first.packetsLost, first.bytesReceived)
    clock[0] += 2.0
    stats.get_stats_string()

    second = inbound_rtp_stats(_report(1900, 110, 1_500_000))
    stats.update_rtp_stats(second.packetsReceived, second.packetsLost, second.bytesReceived)
    clock[0] += 2.0
    line = stats.get_stats_string()

    # 500 000 bytes in 2 s is 2.0 Mbit/s; 100 lost of 1000 sent is 10%.
    assert 'Bitrate: ~2.0 Mbps' in line
    assert 'Loss: 10.0%' in line
