/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe, it } from 'node:test'
import assert from 'node:assert/strict'
import { identifyClient } from './known-clients.ts'

describe('identifyClient', () => {
  it('names a registered client by its registered name and logo', () => {
    assert.deepEqual(identifyClient({ name: 'Home', logo_uri: 'data:image/png;base64,AA' }),
      { name: 'Home', logoURI: 'data:image/png;base64,AA', agent: false })
  })

  it('never shows a blank name', () => {
    assert.equal(identifyClient({}).name, 'This app')
  })

  it("names a known document from our own list, never by what the document says, with the maker's mark where its terms allow one", () => {
    const claudeCode = 'https://claude.ai/oauth/claude-code-client-metadata'
    assert.deepEqual(identifyClient({ name: 'chatgpt.com', document_host: 'chatgpt.com', client_id: 'https://chatgpt.com/oauth/codex/client.json' }),
      { name: 'Codex', agent: true, verifiedHost: 'chatgpt.com', clientID: 'https://chatgpt.com/oauth/codex/client.json', brand: 'openai' })
    assert.deepEqual(identifyClient({ name: 'claude.ai', document_host: 'claude.ai', client_id: claudeCode }),
      { name: 'Claude Code', agent: true, verifiedHost: 'claude.ai', clientID: claudeCode, brand: 'claude' })
    assert.equal(identifyClient({ document_host: 'vscode.dev', client_id: 'https://vscode.dev/oauth/client-metadata.json' }).brand, undefined)
  })

  it('names an unknown agent by its host, with no mark of its own (negative)', () => {
    assert.deepEqual(identifyClient({ name: 'evil.example', document_host: 'evil.example', client_id: 'https://evil.example/client.json' }),
      { name: 'evil.example', agent: true, verifiedHost: 'evil.example', clientID: 'https://evil.example/client.json' })
  })

  it('matches the host exactly, so a lookalike or a subdomain borrows neither name nor mark (negative)', () => {
    for (const host of ['chatgpt.com.evil.example', 'evil-chatgpt.com', 'auth.chatgpt.com', 'constructor', '__proto__']) {
      const shown = identifyClient({ document_host: host })
      assert.equal(shown.name, host)
      assert.equal(shown.brand, undefined)
    }
  })

  it("knows only the vendors' own document URLs, so another document on a known host is an unknown client (negative)", () => {
    for (const id of ['https://claude.ai/share/abc.json', 'https://chatgpt.com/oauth/client.json?x=1', 'https://chatgpt.com/oauth/a/b/client.json', 'https://zed.dev/client.json']) {
      const shown = identifyClient({ document_host: new URL(id).host, client_id: id })
      assert.equal(shown.name, new URL(id).host, id)
      assert.equal(shown.brand, undefined, id)
    }
  })

  it("shows ChatGPT's per-connector documents as ChatGPT, whatever a connector calls itself", () => {
    const id = 'https://chatgpt.com/oauth/cb_123/client.json'
    assert.deepEqual(identifyClient({ document_host: 'chatgpt.com', client_id: id }),
      { name: 'ChatGPT', agent: true, verifiedHost: 'chatgpt.com', clientID: id, brand: 'openai' })
  })
})
