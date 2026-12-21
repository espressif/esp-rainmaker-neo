# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""The Mailpit client against a fake that speaks Mailpit's documented API shapes.

A fake rather than mocked `requests`, because what is worth pinning here is the wire contract: the
query the search endpoint is handed, the ``{"IDs": [...]}`` delete body, and the key casing Mailpit
returns (``ID``/``To``/``Address``/``HTML``), none of which a mock would catch if it drifted.
"""

import base64
import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from urllib.parse import parse_qs, urlparse

import pytest
from esp_morpheus.sdk import mailpit

DOMAIN = "mail.example.com"
MINE = f"test-gw0-user-1@{DOMAIN}"
THEIRS = f"someone-else@{DOMAIN}"
USER, PASSWORD = "qa", "fake-password"

VERIFY_LINK = ("https://email-verification.us-east-1.amazonaws.com/"
               "?Id=abc&Token=xyz&Context=Verify")

MESSAGES = {
    "m1": {
        "ID": "m1",
        "To": [{"Name": "", "Address": MINE}],
        "From": {"Name": "", "Address": "no-reply@example.com"},
        "Subject": "Your verification code",
        "Created": "2026-12-18T10:00:00.000Z",
        # Cognito mails no text part, and the href is entity-encoded as it is on the wire.
        "Text": "",
        "HTML": ('<p>Your authentication code is 48405273</p>'
                 '<a href="https://email-verification.us-east-1.amazonaws.com/'
                 '?Id=abc&amp;Token=xyz&amp;Context=Verify">Verify this email address</a>'),
    },
    "m2": {
        "ID": "m2",
        "To": [{"Name": "", "Address": THEIRS}],
        "From": {"Name": "", "Address": "no-reply@example.com"},
        "Subject": "Not yours",
        "Created": "2026-12-18T09:00:00.000Z",
        "Text": "code is 999999",
        "HTML": "",
    },
}


class _FakeMailpit(BaseHTTPRequestHandler):
    """Serves the four endpoints the client uses. ``server.calls`` records every request."""

    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _authorised(self):
        expected = base64.b64encode(f"{USER}:{PASSWORD}".encode()).decode()
        return self.headers.get("Authorization") == f"Basic {expected}"

    def _respond(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    @staticmethod
    def _summary(message):
        return {key: message[key] for key in ("ID", "To", "From", "Subject", "Created")}

    def do_GET(self):  # noqa: N802 - BaseHTTPRequestHandler's spelling
        url = urlparse(self.path)
        query = parse_qs(url.query)
        self.server.calls.append((url.path, query))
        if not self._authorised():
            return self._respond(401, {"error": "unauthorized"})
        if url.path == "/api/v1/info":
            return self._respond(200, {"Version": "1.21.0"})
        if url.path == "/api/v1/search":
            raw = query.get("query", [""])[0]
            wanted = raw.split('to:"')[1].split('"')[0] if 'to:"' in raw else None
            items = [self._summary(m) for m in MESSAGES.values()
                     if wanted is None or any(a["Address"] == wanted for a in m["To"])]
            return self._respond(200, {"messages": items, "total": len(items)})
        if url.path == "/api/v1/messages":
            items = [self._summary(m) for m in MESSAGES.values()]
            return self._respond(200, {"messages": items, "total": len(items)})
        if url.path.startswith("/api/v1/message/"):
            message = MESSAGES.get(url.path.rsplit("/", 1)[-1])
            return self._respond(200, message) if message else self._respond(404, {})
        self._respond(404, {})

    def do_DELETE(self):  # noqa: N802
        self.server.calls.append((urlparse(self.path).path, {}))
        if not self._authorised():
            return self._respond(401, {"error": "unauthorized"})
        length = int(self.headers.get("Content-Length", 0))
        self.server.deleted.append(json.loads(self.rfile.read(length) or b"{}").get("IDs"))
        self.send_response(200)
        self.send_header("Content-Length", "0")
        self.end_headers()


@pytest.fixture
def server():
    httpd = HTTPServer(("127.0.0.1", 0), _FakeMailpit)
    httpd.calls, httpd.deleted = [], []
    threading.Thread(target=httpd.serve_forever, daemon=True).start()
    # server_reachable caches successes process-wide, and each test gets a fresh port.
    mailpit._reachable.clear()
    try:
        yield httpd
    finally:
        httpd.shutdown()
        httpd.server_close()


@pytest.fixture
def conn(server):
    return mailpit.Mailpit(f"http://127.0.0.1:{server.server_port}", DOMAIN, USER, PASSWORD)


def test_address_is_namespaced_lowercased_and_dns_safe(conn):
    assert mailpit.address("Test_User_1", conn) == f"neo-test-user-1@{DOMAIN}"


def test_every_address_carries_the_product_namespace(conn):
    """The domain is one shared catch-all, so the local part is the only thing separating this
    product's mail from another suite's — and these addresses are deterministic enough to collide.
    """
    for prefix in ("test-gw0-user-1", "itest-signup-abc123", "ses-sender-111122223333-ap-south-1"):
        assert mailpit.address(prefix, conn).startswith(f"{mailpit.ADDRESS_NAMESPACE}-")


def test_server_reachable(conn):
    assert mailpit.server_reachable(conn) is True


def test_lookups_are_scoped_to_the_recipient_server_side(conn, server):
    """The inbox is shared, so narrowing must happen in the query, not after the fact."""
    assert [m["id"] for m in mailpit.fetch_messages(conn, recipient_email=MINE)] == ["m1"]
    path, query = server.calls[0]
    assert (path, query["query"]) == ("/api/v1/search", [f'to:"{MINE}"'])


def test_an_eight_digit_code_in_an_html_only_body_is_read_whole(conn):
    """Cognito's EMAIL_OTP mail has no text part, and stripping its tags to nothing would join the
    code to the next word — which the `\\b` the code patterns are anchored on then refuses.
    """
    assert mailpit.read_verification_code(conn, recipient_email=MINE, max_retries=1) == "48405273"


def test_a_link_is_returned_entity_decoded(conn):
    """A raw `&amp;` would survive into the URL and break the SES verification GET."""
    pattern = r"https://[^\s\"'>]*amazonaws\.com[^\s\"'>]*[Vv]erif[^\s\"'>]*"
    assert mailpit.find_link(conn, pattern, recipient_email=MINE, max_retries=1) == VERIFY_LINK


def test_since_timestamp_excludes_earlier_mail(conn):
    assert mailpit.fetch_messages(conn, recipient_email=MINE, since_timestamp=4102444800.0) == []


def test_delete_removes_only_the_named_recipients_mail(conn, server):
    assert mailpit.delete_messages_for_email(conn, MINE) == 1
    assert server.deleted == [["m1"]]


def test_deleting_an_empty_inbox_issues_no_request(conn, server):
    """Mailpit reads `{"IDs": []}` as 'purge everything', which would take every other suite's mail
    on this server with it.
    """
    assert mailpit.delete_messages_for_email(conn, f"nobody@{DOMAIN}") == 0
    assert server.deleted == []


def test_bad_credentials_read_nothing_rather_than_raising(conn):
    wrong = conn._replace(password="wrong")
    assert mailpit.server_reachable(wrong) is False
    assert mailpit.fetch_messages(wrong, recipient_email=MINE) == []


def test_an_unauthenticated_server_is_sent_no_auth_header():
    assert mailpit.headers(mailpit.Mailpit("http://x", DOMAIN)) == {}
