# SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
#
# SPDX-License-Identifier: Apache-2.0

"""Browser fixtures, loaded as a plugin from pytest.ini rather than from a conftest so add-on itest directories outside test/itest use the core tests' one Playwright session, as Playwright refuses to start a second on the same worker."""

import pytest


def launch_chromium(playwright):
    """Launch a headless Chromium, installing the browser binary on first use so a browser test needs no manual `playwright install`. Skips when neither the existing binary nor a fresh install can launch, so suites that only need HTTP-level coverage are unaffected.

    Every browser test goes through here rather than calling `playwright.chromium.launch()` itself: a direct call in one helper is a hard failure on any runner whose image ships no browser binary.
    """
    import subprocess
    import sys

    try:
        return playwright.chromium.launch(headless=True)
    except Exception:  # noqa: BLE001
        pass

    try:
        subprocess.run([sys.executable, "-m", "playwright", "install", "chromium"], check=True)
        return playwright.chromium.launch(headless=True)
    except Exception as e:  # noqa: BLE001
        pytest.skip(f"chromium unavailable ({e})")


@pytest.fixture(scope="session")
def chromium_browser():
    """Session-scoped headless Chromium for browser-level tests."""
    playwright_sync = pytest.importorskip("playwright.sync_api")

    with playwright_sync.sync_playwright() as p:
        browser = launch_chromium(p)
        yield browser
        browser.close()
