/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { defineConfig } from 'vite'

export default defineConfig({
  // Relative paths, so index.html names its files ./assets/…, which the authorize Lambda inlines into every page it serves.
  base: './',
  // The Lambda serves only the page, so the button font and the brand logos must ride inside the inlined stylesheet as data: URLs.
  build: { assetsInlineLimit: file => (file.endsWith('.woff2') || file.includes('/brands/') ? true : undefined) },
})
