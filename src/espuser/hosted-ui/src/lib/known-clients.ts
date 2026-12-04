/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { PageData } from '../page-data.ts'

/** A maker whose mark this page ships, each copied unchanged from that maker's own brand kit. */
export type ClientBrand = 'claude' | 'openai' | 'zed'

/** What we show for a known document: our own name for its client, never the client_name the document claims, and the maker's mark where its terms allow one. */
interface KnownDocument {
  name: string
  brand?: ClientBrand
}

/**
 * The metadata documents we know, matched exactly against the client id the server fetched, never by host alone:
 * anything else a vendor's site serves, a user's shared page included, is just another unknown client. A maker gets a mark from its own kit;
 * Microsoft's terms do not cover this use, so VS Code gets none.
 */
const KNOWN_DOCUMENTS: Record<string, KnownDocument> = {
  'https://claude.ai/oauth/claude-code-client-metadata': { name: 'Claude Code', brand: 'claude' },
  'https://claude.ai/oauth/mcp-oauth-client-metadata': { name: 'Claude', brand: 'claude' },
  'https://chatgpt.com/oauth/client.json': { name: 'ChatGPT', brand: 'openai' },
  'https://chatgpt.com/oauth/codex/client.json': { name: 'Codex', brand: 'openai' },
  'https://vscode.dev/oauth/client-metadata.json': { name: 'VS Code' },
  'https://zed.dev/oauth/client-metadata.json': { name: 'Zed', brand: 'zed' },
}

/** ChatGPT also names each connector by its own document, "https://chatgpt.com/oauth/<id>/client.json"; any ChatGPT user can make one, so it is shown as ChatGPT. */
const CHATGPT_CONNECTOR_DOCUMENT = /^https:\/\/chatgpt\.com\/oauth\/[A-Za-z0-9_-]+\/client\.json$/
const CHATGPT_CONNECTOR: KnownDocument = { name: 'ChatGPT', brand: 'openai' }

/** knownDocument is what we show for a client id: "https://chatgpt.com/oauth/client.json" -> ChatGPT with OpenAI's mark; "https://chatgpt.com/share/x.json" -> undefined. */
function knownDocument(clientID?: string): KnownDocument | undefined {
  if (!clientID) return undefined
  if (Object.hasOwn(KNOWN_DOCUMENTS, clientID)) return KNOWN_DOCUMENTS[clientID]
  return CHATGPT_CONNECTOR_DOCUMENT.test(clientID) ? CHATGPT_CONNECTOR : undefined
}

/** How the page presents the client being signed in to. */
export interface ClientIdentity {
  /** The name printed in bold. */
  name: string
  /** A registered client's own logo, an inline image the server checked. */
  logoURI?: string
  /** A metadata-document client: an app that signs in without registering, such as an AI agent. */
  agent: boolean
  /** The host serving the client's metadata document, which the server's fetch proves. */
  verifiedHost?: string
  /** A metadata-document client's full id, its document's URL, which consent prints in full. */
  clientID?: string
  brand?: ClientBrand
}

/**
 * identifyClient decides what the page may say about a client.
 * A known document is named by our list: https://chatgpt.com/oauth/client.json -> "ChatGPT" and OpenAI's mark.
 * Any other document is named by its host with the generic agent mark, since anyone can publish a document calling itself anything.
 */
export function identifyClient(client: PageData['client']): ClientIdentity {
  const host = client.document_host?.toLowerCase()
  if (!host) return { name: client.name || 'This app', logoURI: client.logo_uri, agent: false }
  const known = knownDocument(client.client_id)
  if (known) return { name: known.name, agent: true, verifiedHost: host, clientID: client.client_id, brand: known.brand }
  return { name: host, agent: true, verifiedHost: host, clientID: client.client_id }
}
