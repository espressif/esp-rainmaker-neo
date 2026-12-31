# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""A Sidewalk device: what the phone app writes to it over Bluetooth, and what it sends over the radio.

State lives in a directory so the app simulator (which provisions it) and the device shell (which sends
from it) can be separate processes. mfg.bin holds the device's private keys: it is written 0600 into a
0700 directory, under the gitignored .sim/ in a checkout and the user cache dir otherwise, and never printed.
"""

import json
import os
import pathlib
import re
import secrets

from cryptography import x509

from .. import paths
from ..sdk import sidewalk, util

STATE_FILE = 'device.json'
MFG_FILE = 'mfg.bin'
DEFAULT_CONFIG = 'node_config_sidewalk_light.json'
_NAME = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]{0,63}')
_MAC = re.compile(r'(?:[0-9A-F]{12}|[0-9A-F]{16})')


def normalize_mac(mac):
    """The claim API's spelling: "aa:bb:cc:dd:ee:ff" -> "AABBCCDDEEFF"; ValueError unless 12 or 16 hex digits."""
    normalized = re.sub(r'[:.\-]', '', mac).upper()
    if not _MAC.fullmatch(normalized):
        raise ValueError(f"{mac!r} is not a MAC address")
    return normalized


def random_mac():
    """A locally administered MAC (0x02 first octet), so it can never be a real device's."""
    return '02' + secrets.token_hex(5).upper()


_ZERO = {'bool': False, 'int': 0, 'float': 0.0}


def initial_params(config):
    """What a freshly flashed device holds: a Name is its device's id, the location consent true, a bool, int or float its bounds' min or zero, and any other param nothing until it is written. {"devices": [{"id": "Light", "params": [Power: bool]}]} -> {"Light": {"Power": False}}."""
    out = {}
    for owner in config.get('devices', []) + config.get('services', []):
        values = {}
        for p in owner.get('params', []):
            kind = str(p.get('data_type', '')).lower()
            if p.get('type') in sidewalk.METADATA_PARAM_TYPES:
                values[p['id']] = owner['id']
            elif p.get('type') == sidewalk.CONSENT_PARAM_TYPE:
                values[p['id']] = True
            elif kind in _ZERO:
                values[p['id']] = (p.get('bounds') or {}).get('min', _ZERO[kind])
        if values:
            out[owner['id']] = values
    return out


def state_dir_for(name):
    """Where the simulator named `name` keeps its state."""
    if not _NAME.fullmatch(name):
        raise ValueError(f"{name!r} is not a simulator name (letters, digits, '.', '_' or '-')")
    return paths.sim_cache_dir('sidewalk') / name


def _write_private(path, data):
    """Write `data` readable by the owner only; the temp file is created 0600, so no window exists."""
    tmp = path.with_name(path.name + '.tmp')
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, 'wb') as f:
        f.write(data)
    os.chmod(tmp, 0o600)
    os.replace(tmp, path)


