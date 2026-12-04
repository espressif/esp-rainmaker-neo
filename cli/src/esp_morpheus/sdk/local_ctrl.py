# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""A node's Local Control service on the LAN: finding it, its PoP and an encrypted protocomm session."""

import json
import logging
import threading
from dataclasses import dataclass, field
from http.client import HTTPConnection, HTTPException

log = logging.getLogger(__name__)

MDNS_SERVICE_TYPE = '_esp_rmaker_ctrl._tcp.local.'
DEFAULT_PORT = 8080
SESSION_ENDPOINT = 'rmaker_local_ctrl/session'
VERSION_ENDPOINT = 'rmaker_local_ctrl/version'
DEFAULT_SEC2_USERNAME = 'wifiprov'

SERVICE_TYPE = 'esp.service.local_control'
POP_PARAM_TYPE = 'esp.param.local_control_pop'
USERNAME_PARAM_TYPE = 'esp.param.local_control_username'
SEC_TYPE_PARAM_TYPE = 'esp.param.local_control_type'


class LocalControlError(RuntimeError):
    """The node's Local Control service could not be found, reached or authenticated."""


@dataclass
class LocalControlInfo:
    """What the node reports about its Local Control service. The PoP stays out of repr so it never reaches a log."""
    pop: str | None = field(default=None, repr=False)
    username: str | None = None
    sec_type: int | None = None


def parse_local_control_info(config, params):
    """Read the Local Control service from a node config and its reported params, or None when the node has none.

    Params are matched by type, since ids are per node: a service "Local Control" with param "POP" of type esp.param.local_control_pop and params {"Local Control": {"POP": "abcd1234"}} -> pop "abcd1234".
    """
    service = next((s for s in (config or {}).get('services') or [] if s.get('type') == SERVICE_TYPE), None)
    if service is None:
        return None
    ids = {p.get('type'): p.get('id') for p in service.get('params') or []}
    values = (params or {}).get(service.get('id')) or {}
    return LocalControlInfo(pop=values.get(ids.get(POP_PARAM_TYPE)),
                            username=values.get(ids.get(USERNAME_PARAM_TYPE)),
                            sec_type=values.get(ids.get(SEC_TYPE_PARAM_TYPE)))


def fetch_local_control_info(user, node_id, group_id=None):
    """Read NODE_ID's Local Control PoP and username from the cloud: the service from its config, the values from its params shadow.

    Opens the user's MQTT connection for the shadow read when none is open, and closes it again. Returns None when the node has no Local Control service.
    """
    group_id = group_id or user.node_group(node_id)
    if not group_id:
        raise LocalControlError(f"node {node_id} is in none of this user's groups")
    config = user.get_node_config(group_id, None, node_id)
    if not config:
        raise LocalControlError(f"could not read the config of node {node_id}")
    if parse_local_control_info(config, {}) is None:
        return None

    opened = not user.mqtt_connection
    if opened and not user.mqtt_connect():
        raise LocalControlError('could not open an MQTT connection to read the node params')
    try:
        shadow = user.get_named_shadow(node_id, f"params-{group_id}")
    finally:
        if opened:
            user.mqtt_disconnect_and_wait()
    if not shadow:
        raise LocalControlError(f"could not read the params of node {node_id}")
    params = shadow.get('state', {}).get('reported', {}).get('params')
    return parse_local_control_info(config, params)


def mdns_lookup(node_id, timeout=3.0):
    """Find NODE_ID's Local Control service by mDNS and return (address, port), or None.

    The node advertises its id as the instance name; a split-mode camera's port (62080) is known only from this record. Returns None without zeroconf installed.
    """
    try:
        from zeroconf import Zeroconf
    except ImportError:
        log.info("zeroconf is not installed; skipping mDNS discovery")
        return None
    zc = Zeroconf()
    try:
        info = zc.get_service_info(MDNS_SERVICE_TYPE, f"{node_id}.{MDNS_SERVICE_TYPE}", timeout=int(timeout * 1000))
    finally:
        zc.close()
    if info is None:
        return None
    addresses = info.parsed_addresses()
    if not addresses:
        return None
    ipv4 = [a for a in addresses if ':' not in a]
    return (ipv4 or addresses)[0], info.port


