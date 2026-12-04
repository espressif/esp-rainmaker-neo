# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""View a camera's live video with WebRTC signaling over the node's Local Control service: LAN only, no KVS signaling channel and no ICE servers.

Ported from esp-rainmaker-cli rmaker_lib/local_streaming.py. The media path is kvs_viewer's.
"""

import asyncio
import json
import logging
import time
import uuid

from . import kvs_viewer
from .local_ctrl import LocalControlError, LocalControlSession
from .local_signaling_proto import rmaker_webrtc_signal_pb2 as pb

log = logging.getLogger(__name__)

SIGNAL_ENDPOINT = 'webrtc_signal'
PROTOCOL_VERSION = 1
# The device reassembles a fragmented request; 2 KB per fragment is what the firmware is tested with.
FRAGMENT_SIZE = 2048
# The device routes only peers with this prefix to Local Control signaling.
PEER_ID_PREFIX = 'local-morpheus-'
POLL_INTERVAL = 0.3
CONNECT_TIMEOUT = 30


def _payload(**fields):
    return pb.WebrtcSignalPayload(version=PROTOCOL_VERSION, **fields)


class LocalSignalingClient:
    """The "webrtc_signal" endpoint: offer, ICE candidates and polls, each reply carrying any answer or candidates the device has queued."""

    def __init__(self, session: LocalControlSession):
        self.session = session

    def _exchange(self, data):
        return pb.WebrtcSignalPayload.FromString(self.session.request(SIGNAL_ENDPOINT, data))

    def _send(self, msg):
        """Send MSG, fragmenting a large request and reassembling a fragmented reply."""
        data = msg.SerializeToString()
        if len(data) <= FRAGMENT_SIZE:
            reply = self._exchange(data)
        else:
            for offset in range(0, len(data), FRAGMENT_SIZE):
                fragment = pb.FragmentInfo(offset=offset, total_len=len(data), data=data[offset:offset + FRAGMENT_SIZE])
                reply = self._exchange(_payload(fragment=fragment).SerializeToString())

        if not (reply.HasField('fragment') and reply.fragment.total_len and reply.fragment.data):
            return reply
        total = reply.fragment.total_len
        buffer = bytearray(total)
        received = 0
        while True:
            chunk = reply.fragment.data
            if reply.fragment.offset != received or not chunk:
                raise LocalControlError(f"expected a reply fragment at offset {received}")
            buffer[received:received + len(chunk)] = chunk
            received += len(chunk)
            if received >= total:
                return pb.WebrtcSignalPayload.FromString(bytes(buffer))
            reply = self._exchange(_payload(fragment=pb.FragmentInfo(offset=received, total_len=total)).SerializeToString())

    @staticmethod
    def messages(pb_messages):
        """Signaling messages as dicts: {"type": "answer", "sdp": ...} or {"type": "ice_candidate", "candidate": ...}."""
        out = []
        for m in pb_messages:
            if m.type == pb.TypeAnswer:
                out.append({'type': 'answer', 'sdp': m.session_desc.sdp})
            elif m.type == pb.TypeIceCandidateMsg:
                out.append({'type': 'ice_candidate', 'candidate': m.ice_candidate_json})
        return out

    def offer(self, peer_id, sdp):
        reply = self._send(_payload(msg=pb.TypeCmdOffer, cmd_offer=pb.CmdOffer(
            peer_id=peer_id, offer=pb.SessionDescription(sdp=sdp, type='offer'))))
        if reply.resp_offer.status != pb.Success:
            raise LocalControlError(f"offer refused: {pb.WebrtcSignalStatus.Name(reply.resp_offer.status)}")
        return self.messages(reply.resp_offer.messages)

    def ice_candidate(self, peer_id, candidate):
        reply = self._send(_payload(msg=pb.TypeCmdIceCandidate, cmd_ice_candidate=pb.CmdIceCandidate(
            peer_id=peer_id, payload=json.dumps(candidate))))
        return self.messages(reply.resp_ice_candidate.messages)

    def poll(self, peer_id):
        reply = self._send(_payload(msg=pb.TypeCmdPoll, cmd_poll=pb.CmdPoll(peer_id=peer_id)))
        return self.messages(reply.resp_poll.messages)


def wire_sdp(sdp):
    """The offer as the KVS WebRTC SDK on the device accepts it, like kvs_viewer's: trickle ICE advertised, one ice-ufrag/pwd for the BUNDLE group and sha-256 fingerprints only.

    aiortc keeps its own SDP; only the copy sent to the device changes.
    """
    sep = '\r\n' if '\r\n' in sdp else '\n'
    lines = sdp.split(sep)
    ufrag = next((ln for ln in lines if ln.startswith('a=ice-ufrag:')), None)
    pwd = next((ln for ln in lines if ln.startswith('a=ice-pwd:')), None)
    has_trickle = any('a=ice-options:trickle' in ln for ln in lines)
    out = []
    for line in lines:
        if line.startswith(('a=fingerprint:sha-384', 'a=fingerprint:sha-512')):
            continue
        if ufrag and line.startswith('a=ice-ufrag:'):
            line = ufrag
        elif pwd and line.startswith('a=ice-pwd:'):
            line = pwd
        out.append(line)
        if not has_trickle and line.startswith('t='):
            out.append('a=ice-options:trickle')
            has_trickle = True
    return sep.join(out)


def first_media_candidates(sdp):
    """The a=candidate lines of the first media section, with its mid: the device's single BUNDLE transport pairs with these."""
    mid, candidates, media = '0', [], 0
    for line in sdp.splitlines():
        if line.startswith('m='):
            media += 1
            if media > 1:
                break
        elif media == 1 and line.startswith('a=mid:'):
            mid = line[len('a=mid:'):]
        elif media == 1 and line.startswith('a=candidate:'):
            candidates.append(line[2:])
    return [{'candidate': c, 'sdpMid': mid, 'sdpMLineIndex': 0} for c in candidates]


