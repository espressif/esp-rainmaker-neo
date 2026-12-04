/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

export interface OtaImageFiletypeCellProps {
  /** `fw-filetype` tag; absent means the default firmware handler. */
  filetype?: string;
  /** False while the tagging call is in flight; the cell stays empty until then. */
  tagsLoaded: boolean;
}
