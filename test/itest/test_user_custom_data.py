# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Integration tests for /v1/user/custom-data: a user's own custom data."""


def test_user_custom_data_round_trip(test_user1, test_user2):
    response = test_user1.patch_custom_data({"last_home": {"v": "g1"}, "units": {"v": {"temp": "C"}}})
    assert response.status_code == 200, response.text
    assert response.json()["units"] == {"v": {"temp": "C"}, "p": {"r": ["usr"], "rw": ["usr"]}}

    response = test_user1.patch_custom_data({"units": {"v": {"wind": "kmh"}}, "last_home": None})
    assert response.status_code == 200, response.text
    assert response.json() == {"units": {"v": {"temp": "C", "wind": "kmh"}, "p": {"r": ["usr"], "rw": ["usr"]}}}

    response = test_user1.get_custom_data(keys=["units"])
    assert response.status_code == 200, response.text
    assert set(response.json()) == {"units"}

    # Negative: another user sees and clears only their own data.
    assert test_user2.get_custom_data().json() == {}
    assert test_user2.clear_custom_data().status_code == 204
    assert "units" in test_user1.get_custom_data().json()

    assert test_user1.clear_custom_data().status_code == 204
    assert test_user1.get_custom_data().json() == {}