class SidewalkDeviceSim:
    """One simulated Sidewalk device, bound to its state directory.

    Duck-types the device end User.do_user_node_assoc expects (node_thing_name, sign_challenge), so association
    runs through the same SDK call a Wi-Fi node uses.
    """

    def __init__(self, state_dir, radio=None, outputs=None):
        self.state_dir = pathlib.Path(state_dir)
        if not (self.state_dir / STATE_FILE).is_file():
            raise FileNotFoundError(f"no Sidewalk simulator state in {self.state_dir}; create it with --init")
        self._radio = radio
        self._outputs = outputs
        self._key = None

    @classmethod
    def create(cls, state_dir, config, mac=None, **kwargs):
        """A new, unprovisioned device holding `config` (the node config it would send over BLE)."""
        state_dir = pathlib.Path(state_dir)
        if (state_dir / STATE_FILE).exists():
            raise FileExistsError(f"{state_dir} already holds a simulator")
        state_dir.mkdir(parents=True, exist_ok=True)
        os.chmod(state_dir, 0o700)
        state = {'mac_addr': normalize_mac(mac) if mac else random_mac(), 'config': config,
                 'params': initial_params(config)}
        (state_dir / STATE_FILE).write_text(json.dumps(state, indent=2))
        return cls(state_dir, **kwargs)

    @staticmethod
    def default_config():
        return json.loads((paths.data_dir() / DEFAULT_CONFIG).read_text())

    def __repr__(self):
        return f"SidewalkDeviceSim({self.state_dir})"

    # --- state ----------------------------------------------------------------

    def _state(self):
        return json.loads((self.state_dir / STATE_FILE).read_text())

    def _save(self, state):
        (self.state_dir / STATE_FILE).write_text(json.dumps(state, indent=2))

    @property
    def _mfg_path(self):
        return self.state_dir / MFG_FILE

    def _values(self):
        if not self._mfg_path.is_file():
            return None
        return sidewalk.parse_mfg_store(self._mfg_path.read_bytes())

    def _signing_key(self):
        if self._key is None:
            values = self._values()
            if values is not None:
                self._key = sidewalk.p256_private_key(values)
        return self._key

    # --- the BLE link: what the phone app reads and writes ---------------------

    def read_mac(self):
        return self._state()['mac_addr']

    def read_config(self):
        return self._state()['config']

    def read_params(self):
        """The params the device holds, {device: {param: value}}, which the app uploads at setup."""
        state = self._state()
        return state.get('params', initial_params(state['config']))

    def write_timezone(self, tz):
        """Set the device's timezone, its time service's esp.param.tz; ValueError when its config has none."""
        state = self._state()
        found = util.timezone_param(state['config'])
        if found is None:
            raise ValueError("the device's config has no timezone param")
        params = state.get('params', initial_params(state['config']))
        params.setdefault(found[0], {})[found[1]] = tz
        state['params'] = params
        self._save(state)

    def write_credentials(self, mfg_binary):
        """Store a manufacturing store, refusing one whose key the device could not use."""
        values = sidewalk.parse_mfg_store(mfg_binary)
        key = sidewalk.p256_private_key(values)
        _write_private(self._mfg_path, bytes(mfg_binary))
        self._key = key
        # New credentials are a new identity: the old node id, radio id and certificate no longer describe this device.
        state = self._state()
        for stale in ('node_id', 'wireless_device_id', 'certificate', 'ca_certificate'):
            state.pop(stale, None)
        self._save(state)

    def write_node_id(self, node_id):
        if self._signing_key() is None:
            raise RuntimeError("write the credentials before the node id")
        if not node_id:
            raise ValueError("empty node id")
        state = self._state()
        state['node_id'] = node_id
        self._save(state)

    def write_certificate(self, certificate, ca_certificate):
        """Store the claim's certificate and its CA's, refusing one for another key. Stored only: the device never
        presents it, and signs the association challenge with its Sidewalk key."""
        key = self._signing_key()
        if key is None:
            raise RuntimeError("write the credentials before the certificate")
        cert = x509.load_pem_x509_certificate(certificate.encode())
        x509.load_pem_x509_certificate(ca_certificate.encode())
        if cert.public_key().public_numbers() != key.public_key().public_numbers():
            raise ValueError("the certificate is not for this device's key")
        state = self._state()
        state['certificate'], state['ca_certificate'] = certificate, ca_certificate
        self._save(state)

    @property
    def certificate(self):
        return self._state().get('certificate')

    @property
    def ca_certificate(self):
        return self._state().get('ca_certificate')

    @property
    def node_thing_name(self):
        return self._state().get('node_id')

    def sign_challenge(self, challenge):
        """Hex DER signature, or None when the device holds no credentials (association reads None as failure)."""
        key = self._signing_key()
        return sidewalk.sign_challenge(key, challenge) if key else None

    # --- the radio -------------------------------------------------------------

    @property
    def radio(self):
        if self._radio is None:
            self._radio = sidewalk.SidewalkRadio.from_outputs(self._outputs or {})
        return self._radio

    @property
    def wireless_device_id(self):
        """The id AWS knows this device by, resolved from the SMSN in its store the way the network does."""
        state = self._state()
        if state.get('wireless_device_id'):
            return state['wireless_device_id']
        values = self._values()
        if values is None or sidewalk.MFG_TAG_SMSN not in values:
            raise RuntimeError("the device holds no credentials yet")
        found = self.radio.wireless_device_id(values[sidewalk.MFG_TAG_SMSN])
        if not found:
            raise RuntimeError("AWS IoT Wireless knows no device with this manufacturing serial")
        state['wireless_device_id'] = found
        self._save(state)
        return found

    def encode(self, params):
        return sidewalk.encode_frame(sidewalk.KeyTable(self.read_config()), params)

    def send(self, params, sent_at=None):
        """Send {device: {param: value}} as one from-node message, and hold the values sent; returns the published event."""
        frame = self.encode(params)
        event = self.radio.publish_from_node(self.wireless_device_id, frame, sent_at=sent_at)
        state = self._state()
        held = state.get('params', initial_params(state['config']))
        for device, values in params.items():
            held.setdefault(device, {}).update(values)
        state['params'] = held
        self._save(state)
        return event

    def send_location(self, latitude, longitude, altitude=None, resolved_at=None):
        """Have AWS report this device at a position; ValueError when its config has no location service, or while it holds the consent as withheld, when a device sends no location."""
        config = self.read_config()
        if not any(service.get('type') == sidewalk.LOCATION_SERVICE_TYPE for service in config.get('services', [])):
            raise ValueError("the device's config has no location service")
        found = sidewalk.consent_param(config)
        if found and self.read_params().get(found[0], {}).get(found[1]) is False:
            raise ValueError("the device's location consent is withheld")
        return self.radio.publish_location(self.wireless_device_id, latitude, longitude, altitude, resolved_at)

    def status(self):
        """What the device would show on a debug console. Never the store's contents."""
        state = self._state()
        table = sidewalk.KeyTable(state['config'])
        return {
            'mac_addr': state['mac_addr'],
            'node_id': state.get('node_id'),
            'has_credentials': self._mfg_path.is_file(),
            'has_certificate': bool(state.get('certificate')),
            'wireless_device_id': state.get('wireless_device_id'),
            'params': {f"{d}.{p}": f"{i:#04x} {k}" for i, (d, p, k) in sorted(table.by_id.items())},
        }

    # --- sims.run ------------------------------------------------------------

    def start(self):
        return True

    def stop(self):
        pass
