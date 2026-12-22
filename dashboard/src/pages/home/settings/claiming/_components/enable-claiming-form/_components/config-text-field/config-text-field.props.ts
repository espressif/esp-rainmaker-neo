/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { EnableClaimingFormValues } from "../../enable-claiming-form.schema";

export type EnableClaimingTextFieldName = Exclude<keyof EnableClaimingFormValues, "mode">;

export interface ConfigTextFieldProps {
  name: EnableClaimingTextFieldName;
  label: string;
  placeholder?: string;
  hint?: string;
  numeric?: boolean;
  disabled?: boolean;
}
