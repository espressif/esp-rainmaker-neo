/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { create } from 'zustand'
import { persist, createJSONStorage } from 'zustand/middleware'
import { appStorageKey } from '@/lib/app-config'

export interface AwsCredentials {
  accessKeyId: string
  secretAccessKey: string
  sessionToken: string
  expiration: number
}

interface AuthState {
  credentials: AwsCredentials | null
  /** True from the moment logout starts until the page navigates away. */
  signingOut: boolean
  setSigningOut: (value: boolean) => void
  setCredentials: (creds: AwsCredentials) => void
  clearCredentials: () => void
  isCredentialsValid: () => boolean
}

export const useAuthStore = create<AuthState>()(
  persist(
    (set, get) => ({
      credentials: null,
      signingOut: false,
      setSigningOut: (value) => set({ signingOut: value }),
      setCredentials: (creds) => set({ credentials: creds }),
      clearCredentials: () => set({ credentials: null }),
      isCredentialsValid: () => {
        const { credentials } = get()
        if (!credentials) {return false}
        // expiration is in seconds (unix timestamp)
        return Date.now() < credentials.expiration * 1000
      },
    }),
    {
      name: appStorageKey('auth-credentials'),
      storage: createJSONStorage(() => sessionStorage),
      // `signingOut` must not survive a reload, or the workspace would come back stuck on the signing-out screen.
      partialize: (state) => ({ credentials: state.credentials }),
    }
  )
)
