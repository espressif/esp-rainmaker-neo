# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Amazon Sidewalk on the client side: the manufacturing store, the radio codec, and the network.

Shared by the device simulator, the app simulator and the integration tests, so all three exercise
one implementation of each wire format (see docs/en/specs/sidewalk.md).
"""

import base64
import datetime
import json
import math
import re
import struct
import time

import boto3
from cryptography.hazmat.primitives import hashes
from cryptography.hazmat.primitives.asymmetric import ec

from ..outputs import find_output
from .user import verify_failed
from .util import service_param, timezone_param

# --- manufacturing store (MFG TLV v8) -----------------------------------------
# Layout from esp-sidewalk tools/provisioning/sid_provision/run.py: "SID0", a big-endian u32 version,
# then tag u16 | len u16 | value records, each padded with 0xFF to a 4-byte boundary.

MFG_MAGIC = b"SID0"
MFG_TLV_VERSION = 8
MFG_TAG_SMSN = 4
MFG_TAG_PRIV_P256 = 9
MFG_TAG_PUB_P256 = 10
_MFG_WORD = 4
_MFG_ERASED_TAG = 0xFFFF


class MfgError(ValueError):
    """The manufacturing store is not one the device could boot from."""


def parse_mfg_store(blob):
    """{tag: value bytes} for every TLV record in a manufacturing store."""
    blob = bytes(blob)
    if blob[0:4] != MFG_MAGIC:
        raise MfgError("not a Sidewalk manufacturing store (bad magic)")
    version = int.from_bytes(blob[4:8], "big")
    if version != MFG_TLV_VERSION:
        raise MfgError(f"manufacturing store version {version}, want TLV v{MFG_TLV_VERSION}")
    values, pos = {}, 8
    while pos + 4 <= len(blob):
        tag = int.from_bytes(blob[pos:pos + 2], "big")
        if tag == _MFG_ERASED_TAG:
            break
        end = pos + 4 + int.from_bytes(blob[pos + 2:pos + 4], "big")
        if end > len(blob):
            raise MfgError(f"tag {tag} runs past the end of the store")
        if tag in values:
            raise MfgError(f"tag {tag} appears twice")
        values[tag] = blob[pos + 4:end]
        pos = (end + _MFG_WORD - 1) // _MFG_WORD * _MFG_WORD
    return values


def p256_private_key(values):
    """The device's P-256 key from a parsed store, refused unless tag 9 derives tag 10."""
    scalar = values.get(MFG_TAG_PRIV_P256)
    public = values.get(MFG_TAG_PUB_P256)
    if scalar is None or len(scalar) != 32:
        raise MfgError("no 32-byte P-256 private key (tag 9)")
    if public is None or len(public) != 64:
        raise MfgError("no 64-byte P-256 public key (tag 10)")
    try:
        key = ec.derive_private_key(int.from_bytes(scalar, "big"), ec.SECP256R1())
    except ValueError as e:
        raise MfgError(f"tag 9 is not a P-256 scalar: {e}") from None
    nums = key.public_key().public_numbers()
    # The byte order of AWS's key material is undocumented; this catches a wrong guess before a signature leaves the sim.
    if nums.x.to_bytes(32, "big") + nums.y.to_bytes(32, "big") != public:
        raise MfgError("tag 9 does not derive the public key in tag 10")
    return key


def sign_challenge(key, challenge):
    """ECDSA P-256 over sha256(challenge), DER, hex: what node association verifies with ecdsa.VerifyASN1."""
    return key.sign(challenge.encode(), ec.ECDSA(hashes.SHA256())).hex()


# --- radio codec, encode side (port of src/sidewalk/codec) --------------------