class LocalStreamingClient(kvs_viewer.KVSStreamingClient):
    """kvs_viewer's viewer with Local Control signaling in place of the KVS signaling channel; run(), the frame loop and stop() are inherited."""

    def __init__(self, signaling: LocalSignalingClient, show_video: bool | None = None, save_path: str | None = None):
        # The base __init__ builds a boto3 KVS client, which local signaling never uses.
        if not kvs_viewer.AIORTC_AVAILABLE:
            raise ImportError(f"aiortc is required for streaming ({kvs_viewer.AIORTC_IMPORT_ERROR}). "
                              "Install the camera extra: pip install 'esp-morpheus[camera]'")
        self.signaling = signaling
        self.peer_id = f"{PEER_ID_PREFIX}{uuid.uuid4().hex[:8]}"
        self.save_path = save_path
        self.show_video = kvs_viewer.CV2_AVAILABLE if show_video is None else show_video
        self.stats_callback = None
        self.stats = kvs_viewer.VideoStatistics()
        self.peer_connection = None
        self.video_track_handler = None
        self.running = False
        self._frame_task = None
        self._stream_start_time = None
        self._duration = None
        self._answered = False
        self.connect_seconds = None

    async def _signal(self, call, *args):
        """Run a blocking signaling request off the event loop, so aiortc keeps answering STUN meanwhile."""
        return await asyncio.to_thread(call, self.peer_id, *args)

    async def _handle(self, messages):
        for msg in messages:
            if msg['type'] == 'answer' and not self._answered:
                await self.peer_connection.setRemoteDescription(
                    kvs_viewer.RTCSessionDescription(sdp=msg['sdp'], type='answer'))
                self._answered = True
                log.info("Answer received")
            elif msg['type'] == 'ice_candidate':
                try:
                    data = json.loads(msg['candidate'])
                    candidate = kvs_viewer.candidate_from_sdp(data['candidate'].removeprefix('candidate:'))
                    candidate.sdpMid = data.get('sdpMid', '0')
                    candidate.sdpMLineIndex = data.get('sdpMLineIndex', 0)
                    await self.peer_connection.addIceCandidate(candidate)
                except (ValueError, KeyError, TypeError) as e:
                    log.warning(f"Skipping a remote ICE candidate: {e}")

    async def connect(self):
        pc = kvs_viewer.RTCPeerConnection(configuration=kvs_viewer.RTCConfiguration(iceServers=[]))
        self.peer_connection = pc

        @pc.on('connectionstatechange')
        async def on_connectionstatechange():
            log.info(f"Connection state: {pc.connectionState} (ICE: {pc.iceConnectionState})")
            if pc.connectionState == 'connected':
                self.running = True
                if self._frame_task is None:
                    self._frame_task = asyncio.create_task(self._consume_video_frames())
            elif pc.connectionState == 'closed':
                self.running = False

        @pc.on('track')
        def on_track(track):
            if track.kind == 'video':
                self.video_track_handler = kvs_viewer.KVSViewerTrack(
                    self.stats, self.show_video, self.save_path, remote_track=track)

        pc.addTransceiver('video', direction='recvonly')
        pc.addTransceiver('audio', direction='recvonly')
        await pc.setLocalDescription(await pc.createOffer())

        started = time.monotonic()
        await self._handle(await self._signal(self.signaling.offer, wire_sdp(pc.localDescription.sdp)))
        log.info(f"Offer accepted (peer {self.peer_id})")
        for candidate in first_media_candidates(pc.localDescription.sdp):
            await self._handle(await self._signal(self.signaling.ice_candidate, candidate))

        while pc.connectionState != 'connected':
            if pc.connectionState in ('failed', 'closed'):
                raise LocalControlError(f"WebRTC connection {pc.connectionState} (ICE: {pc.iceConnectionState})")
            if time.monotonic() - started > CONNECT_TIMEOUT:
                state = 'no answer' if not self._answered else f"ICE {pc.iceConnectionState}"
                raise LocalControlError(f"not connected within {CONNECT_TIMEOUT}s ({state})")
            await asyncio.sleep(POLL_INTERVAL)
            await self._handle(await self._signal(self.signaling.poll))
        self.connect_seconds = time.monotonic() - started


