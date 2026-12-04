/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useState } from 'preact/hooks'
import { api } from '../api/client.ts'
import type { ShownError } from '../api/errors.ts'
import { AccountChip } from '../components/account-chip.tsx'
import { Assist } from '../components/inputs.tsx'
import { ClientMark, EspressifMark, GrantMark, markOwner } from '../components/marks.tsx'
import type { ClientIdentity } from '../lib/known-clients.ts'
import { controlsDevices, describeScopes, staysSignedIn } from '../lib/scopes.ts'
import { useRequest } from './use-request.ts'

export function ConsentScreen({ client, redirectURI, username, scopes, flowID, onEnded }: {
  client: ClientIdentity
  redirectURI?: string
  username?: string
  scopes: string[]
  flowID?: string
  onEnded: (error: ShownError) => void
}) {
  const { busy, error, run } = useRequest(onEnded)
  const [decision, setDecision] = useState<'allow' | 'deny'>('allow')

  function answer(choice: 'allow' | 'deny') {
    setDecision(choice)
    run(() => api.answerConsent(choice, flowID))
  }

  return (
    <div class="panel consent">
      <div class="consent-parties" aria-hidden="true">
        <span class={client.brand ? 'consent-tile consent-tile--brand' : 'consent-tile'} title={markOwner(client)}><ClientMark client={client} /></span>
        <svg class="consent-link" viewBox="0 0 32 16" width="32" height="16" fill="none" stroke="currentColor"
             strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round">
          <path d="M3 5h26l-4-3.5M29 11H3l4 3.5"/>
        </svg>
        <span class="consent-tile"><EspressifMark /></span>
      </div>

      <h1 class="consent-title">Authorize app</h1>
      {controlsDevices(scopes)
        ? <p class="consent-lede">By signing in, you are authorizing <strong>{client.name}</strong> to control your devices.</p>
        : <p class="consent-lede"><strong>{client.name}</strong> wants to access your Espressif account.</p>}
      <AccountChip username={username} />

      <ul class="grants">
        {describeScopes(scopes).map(grant => (
          <li key={grant.label}>
            <span class="grant-icon"><GrantMark icon={grant.icon} /></span>
            <span class="grant-text">
              <span class="grant-label">{grant.label}</span>
              {grant.detail ? <span class="grant-detail">{grant.detail}</span> : null}
            </span>
          </li>
        ))}
      </ul>
      {staysSignedIn(scopes) ? <p class="grant-stay">Stays signed in until you disconnect</p> : null}
      {client.clientID || redirectURI ? (
        <section class="app-details" aria-label="App details">
          <h2 class="app-details-title">App details</h2>
          <dl>
            {client.clientID ? <><dt>Client ID</dt><dd>{client.clientID}</dd></> : null}
            {redirectURI ? <><dt>Redirects to</dt><dd>{redirectURI}</dd></> : null}
          </dl>
        </section>
      ) : null}

      <Assist error={error} />
      <div class="consent-actions">
        <button type="button" class="secondary" disabled={busy} onClick={() => answer('deny')}>
          {busy && decision === 'deny' ? 'Cancelling…' : 'Cancel'}
        </button>
        <button type="button" class="primary" disabled={busy} onClick={() => answer('allow')}>
          {busy && decision === 'allow' ? 'Allowing…' : 'Allow'}
        </button>
      </div>
    </div>
  )
}