# The config field that gives a parameter its codec id, codec.CodeField in Go.
CODE_FIELD = "code"
# Reserved for notifications in reported params, config.NotifyParamsKey in Go.
NOTIFY_PARAMS_KEY = "notify"
METADATA_PARAM_TYPES = frozenset({"esp.param.name"})
LOCATION_SERVICE_TYPE = "esp.service.location"
CONSENT_PARAM_TYPE = "esp.param.consent"
_INT32_MIN, _INT32_MAX = -(1 << 31), (1 << 31) - 1
_CBOR_UINT, _CBOR_NEGINT, _CBOR_MAP = 0x00, 0x20, 0xA0
_CBOR_FALSE, _CBOR_TRUE = 0xF4, 0xF5
_MAX_HALF = 65504.0


class CodecError(ValueError):
    """A config or write outside the codec; the subclasses mirror the Go sentinels."""


class UnsupportedType(CodecError):
    pass


class DuplicateParam(CodecError):
    pass


class ReservedOwner(CodecError):
    pass


class InvalidId(CodecError):
    pass


class DuplicateId(CodecError):
    pass


class InvalidStrs(CodecError):
    pass


class ValueOutOfRange(CodecError):
    pass


class TypeMismatch(CodecError):
    pass


_ASCII_LOWER = str.maketrans("ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz")


def _ascii_lower(s):
    """Lowercase A-Z only, as the cloud and the firmware's strcasecmp compare."""
    return s.translate(_ASCII_LOWER)


_CODE_DIGITS = re.compile(r"[0-9]{1,3}")


def _parse_id(ident, name):
    """A codec id from 0 to 255, given as an int or as the string of 1 to 3 ASCII digits firmware writes: 7, 7.0 (as Go
    reads a stored config's numbers), "7" and "07" -> 7; "", " 7", "+7", "7.0", "0x7", "256", 7.5 and True are
    refused."""
    raw = ident
    if isinstance(ident, str):
        ident = int(ident) if _CODE_DIGITS.fullmatch(ident) else None
    elif isinstance(ident, float) and ident.is_integer():
        ident = int(ident)
    if isinstance(ident, bool) or not isinstance(ident, int) or not 0 <= ident <= 0xFF:
        raise InvalidId(f"{name}: {raw!r}")
    return ident


def _radio_kind(p, name):
    """How a coded parameter travels: (kind, valid_strs for an enum), or (None, None) for one firmware codes that never
    rides the radio, a string with no valid_strs, an object or an array. Any other data type is refused."""
    data_type = p.get("data_type")
    kind = _ascii_lower(data_type) if isinstance(data_type, str) else ""
    if kind in ("bool", "int", "float"):
        return kind, None
    if kind == "string":
        strs = p.get("valid_strs")
        if strs is not None and not (isinstance(strs, list) and all(isinstance(s, str) for s in strs)):
            raise InvalidStrs(f"{name}: {strs!r}")
        return ("enum", strs) if strs else (None, None)
    if kind in ("object", "array"):
        return None, None
    raise UnsupportedType(f"{name} has data type {data_type!r}")


class KeyTable:
    """The node's dictionary, built as the Go codec's BuildKeyTable builds it: each parameter that travels names its
    own id under CODE_FIELD, and both sides use it as given.

    A bool, int or float with a code travels, and so does a string with valid_strs, as its index into them. A parameter
    with no code never travels, nor does a metadata one, a string with no valid_strs, an object or an array; their codes
    are not checked. Refused: a device or service named notify, a parameter declared twice, a code on any other data
    type, malformed valid_strs on a string that would travel, or one that travels with a code that is not an id from 0
    to 255 (see _parse_id) or that another has; "6", "06" and 6 are one id.
    """

    def __init__(self, config):
        self.by_id = {}       # id -> (device, param, kind)
        self.by_name = {}     # (device, param) -> id
        self.valid_strs = {}  # id -> valid_strs, enums only
        declared = set()
        owners = [(d["id"], d.get("params", [])) for d in config.get("devices", [])]
        owners += [(s["id"], s.get("params", [])) for s in config.get("services", [])]
        for owner, params in owners:
            if owner == NOTIFY_PARAMS_KEY:
                raise ReservedOwner(owner)
            for p in params:
                name = f"{owner}.{p['id']}"
                if (owner, p["id"]) in declared:
                    raise DuplicateParam(name)
                declared.add((owner, p["id"]))
                if p.get(CODE_FIELD) is None or p.get("type") in METADATA_PARAM_TYPES:
                    continue
                kind, strs = _radio_kind(p, name)
                if kind is None:
                    continue
                ident = _parse_id(p[CODE_FIELD], name)
                if ident in self.by_id:
                    taken = self.by_id[ident]
                    raise DuplicateId(f"{ident} is {taken[0]}.{taken[1]} and {name}")
                self.by_id[ident] = (owner, p["id"], kind)
                self.by_name[(owner, p["id"])] = ident
                if kind == "enum":
                    self.valid_strs[ident] = list(strs)

    def lookup(self, device, param):
        """(id, kind) for a parameter that travels, else None."""
        ident = self.by_name.get((device, param))
        if ident is None:
            return None
        return ident, self.by_id[ident][2]


