# SPDX-FileCopyrightText: 2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""The device keys the simulators hold, and the hash each signs over."""
import pytest
from cryptography import x509
from cryptography.hazmat.primitives.asymmetric import ec, rsa
from esp_morpheus.sdk import keys
from esp_morpheus.sdk.device import generate_key_and_cert
from esp_morpheus.sdk.user import User


@pytest.mark.parametrize("key_type,hash_name", [
    ("ec", "sha256"),
    ("rsa", "sha256"),
    ("ec521", "sha512"),
    ("rsa3072", "sha384"),
])
def test_each_key_type_signs_over_the_hash_the_cloud_verifies_with(key_type, hash_name):
    assert keys.signing_hash(keys.generate_private_key(key_type)).name == hash_name


def test_a_p384_key_signs_over_sha384():
    assert keys.signing_hash(ec.generate_private_key(ec.SECP384R1())).name == "sha384"


def test_an_unknown_key_type_is_refused():
    with pytest.raises(ValueError):
        keys.generate_private_key("dsa")


@pytest.mark.parametrize("key_type", keys.KEY_TYPES)
def test_a_generated_device_certificate_and_claim_csr_carry_the_key_type(key_type):
    _, cert_chain_pem = generate_key_and_cert("node_test", key_type)
    csr_pem, _ = User.generate_claim_csr(key_type=key_type)
    public_keys = [
        x509.load_pem_x509_certificate(cert_chain_pem.encode()).public_key(),
        x509.load_pem_x509_csr(csr_pem.encode()).public_key(),
    ]
    for public_key in public_keys:
        if key_type == "ec":
            assert public_key.curve.name == "secp256r1"
        elif key_type == "ec521":
            assert public_key.curve.name == "secp521r1"
        else:
            assert isinstance(public_key, rsa.RSAPublicKey)
            assert public_key.key_size == (3072 if key_type == "rsa3072" else 2048)
    assert x509.load_pem_x509_csr(csr_pem.encode()).is_signature_valid
