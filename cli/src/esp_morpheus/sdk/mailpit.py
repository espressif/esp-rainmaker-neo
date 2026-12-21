# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Client for a Mailpit test-mail server.

Every entry point takes a :class:`Mailpit` connection, so this module holds no opinion about where
the URL and credentials live: the CLI reads its own config, the integration tests read theirs.

Mailpit catches every address on its domain into one shared inbox, so a recipient address is the
only thing separating one test's mail from another's — and from another suite's, since nothing stops
two projects pointing at the same server. Every lookup here is therefore scoped by recipient.
"""

import base64
import re
import time
from datetime import datetime
from html import unescape
from typing import NamedTuple

import requests

# Leads the local part of every address this product mints — see address().
ADDRESS_NAMESPACE = "neo"

_LIST_LIMIT = 50

_ANCHOR_RE = re.compile(r"(?is)<a\b[^>]*?href\s*=\s*(\"|')(.*?)\1")
_URL_RE = re.compile(r"https?://[^\s<>\"'\)\]]+")

_reachable: set = set()


class Mailpit(NamedTuple):
    """Where the Mailpit server is and how to talk to it.

    `domain` is the catch-all domain whose MX points at this server — the one `address()` mints on.
    `username`/`password` are empty when the server runs without basic auth.
    """
    base_url: str
    domain: str
    username: str = ""
    password: str = ""


def headers(conn: Mailpit) -> dict:
    """Basic-auth header, or no header at all for an unauthenticated server."""
    if not conn.username:
        return {}
    token = base64.b64encode(f"{conn.username}:{conn.password}".encode()).decode("ascii")
    return {"Authorization": f"Basic {token}"}


def address(prefix: str, conn: Mailpit) -> str:
    """The namespaced address ``neo-<prefix>@<domain>``, lowercased and DNS-safe:
    ``address("test-gw0-user-1", conn)`` -> ``"neo-test-gw0-user-1@mailpit.espressif.com"``.

    The namespace is what keeps this product's mail apart from every other suite pointed at the same
    server. Mailosaur gave that for free in the domain (``@<server_id>.mailosaur.net``); a Mailpit
    domain is one shared catch-all, so it has to live in the local part — and the addresses below are
    deterministic and low-entropy, exactly the sort another project would pick independently.
    """
    return f"{ADDRESS_NAMESPACE}-{prefix}".lower().replace("_", "-") + f"@{conn.domain}"


def server_reachable(conn: Mailpit) -> bool:
    """Probe the Mailpit server once.

    Only success is cached. A timeout or a throttle when many pytest-xdist workers probe at once
    must not poison the worker, so the next call simply re-probes.
    """
    if conn.base_url in _reachable:
        return True
    url = f"{conn.base_url}/api/v1/info"
    try:
        response = requests.get(url, headers=headers(conn), timeout=15)
        if response.status_code == 200:
            _reachable.add(conn.base_url)
            return True
        print(f"Mailpit probe failed ({url}): HTTP {response.status_code}: {response.text[:300]}")
    except requests.exceptions.RequestException as e:
        print(f"Mailpit probe failed ({url}): {type(e).__name__}: {e}")
    return False


def _links_from_html(html_body: str) -> list:
    """Hrefs out of the anchors, entity-decoded — a raw ``&amp;`` in a query string breaks the URL."""
    return [{"href": unescape(m.group(2))} for m in _ANCHOR_RE.finditer(html_body or "")]


def _links_from_text(text_body: str) -> list:
    return [{"href": m.group(0)} for m in _URL_RE.finditer(text_body or "")]


def _normalize(raw: dict) -> dict:
    """Mailpit's message JSON in the shape the readers below expect:
    ``{"id", "to": [{"email"}], "received", "subject", "text"/"html": {"body", "links"}}``.
    """
    html_body = raw.get("HTML") or ""
    text_body = raw.get("Text") or ""
    return {
        "id": raw.get("ID"),
        "to": [{"email": a.get("Address")} for a in (raw.get("To") or []) if a.get("Address")],
        "received": raw.get("Created") or raw.get("Date"),
        "subject": raw.get("Subject"),
        "html": {"body": html_body, "links": _links_from_html(html_body)},
        "text": {"body": text_body, "links": _links_from_text(text_body)},
    }


def _summaries(conn: Mailpit, recipient_email: str | None = None,
               since_timestamp: float | None = None) -> list:
    """Message summaries, newest first. Returns [] on any API error.

    Mailpit narrows by recipient server-side, which matters because the inbox is shared across every
    suite pointed at this server — listing it whole and filtering here would not scale.
    """
    if recipient_email:
        path, params = "/api/v1/search", {
            "query": f'to:"{recipient_email.replace(chr(34), "")}"', "limit": _LIST_LIMIT}
    else:
        path, params = "/api/v1/messages", {"limit": _LIST_LIMIT}

    try:
        resp = requests.get(f"{conn.base_url}{path}", headers=headers(conn),
                            params=params, timeout=15)
        if resp.status_code != 200:
            return []
        messages = resp.json().get("messages", [])
    except requests.exceptions.RequestException as e:
        print(f"Error connecting to Mailpit: {e}")
        return []

    if recipient_email:
        # The query is a text match, so confirm the address rather than trusting a substring hit.
        rl = recipient_email.lower()
        messages = [m for m in messages
                    if any((a.get("Address") or "").lower() == rl for a in (m.get("To") or []))]
    if since_timestamp:
        kept = []
        for m in messages:
            rcv = m.get("Created") or m.get("Date")
            try:
                if not rcv or datetime.fromisoformat(rcv.replace("Z", "+00:00")).timestamp() > since_timestamp:
                    kept.append(m)
            except Exception:
                kept.append(m)  # unparseable timestamp: keep to be safe
        messages = kept
    return messages


def fetch_messages(conn: Mailpit, recipient_email: str | None = None,
                   since_timestamp: float | None = None) -> list:
    """Return hydrated (full) messages, newest first, filtered by recipient and arrival time. One
    poll, no retry — callers that wait for delivery loop over this. Returns [] on any API error.
    """
    hydrated = []
    for msg in _summaries(conn, recipient_email, since_timestamp):
        mid = msg.get("ID")
        if not mid:
            continue
        try:
            full = requests.get(f"{conn.base_url}/api/v1/message/{mid}",
                                headers=headers(conn), timeout=15)
        except requests.exceptions.RequestException:
            continue
        if full.status_code == 200:
            hydrated.append(_normalize(full.json()))
    return hydrated


def message_body_text(data: dict) -> str:
    """Best-effort plaintext body of a hydrated message (text, else de-tagged HTML).

    A tag becomes a space, never nothing: ``<p>code is 48405273</p><a>Verify`` stripped to nothing
    reads as ``48405273Verify``, and the `\\b` every code pattern below is anchored on then fails on
    the digit-letter join. Cognito's mail carries no text part, so this is the only body there is.
    """
    body = (data.get("text") or {}).get("body", "")
    if not body:
        html_body = (data.get("html") or {}).get("body", "")
        if html_body:
            body = unescape(re.sub(r"<[^>]+>", " ", html_body))
    return body


def extract_verification_code(body_text: str) -> str | None:
    """Extract a numeric verification code from email body text.

    Codes are not all six digits. This repo's own sign-up template sends six, but
    Cognito's managed template for passwordless EMAIL_OTP sign-in ("Your authentication
    code is 48405273") sends eight, and a `\\d{6}` pattern silently returns the first
    six of those — a code that looks perfectly well-formed and that Cognito rejects as
    a CodeMismatchException, which reads like a broken OTP flow rather than a broken
    parser. Every pattern is therefore bounded by `\\b` on both sides, so a run of
    digits is matched whole or not at all.
    """
    if not body_text:
        return None

    code_patterns = [
        r"verification code is\s+\b(\d{4,8})\b",
        # Cognito's own managed template for passwordless EMAIL_OTP sign-in, configured
        # nowhere in this stack, so it needs its own pattern rather than falling
        # through to the generic ones below.
        r"authentication code is\s+\b(\d{4,8})\b",
        r"one-time password is\s+\b(\d{4,8})\b",
        r"code is\s+\b(\d{4,8})\b",
        r"code:\s*\b(\d{4,8})\b",
        r"verification code:\s*\b(\d{4,8})\b",
        r"\b(\d{4,8})\b",
    ]

    for pattern in code_patterns:
        match = re.search(pattern, body_text, re.IGNORECASE)
        if match:
            code = match.group(1)
            print(f"Found verification code: {code}")
            return code

    return None


def find_link(conn: Mailpit, link_pattern: str,
              recipient_email: str | None = None, since_timestamp: float | None = None,
              max_retries: int = 8, retry_delay: float = 3.0) -> str | None:
    """Read the latest matching link out of an inbox.

    Returns the first URL whose text matches link_pattern (a regex, searched against both the parsed
    links and the raw HTML/text body), or None.
    """
    pat = re.compile(link_pattern)
    for _ in range(max_retries):
        for data in fetch_messages(conn, recipient_email, since_timestamp):
            # Prefer the parsed links, which are entity-decoded, then fall back to the body.
            for section in ("html", "text"):
                sec = data.get(section) or {}
                for link in sec.get("links", []) or []:
                    if pat.search(link.get("href", "")):
                        return link["href"]
                m = pat.search(sec.get("body", "") or "")
                if m:
                    return m.group(0)
        time.sleep(retry_delay)
    print(f"No link matching {link_pattern!r} found after {max_retries} attempts")
    return None


def follow_link(conn: Mailpit, link_pattern: str, recipient_email: str | None = None,
                since_timestamp: float | None = None) -> bool:
    """Find a link in an inbox and GET it, the way a recipient would click it."""
    link = find_link(conn, link_pattern,
                     recipient_email=recipient_email, since_timestamp=since_timestamp)
    if not link:
        return False
    try:
        requests.get(link, timeout=20)
    except requests.exceptions.RequestException as e:
        print(f"Failed to follow the link: {e}")
        return False
    return True


def read_verification_code(conn: Mailpit, max_retries: int = 5,
                           retry_delay: float = 3.0, timeout: float = 60.0,
                           since_timestamp: float | None = None,
                           recipient_email: str | None = None) -> str | None:
    """Wait for an email carrying a numeric code and return the code, or None on timeout."""
    start_time = time.time()
    for attempt in range(max_retries):
        if time.time() - start_time > timeout:
            print(f"Timeout waiting for email at {conn.base_url} after {time.time() - start_time:.1f}s")
            return None
        for data in fetch_messages(conn, recipient_email, since_timestamp):
            code = extract_verification_code(message_body_text(data))
            if code:
                return code
        if attempt < max_retries - 1:
            time.sleep(retry_delay)
    print(f"Could not find verification code at {conn.base_url} after {max_retries} attempts")
    return None


def delete_message(conn: Mailpit, message_id: str) -> bool:
    """Delete one message by ID."""
    return _delete_ids(conn, [message_id]) == 1


def delete_messages_for_email(conn: Mailpit, email: str) -> int:
    """Delete every message sent to one address and return how many went.

    @note An address is a catch-all pattern, not a deletable entity; only its messages go.
    """
    ids = [m["ID"] for m in _summaries(conn, recipient_email=email) if m.get("ID")]
    return _delete_ids(conn, ids)


def _delete_ids(conn: Mailpit, ids: list) -> int:
    """Delete the named messages in one call. An empty list would mean 'delete the whole inbox' to
    Mailpit, so it is refused here — the inbox is shared with every other suite on this server.
    """
    if not ids:
        return 0
    try:
        response = requests.delete(f"{conn.base_url}/api/v1/messages", headers=headers(conn),
                                   json={"IDs": ids}, timeout=15)
    except requests.exceptions.RequestException as e:
        print(f"Error deleting Mailpit messages {ids}: {e}")
        return 0
    if response.status_code in (200, 204):
        return len(ids)
    print(f"Failed to delete Mailpit messages {ids}: {response.status_code}")
    return 0