def _head(major, n):
    if n < 24:
        return bytes([major | n])
    if n <= 0xFF:
        return bytes([major | 24, n])
    if n <= 0xFFFF:
        return bytes([major | 25]) + n.to_bytes(2, "big")
    return bytes([major | 26]) + n.to_bytes(4, "big")


def _encode_value(kind, value, name, strs=None):
    if kind == "bool":
        if not isinstance(value, bool):
            raise TypeMismatch(f"{name} is bool")
        return bytes([_CBOR_TRUE if value else _CBOR_FALSE])
    if kind == "enum":
        if not isinstance(value, str):
            raise TypeMismatch(f"{name} is enum")
        # Exact match; a string listed twice travels as its first index.
        if value not in strs:
            raise ValueOutOfRange(f"{name}: {value!r}")
        return _head(_CBOR_UINT, strs.index(value))
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        raise TypeMismatch(f"{name} is {kind}")
    if kind == "float":
        # Half precision both ways, rounded to nearest, ties to even.
        if abs(value) > _MAX_HALF or not math.isfinite(value):
            raise ValueOutOfRange(name)
        return b"\xf9" + struct.pack(">e", value)
    if not _INT32_MIN <= value <= _INT32_MAX or value != int(value):
        raise ValueOutOfRange(name)
    value = int(value)
    return _head(_CBOR_NEGINT, -1 - value) if value < 0 else _head(_CBOR_UINT, value)


def encode_frame(table, params):
    """{device: {param: value}} -> single-frame message, a bare CBOR map: with Switch 1.Power at code 1,
    {"Switch 1": {"Power": True}} -> a1 01 f5."""
    entries = []
    for device, values in params.items():
        for param, value in values.items():
            found = table.lookup(device, param)
            if found is None:
                raise UnsupportedType(f"{device}.{param} cannot travel")
            ident, kind = found
            entries.append((ident, _encode_value(kind, value, f"{device}.{param}", table.valid_strs.get(ident))))
    # Ascending ids are the RFC 8949 deterministic order, so one write has one encoding.
    entries.sort()
    out = _head(_CBOR_MAP, len(entries))
    for ident, encoded in entries:
        out += _head(_CBOR_UINT, ident) + encoded
    return out


# --- the network --------------------------------------------------------------

FROM_NODE_MESSAGE_TYPE = "CUSTOM_COMMAND_ID_NOTIFY"


