# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Offline tests for Local Control signaling: PoP lookup, discovery, fragmentation and the offer SDP."""

import asyncio

import pytest
from esp_morpheus.sdk import local_ctrl, local_viewer
from esp_morpheus.sdk.local_signaling_proto import rmaker_webrtc_signal_pb2 as pb

CONFIG = {'services': [
    {'id': 'Time', 'type': 'esp.service.time', 'params': [{'id': 'TZ', 'type': 'esp.param.tz'}]},
    {'id': 'LC', 'type': 'esp.service.local_control', 'params': [
        {'id': 'T', 'type': 'esp.param.local_control_type'},
        {'id': 'P', 'type': 'esp.param.local_control_pop'},
        {'id': 'U', 'type': 'esp.param.local_control_username'}]}]}
PARAMS = {'LC': {'T': 2, 'P': 'pop-value', 'U': 'wifiprov'}, 'Time': {'TZ': 'UTC'}}


def test_local_control_params_are_found_by_type_not_by_name():
    info = local_ctrl.parse_local_control_info(CONFIG, PARAMS)
    assert (info.pop, info.username, info.sec_type) == ('pop-value', 'wifiprov', 2)
    assert 'pop-value' not in repr(info)


def test_a_node_without_local_control_has_no_info():
    assert local_ctrl.parse_local_control_info({'services': CONFIG['services'][:1]}, PARAMS) is None


class _ShadowUser:
    def __init__(self, connected=False):
        self.mqtt_connection = object() if connected else None
        self.calls = []

    def node_group(self, node_id):
        return 'g1'

    def get_node_config(self, group_id, subgroup_id, node_id):
        return CONFIG

    def mqtt_connect(self):
        self.calls.append('connect')
        return True

    def mqtt_disconnect_and_wait(self):
        self.calls.append('disconnect')

    def get_named_shadow(self, node_id, shadow_name):
        self.calls.append(shadow_name)
        return {'state': {'reported': {'params': PARAMS}}}


def test_the_pop_comes_from_the_params_shadow_over_a_connection_opened_only_for_it():
    user = _ShadowUser()
    assert local_ctrl.fetch_local_control_info(user, 'n1').pop == 'pop-value'
    assert user.calls == ['connect', 'params-g1', 'disconnect']

    user = _ShadowUser(connected=True)
    local_ctrl.fetch_local_control_info(user, 'n1')
    assert user.calls == ['params-g1']


def test_an_explicit_host_skips_mdns():
    def lookup(node_id):
        raise AssertionError('mDNS asked')
    assert local_ctrl.resolve_endpoint('n1', host='10.0.0.2', lookup=lookup) == ('10.0.0.2', 8080)
    assert local_ctrl.resolve_endpoint('n1', host='10.0.0.2', port=62080, lookup=lookup) == ('10.0.0.2', 62080)


def test_mdns_gives_the_port_and_the_node_hostname_is_the_fallback():
    assert local_ctrl.resolve_endpoint('n1', lookup=lambda n: ('10.0.0.3', 62080)) == ('10.0.0.3', 62080)
    assert local_ctrl.resolve_endpoint('n1', port=9000, lookup=lambda n: ('10.0.0.3', 62080)) == ('10.0.0.3', 9000)
    assert local_ctrl.resolve_endpoint('n1', lookup=lambda n: None) == ('n1.local', 8080)