def resolve_endpoint(node_id, host=None, port=None, lookup=None):
    """Where NODE_ID's Local Control service listens, as (host, port).

    An explicit host wins. Otherwise mDNS is asked, and "<node_id>.local" on the default port is the last resort: ("n1", None, None) with no mDNS answer -> ("n1.local", 8080).
    """
    if host:
        return host, port or DEFAULT_PORT
    found = (lookup or mdns_lookup)(node_id)
    if found:
        return found[0], port or found[1]
    return f"{node_id}.local", port or DEFAULT_PORT


class LocalControlSession:
    """One protocomm session with a node's Local Control HTTP server, encrypted with Security 0, 1 or 2.

    The device keeps the session by its cookie and Security 2 counts nonces on both sides, so requests are serialised and a failed one ends the session.
    """

    def __init__(self, host, port, pop='', username=DEFAULT_SEC2_USERNAME, timeout=10):
        self.host = host
        self.port = port
        self.pop = pop or ''
        self.username = username or DEFAULT_SEC2_USERNAME
        self.timeout = timeout
        self.sec_ver = None
        self._conn = None
        self._cookie = None
        self._security = None
        self._lock = threading.Lock()

    def _post(self, endpoint, data):
        headers = {'Content-type': 'application/x-www-form-urlencoded', 'Accept': 'text/plain'}
        if self._cookie:
            headers['Cookie'] = self._cookie
        try:
            self._conn.request('POST', f"/{endpoint}", data, headers)
            response = self._conn.getresponse()
            body = response.read()
        except (OSError, HTTPException) as e:
            self.close()
            raise LocalControlError(f"{self.host}:{self.port}/{endpoint}: {e}") from e
        cookie = response.getheader('Set-Cookie')
        if cookie:
            self._cookie = cookie
        if response.status != 200:
            raise LocalControlError(f"{self.host}:{self.port}/{endpoint} answered HTTP {response.status}")
        return body

    def open(self):
        """Read the device's security scheme from the version endpoint and run the handshake."""
        from ..sims import prov_ble
        prov_ble.ensure_esp_prov()

        self._conn = HTTPConnection(self.host, self.port, timeout=self.timeout)
        try:
            version = json.loads(self._post(VERSION_ENDPOINT, b'---'))['rmaker_local_ctrl']
        except (ValueError, KeyError, TypeError) as e:
            raise LocalControlError(f"{self.host}:{self.port} is not a RainMaker Local Control server") from e
        self.sec_ver = int(version.get('sec_ver', 0))
        sec_patch_ver = int(version.get('sec_patch_ver', 0))
        log.info(f"Local Control {version.get('ver')} at {self.host}:{self.port}, security {self.sec_ver}")
        if self.sec_ver == 2 and not self.pop:
            raise LocalControlError("the node uses Security 2 and no PoP is known")

        self._security = prov_ble.esp_prov.get_security(self.sec_ver, sec_patch_ver, self.username, self.pop, self.pop)
        if self._security is None:
            raise LocalControlError(f"unsupported Local Control security version {self.sec_ver}")
        response = None
        try:
            while (request := self._security.security_session(response)) is not None:
                response = self._post(SESSION_ENDPOINT, request.encode('latin-1')).decode('latin-1')
        except Exception as e:
            self.close()
            raise LocalControlError(f"Local Control handshake failed, check the PoP ({e})") from e
        log.info("Local Control session established")

    def request(self, endpoint, data):
        """Encrypt DATA, post it to ENDPOINT and return the decrypted reply."""
        with self._lock:
            if self._security is None:
                raise LocalControlError("Local Control session is not open")
            reply = self._post(endpoint, self._security.encrypt_data(data))
            return self._security.decrypt_data(reply)

    def close(self):
        if self._conn is not None:
            self._conn.close()
        self._conn = None
        self._security = None