class SidewalkRadio:
    """What AWS IoT Wireless does for a device: carry its from-node messages, and the positions it resolves, to their destinations.

    Publishing to the destination topic stands in for the network, so it proves rule -> from-node function ->
    shadow, not AWS's own hand-off. Uses ambient AWS credentials in the radio region the stack reports.
    """

    def __init__(self, radio_region, destination_name, location_destination_name=None):
        if not radio_region or not destination_name:
            raise RuntimeError("the rmng-sidewalk-wireless outputs SidewalkRadioRegion and SidewalkDestinationName are "
                               "missing; redeploy the sidewalk group")
        self.region = radio_region
        self.wireless = boto3.client("iotwireless", region_name=radio_region)
        self.location_destination_name = location_destination_name
        self.topic = self._topic(destination_name)
        self._location_topic = None
        # The radio region's broker, not the deployment's: a from-node message published anywhere else reaches no rule.
        endpoint = boto3.client("iot", region_name=radio_region).describe_endpoint(
            endpointType="iot:Data-ATS")["endpointAddress"]
        self.data = boto3.client("iot-data", region_name=radio_region, endpoint_url=f"https://{endpoint}")
        self._seq = 0

    @classmethod
    def from_outputs(cls, outputs):
        # Every home's wireless stack sits in us-east-1, so one outputs file can hold several; read this home's, or messages reach another home's rule.
        home = find_output(outputs.get("rmng-base", {}), "StackRegion")
        scoped = outputs.get(f"rmng-sidewalk-wireless-{home}", {}) if home else outputs
        return cls(find_output(scoped, "SidewalkRadioRegion"), find_output(scoped, "SidewalkDestinationName"),
                   find_output(scoped, "SidewalkLocationDestinationName"))

    @property
    def location_topic(self):
        """The location destination's topic, read on first use, so a deployment without one still runs every other command."""
        if self._location_topic is None:
            if not self.location_destination_name:
                raise RuntimeError("the rmng-sidewalk-wireless output SidewalkLocationDestinationName is missing; "
                                   "redeploy the sidewalk group")
            self._location_topic = self._topic(self.location_destination_name)
        return self._location_topic

    def _topic(self, destination_name):
        dest = self.wireless.get_destination(Name=destination_name)
        if dest["ExpressionType"] != "MqttTopic":
            raise RuntimeError(f"destination {destination_name} targets a {dest['ExpressionType']}, not a topic")
        return dest["Expression"]

    def positioning(self, wireless_device_id):
        """Where AWS sends a device's frames and its resolved positions: (from-node destination, location destination, or None while positioning is off)."""
        device = self.wireless.get_wireless_device(Identifier=wireless_device_id, IdentifierType="WirelessDeviceId")
        if device.get("Positioning") != "Enabled":
            return device["DestinationName"], None
        return device["DestinationName"], device.get("Sidewalk", {}).get("Positioning", {}).get("DestinationName")

    def turn_off_positioning(self, wireless_device_id):
        """Turns AWS positioning off, as on a device minted before the claim turned it on."""
        self.wireless.update_wireless_device(Id=wireless_device_id, Positioning="Disabled")

    def wireless_device_id(self, smsn):
        """The wireless device AWS knows by this manufacturing serial, or None."""
        for spelling in (smsn.hex().upper(), smsn.hex()):
            try:
                return self.wireless.get_wireless_device(
                    Identifier=spelling, IdentifierType="SidewalkManufacturingSn")["Id"]
            except self.wireless.exceptions.ResourceNotFoundException:
                continue
        return None

    def device_exists(self, wireless_device_id):
        try:
            self.wireless.get_wireless_device(Identifier=wireless_device_id, IdentifierType="WirelessDeviceId")
            return True
        except self.wireless.exceptions.ResourceNotFoundException:
            return False

    def delete_device(self, wireless_device_id):
        """Delete a wireless device; one already gone is not an error."""
        try:
            self.wireless.delete_wireless_device(Id=wireless_device_id)
        except self.wireless.exceptions.ResourceNotFoundException:
            pass

    def publish_from_node(self, wireless_device_id, frame, sent_at=None, link_type="LoRa"):
        """Publish what IoT Wireless sends to the destination topic; PayloadData is base64(hex(frame)), AWS's documented shape."""
        self._seq += 1
        sent_at = sent_at or datetime.datetime.now(datetime.UTC)
        event = {
            "PayloadData": base64.b64encode(frame.hex().encode()).decode(),
            "WirelessDeviceId": wireless_device_id,
            "WirelessMetadata": {"Sidewalk": {
                "Seq": self._seq,
                "MessageType": FROM_NODE_MESSAGE_TYPE,
                "Timestamp": sent_at.astimezone(datetime.UTC).strftime("%Y-%m-%dT%H:%M:%S.%fZ"),
                "Rssi": -60,
                "LinkType": link_type,
            }},
        }
        self.data.publish(topic=self.topic, qos=1, payload=json.dumps(event).encode())
        return event

    def publish_location(self, wireless_device_id, latitude, longitude, altitude=None, resolved_at=None):
        """Publish the position AWS IoT Wireless sends to the location destination's topic once it resolves a device's location: a GeoJSON Point, longitude first, in AWS's documented shape."""
        self._seq += 1
        resolved_at = resolved_at or datetime.datetime.now(datetime.UTC)
        properties = {
            "measurementType": "Wi-Fi",
            "horizontalAccuracy": 16,
            "timestamp": resolved_at.astimezone(datetime.UTC).strftime("%Y-%m-%dT%H:%M:%S.%fZ"),
        }
        # The cloud keeps a measured altitude only beside a vertical accuracy other than 0.
        if altitude is not None:
            properties["verticalAccuracy"] = 17.2
        event = {
            "coordinates": [longitude, latitude] + ([] if altitude is None else [altitude]),
            "WirelessDeviceId": wireless_device_id,
            "type": "Point",
            "properties": properties,
            "WirelessMetaData": {"Sidewalk": {"linkType": "LoRa", "seq": self._seq}},
        }
        self.data.publish(topic=self.location_topic, qos=1, payload=json.dumps(event).encode())
        return event


