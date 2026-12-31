# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""The keys a simulated node can hold, and the hash each one signs over."""
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, rsa

# The name is what `--key-type` and `gen-device` take. 'ec' and 'rsa' are the P-256 and RSA-2048 keys firmware in the field holds.
KEY_TYPES = ('ec', 'rsa', 'ec521', 'rsa3072')

_STRONG_RSA_BITS = 3072


def generate_private_key(key_type):
    if key_type == 'ec':
        return ec.generate_private_key(ec.SECP256R1())
    if key_type == 'ec521':
        return ec.generate_private_key(ec.SECP521R1())
    if key_type == 'rsa':
        return rsa.generate_private_key(public_exponent=65537, key_size=2048)
    if key_type == 'rsa3072':
        return rsa.generate_private_key(public_exponent=65537, key_size=_STRONG_RSA_BITS)
    raise ValueError(f"Invalid key type {key_type!r}. Use one of {', '.join(KEY_TYPES)}.")


def signing_hash(private_key):
    """The hash a node holding this key signs over, the pairing the cloud verifies with (cryptopolicy.ChallengeDigest): SHA-512 for P-521, SHA-384 for P-384 and RSA of 3072 bits or more, SHA-256 otherwise."""
    if isinstance(private_key, rsa.RSAPrivateKey):
        return hashes.SHA384() if private_key.key_size >= _STRONG_RSA_BITS else hashes.SHA256()
    if private_key.curve.name == 'secp521r1':
        return hashes.SHA512()
    if private_key.curve.name == 'secp384r1':
        return hashes.SHA384()
    return hashes.SHA256()


def private_key_pem(private_key):
    # mqtt_connection_builder takes an EC key only in the traditional OpenSSL format.
    is_ec = isinstance(private_key, ec.EllipticCurvePrivateKey)
    return private_key.private_bytes(
        encoding=serialization.Encoding.PEM,
        format=serialization.PrivateFormat.TraditionalOpenSSL if is_ec else serialization.PrivateFormat.PKCS8,
        encryption_algorithm=serialization.NoEncryption(),
    ).decode('utf-8')