class _FakeDevice:
    """The firmware's fragment handling: acks inbound fragments and serves a large reply in FRAGMENT_SIZE chunks."""

    def __init__(self, reply_sdp):
        self.reply_sdp = reply_sdp
        self.inbound = bytearray()
        self.outbound = b''
        self.requests = []

    def _fragment_reply(self, offset):
        chunk = self.outbound[offset:offset + 4096]
        return pb.WebrtcSignalPayload(version=1, fragment=pb.FragmentInfo(
            offset=offset, total_len=len(self.outbound), data=chunk)).SerializeToString()

    def request(self, endpoint, data):
        assert endpoint == 'webrtc_signal'
        msg = pb.WebrtcSignalPayload.FromString(data)
        self.requests.append(msg)
        if msg.HasField('fragment') and msg.fragment.data:
            self.inbound += msg.fragment.data
            if len(self.inbound) < msg.fragment.total_len:
                return pb.WebrtcSignalPayload(version=1, fragment=pb.FragmentInfo(
                    offset=len(self.inbound), total_len=msg.fragment.total_len)).SerializeToString()
            msg = pb.WebrtcSignalPayload.FromString(bytes(self.inbound))
        elif msg.HasField('fragment') and msg.fragment.offset:
            return self._fragment_reply(msg.fragment.offset)
        assert msg.cmd_offer.peer_id.startswith('local-')
        answer = pb.SignalingMessage(type=pb.TypeAnswer, session_desc=pb.SessionDescription(
            sdp=self.reply_sdp, type='answer'))
        self.offer_sdp = msg.cmd_offer.offer.sdp
        self.outbound = pb.WebrtcSignalPayload(version=1, msg=pb.TypeRespOffer, resp_offer=pb.RespOffer(
            status=pb.Success, peer_id=msg.cmd_offer.peer_id, messages=[answer])).SerializeToString()
        return self._fragment_reply(0) if len(self.outbound) > 4096 else self.outbound


def test_a_large_offer_and_a_large_reply_are_fragmented_both_ways():
    device = _FakeDevice(reply_sdp='a' * 9000)
    messages = local_viewer.LocalSignalingClient(device).offer('local-morpheus-1', 'o' * 5000)
    assert device.offer_sdp == 'o' * 5000
    assert messages == [{'type': 'answer', 'sdp': 'a' * 9000}]
    assert len(device.requests) == 3 + 2


def test_a_small_offer_goes_in_one_request():
    device = _FakeDevice(reply_sdp='answer')
    local_viewer.LocalSignalingClient(device).offer('local-morpheus-1', 'offer')
    assert len(device.requests) == 1


def test_a_refused_offer_raises():
    class Refusing:
        def request(self, endpoint, data):
            return pb.WebrtcSignalPayload(version=1, resp_offer=pb.RespOffer(status=pb.InvalidParam)).SerializeToString()
    with pytest.raises(local_ctrl.LocalControlError, match='InvalidParam'):
        local_viewer.LocalSignalingClient(Refusing()).offer('local-morpheus-1', 'offer')


SDP = '\r\n'.join([
    'v=0', 't=0 0', 'a=group:BUNDLE 0 1',
    'm=video 9 UDP/TLS/RTP/SAVPF 96', 'a=mid:0', 'a=ice-ufrag:aaaa', 'a=ice-pwd:pw-a',
    'a=fingerprint:sha-256 AA', 'a=fingerprint:sha-384 BB', 'a=candidate:1 1 udp 1 10.0.0.1 5000 typ host',
    'm=audio 9 UDP/TLS/RTP/SAVPF 111', 'a=mid:1', 'a=ice-ufrag:bbbb', 'a=ice-pwd:pw-b',
    'a=fingerprint:sha-512 CC', 'a=candidate:2 1 udp 1 10.0.0.1 5001 typ host', ''])


def test_the_wire_offer_has_one_ice_credential_sha256_only_and_trickle():
    lines = local_viewer.wire_sdp(SDP).split('\r\n')
    assert lines[2] == 'a=ice-options:trickle'
    assert [ln for ln in lines if ln.startswith('a=ice-ufrag:')] == ['a=ice-ufrag:aaaa'] * 2
    assert [ln for ln in lines if ln.startswith('a=ice-pwd:')] == ['a=ice-pwd:pw-a'] * 2
    assert [ln for ln in lines if ln.startswith('a=fingerprint')] == ['a=fingerprint:sha-256 AA']


def test_only_the_first_media_sections_candidates_are_sent():
    assert local_viewer.first_media_candidates(SDP) == [
        {'candidate': 'candidate:1 1 udp 1 10.0.0.1 5000 typ host', 'sdpMid': '0', 'sdpMLineIndex': 0}]


def test_any_setup_failure_is_a_local_control_error(monkeypatch):
    def broken_open(self):
        raise RuntimeError('esp_prov could not be fetched')
    monkeypatch.setattr(local_ctrl.LocalControlSession, 'open', broken_open)
    with pytest.raises(local_ctrl.LocalControlError, match='esp_prov could not be fetched'):
        asyncio.run(local_viewer.start_local_streaming('192.0.2.1', 8080, pop='p'))