# --- provisioning -------------------------------------------------------------

# Every claim issues a certificate, and association verifies against the thing's listing, which lags the attach.
ASSOC_ATTEMPTS = 10
ASSOC_RETRY_INTERVAL = 3
_ASSOC_NOT_VERIFIED = verify_failed(401)


def _associate(user, group_id, link):
    """Associate link into group_id, retrying a 401 while the claim's certificate is not yet listed; returns the
    attempts made. Raises RuntimeError with the last failure."""
    for attempt in range(1, ASSOC_ATTEMPTS + 1):
        failure = user.do_user_node_assoc(link, group_id)
        if not failure:
            return attempt
        if failure != _ASSOC_NOT_VERIFIED or attempt == ASSOC_ATTEMPTS:
            raise RuntimeError(f"association failed: {failure}")
        time.sleep(ASSOC_RETRY_INTERVAL)


def consent_param(config):
    """Where a config keeps the location consent: (service id, param id) of its esp.param.consent, or None when it has none."""
    return service_param(config, CONSENT_PARAM_TYPE)


def provision_sidewalk(user, group_id, link, timezone=None):
    """What the phone app does with a Sidewalk device over Bluetooth; returns the app's setup record.

    `link` is the device end (the simulator, or one day a BLE transport): read_mac, read_config, write_credentials,
    write_node_id, write_certificate, node_thing_name, sign_challenge and write_timezone. After association the
    timezone, when given and the config has a timezone param, is written to the device, then the config is uploaded.
    The cloud gets the timezone from util.write_timezone, once the user's MQTT session covers the group.
    Raises RuntimeError naming the step that failed.
    """
    mac = link.read_mac()
    config = link.read_config()
    claim = user.sidewalk_claim(mac)
    # Credentials before the node id: a device holding a node id and no credentials looks provisioned and is not.
    link.write_credentials(claim["mfg_binary"])
    link.write_node_id(claim["node_id"])
    # The device stores it and still signs with its Sidewalk key; the cloud verifies that signature against it.
    link.write_certificate(claim["certificate"], claim["ca_certificate"])

    assoc_attempts = _associate(user, group_id, link)
    # As the Wi-Fi setup does, a device whose config has no timezone param is not given one.
    if timezone and timezone_param(config):
        link.write_timezone(timezone)
    resp = user.put_node_config(group_id, claim["node_id"], config)
    if resp.status_code != 200:
        raise RuntimeError(f"config upload failed ({resp.status_code}): {resp.text}")
    return {
        "node_id": claim["node_id"],
        "group_id": group_id,
        "mac_addr": mac,
        "certificate": claim["certificate"],
        "config": config,
        "assoc_attempts": assoc_attempts,
    }