async def start_local_streaming(host, port, pop='', username=None, save_path=None, duration=None, stats_only=False):
    """Stream from the camera whose Local Control service is at HOST:PORT.

    Raises LocalControlError when no stream could be set up, so a caller can fall back to KVS signaling; once connected, it streams like start_kvs_streaming.
    """
    session = LocalControlSession(host, port, pop=pop, username=username)
    client = None
    try:
        try:
            await asyncio.to_thread(session.open)
            client = LocalStreamingClient(LocalSignalingClient(session), show_video=False if stats_only else None,
                                          save_path=save_path)
            await client.connect()
        except Exception as e:
            if client and client.peer_connection:
                await client.peer_connection.close()
            if isinstance(e, LocalControlError):
                raise
            raise LocalControlError(f"{type(e).__name__}: {e}") from e
        print(f"Connected over Local Control signaling in {client.connect_seconds:.2f}s (peer {client.peer_id})")
        if client.show_video:
            print("Video display enabled. Press 'q' in the video window or Ctrl+C to stop.\n")
        else:
            print("Stats-only mode. Press Ctrl+C to stop streaming.\n")
        try:
            if duration:
                await asyncio.wait_for(client.run(duration=duration), timeout=duration + 60)
            else:
                await client.run()
        except TimeoutError:
            print(f"\nStream duration ({duration}s) reached.")
        except (KeyboardInterrupt, asyncio.CancelledError):
            print("\nStopping stream...")
        except Exception as e:
            log.error(f"Streaming error: {e}")
        finally:
            await client.stop()
    finally:
        session.close()
