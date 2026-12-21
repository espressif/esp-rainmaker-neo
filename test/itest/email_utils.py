# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Mailpit addresses and connection details for the integration tests.

The Mailpit API client lives in :mod:`esp_morpheus.sdk.mailpit` and the SES identity flow in
:mod:`esp_morpheus.sdk.ses`; both take the connection as an argument. This module supplies the itest
connection and the pytest-xdist address scheme that neither of them knows about.
"""

import os
import threading
import uuid

from esp_morpheus.sdk import mailpit, ses

from test.itest.config_sources import describe_sources, load_json_config

# Mailpit connection details resolve from this repo's file, then the env blob, then the
# superproject's copy — see config_sources.
ITEST_CONFIG_REL_PATH = "itest/itest_config.json"
ITEST_CONFIG_ENV_VAR = "RMNG_ITEST_CONFIG_JSON"

# Per-(worker, role) auto-incrementing counters for deterministic Mailpit addresses. Deterministic
# addresses let a user be reused across runs (fast re-auth vs. re-creation); keying by role keeps the
# admin and regular-user sequences disjoint so a regular signup never inherits an admin's stale record.
_user_email_counters: dict[str, int] = {}
_user_email_lock = threading.Lock()


def _load_itest_config() -> dict:
    return load_json_config(ITEST_CONFIG_REL_PATH, ITEST_CONFIG_ENV_VAR)


def _get_mailpit_connection() -> mailpit.Mailpit | None:
    """Mailpit base URL + catch-all domain (+ optional basic auth); None when no source supplies both
    required values. Nothing is defaulted: a baked-in host would point a run at someone else's inbox.
    """
    cfg = _load_itest_config()
    base_url = cfg.get("mailpit_url", "")
    domain = cfg.get("mailpit_domain", "")
    if not base_url or not domain:
        print(f"Warning: Mailpit not configured ({describe_sources(ITEST_CONFIG_REL_PATH, ITEST_CONFIG_ENV_VAR)})")
        return None
    return mailpit.Mailpit(base_url.rstrip("/"), domain,
                           cfg.get("mailpit_user", ""), cfg.get("mailpit_pass", ""))


def is_email_service_available() -> bool:
    """True when the connection is configured and the Mailpit server answers."""
    conn = _get_mailpit_connection()
    return bool(conn) and mailpit.server_reachable(conn)


def generate_mailpit_email(user_index: int | None = None, is_admin: bool = False) -> str | None:
    """
    Generate a deterministic Mailpit email address, namespaced by role.

    Deterministic (per pytest-xdist worker + auto-incrementing index) so a user can be reused across
    runs. The 'user'/'admin' role segment keeps the two sequences disjoint, so a regular signup never
    reuses an address a prior admin test created (which would inherit a stale admin DB record).

    Args:
        user_index: Explicit index (1, 2, …). If None, auto-increments per (worker, role).
        is_admin: True for admin-pool signups, False for regular users. Selects the address namespace.

    Returns:
        Email address string, or None if the email service / connection is unavailable.

    Email format: neo-test-{worker_id}-{role}-{index}@{mailpit_domain}, the leading tag coming from
    mailpit.address() — the Mailpit domain is one inbox shared with every other suite on that server.
    """
    conn = _get_mailpit_connection()
    if not conn or not mailpit.server_reachable(conn):
        print("Mailpit email service is not available")
        return None

    # PYTEST_XDIST_WORKER is set by pytest-xdist (e.g., "gw0", "gw1", "master")
    worker_id = os.environ.get("PYTEST_XDIST_WORKER", "master")
    role = "admin" if is_admin else "user"

    if user_index is None:
        key = f"{worker_id}-{role}"
        with _user_email_lock:
            user_index = _user_email_counters.get(key, 0) + 1
            _user_email_counters[key] = user_index

    server_email = mailpit.address(f"test-{worker_id}-{role}-{user_index}", conn)
    print(f"Using Mailpit email: {server_email} (worker: {worker_id}, role: {role})")
    return server_email


def generate_mailpit_email_specific(email_prefix: str) -> str | None:
    """Build a fixed, caller-chosen Mailpit address `neo-<email_prefix>@<mailpit_domain>`.

    Unlike generate_mailpit_email(), which auto-increments a fresh inbox, this returns a stable
    address for an explicit prefix. Returns None if Mailpit is not configured.
    """
    conn = _get_mailpit_connection()
    if not conn or not mailpit.server_reachable(conn):
        return None
    return mailpit.address(email_prefix, conn)


def generate_otp_recipient_email(user_index=None, is_admin=False):
    """A Mailpit address that sandbox SES can DELIVER to — for flows that send via SES (the OTP
    login). Verifies the deterministic address as an SES identity on first use (one-time per
    address, persists across runs; a fast status check afterwards). Flows whose email goes out
    via Cognito (signup verification) use plain generate_mailpit_email — no SES identity needed.
    """
    email = generate_mailpit_email(user_index=user_index, is_admin=is_admin)
    if email:
        ensure_ses_verified(email)
    return email


def ensure_ses_verified(email: str, region: str | None = None) -> bool:
    """Make sure sandbox SES can deliver to `email`, following the verification link out of the
    Mailpit inbox so no one has to click it."""
    conn = _get_mailpit_connection()
    if not conn:
        return False
    return ses.ensure_verified(email, region, confirm=lambda since: mailpit.follow_link(
        conn, ses.VERIFICATION_LINK_PATTERN,
        recipient_email=email, since_timestamp=since))


def generate_test_password() -> str:
    """A fresh password per call, so no credential that can sign in to a deployed pool is ever a
    literal in the source tree. Nothing needs it to be stable: every fixture that provisions a user
    also sets the password, and the value is used only within that run.
    """
    return f"It-{uuid.uuid4().hex}-Aa1!"


def generate_random_email() -> str:
    """Generate a unique, collision-safe email address that needs NO Mailpit connection.

    Used by fixtures that only need a user to *exist* (the backend lambda force-creates
    and confirms the user in Cognito — it never reads an emailed verification code), so
    a mailbox that can be read is not required. Only signup-verification and
    forgot-password tests, which consume an emailed code, need generate_mailpit_email().

    Format: test-{worker_id}-{uuid-hex}@example.com
        worker_id (from PYTEST_XDIST_WORKER, default "master") is included only for
        readability when debugging parallel runs; uniqueness comes from the random uuid4 token.
    """
    worker_id = os.environ.get("PYTEST_XDIST_WORKER", "master")
    token = uuid.uuid4().hex[:12]
    return f"test-{worker_id}-{token}@example.com"


def get_link_from_server(link_pattern: str, recipient_email: str | None = None,
                         since_timestamp: float | None = None, max_retries: int = 8,
                         retry_delay: float = 3.0) -> str | None:
    """Read the latest link matching `link_pattern` out of the Mailpit inbox."""
    conn = _get_mailpit_connection()
    if not conn:
        return None
    return mailpit.find_link(conn, link_pattern, recipient_email=recipient_email,
                             since_timestamp=since_timestamp, max_retries=max_retries,
                             retry_delay=retry_delay)


def get_verification_code_from_server(max_retries: int = 5, retry_delay: float = 3.0,
                                      timeout: float = 60.0,
                                      since_timestamp: float | None = None,
                                      recipient_email: str | None = None) -> str | None:
    """Wait for the emailed numeric code and return it, or None on timeout.

    Args:
        max_retries: Maximum number of retry attempts
        retry_delay: Delay between retries in seconds
        timeout: Maximum time to wait for email in seconds
        since_timestamp: Only look for emails sent after this timestamp (Unix epoch)
        recipient_email: If set, only consider emails sent to this address (avoids cross-test pollution when parallel)
    """
    conn = _get_mailpit_connection()
    if not conn:
        return None
    return mailpit.read_verification_code(conn, max_retries=max_retries,
                                          retry_delay=retry_delay, timeout=timeout,
                                          since_timestamp=since_timestamp,
                                          recipient_email=recipient_email)


def delete_mailpit_message(message_id: str) -> bool:
    """Delete one Mailpit message by ID."""
    conn = _get_mailpit_connection()
    if not conn:
        return False
    return mailpit.delete_message(conn, message_id)


def delete_mailpit_messages_for_email(email: str) -> int:
    """Delete every message sent to `email` and return how many went."""
    conn = _get_mailpit_connection()
    if not conn:
        return 0
    return mailpit.delete_messages_for_email(conn, email)
