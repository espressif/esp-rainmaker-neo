/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { TFunction } from "i18next";
import { z } from "zod";
import type { QuotaOverride } from "@/api/claiming";
import { MAX_NODES_LIMIT } from "../../_utils/claiming-config.utils";
import { QUOTA_OVERRIDE_IDENTIFIER_TYPES } from "../../_utils/quota-overrides.utils";

export interface QuotaOverrideFormSchemaMessages {
  userNameRequired: string;
  userIdRequired: string;
  maxNodesInvalid: string;
}

export function getQuotaOverrideFormSchemaMessages(
  t: TFunction,
): QuotaOverrideFormSchemaMessages {
  return {
    userNameRequired: t("form.errors.userNameRequired", "Enter the user's email or phone number."),
    userIdRequired: t("form.errors.userIdRequired", "Enter the user ID."),
    maxNodesInvalid: t("form.errors.maxNodesInvalid", "Enter a whole number from 0 to {{max}}.", { max: MAX_NODES_LIMIT }),
  };
}

/** The quota stays a string in the form so an empty or partial entry can be reported instead of silently becoming 0. */
export function buildQuotaOverrideFormSchema(messages: QuotaOverrideFormSchemaMessages) {
  return z
    .object({
      identifier_type: z.enum(QUOTA_OVERRIDE_IDENTIFIER_TYPES),
      user: z.string().trim(),
      max_nodes: z
        .string()
        .trim()
        .regex(/^\d+$/, messages.maxNodesInvalid)
        .refine((value) => Number(value) <= MAX_NODES_LIMIT, messages.maxNodesInvalid),
    })
    .superRefine((values, ctx) => {
      if (!values.user) {
        ctx.addIssue({
          code: "custom",
          message: values.identifier_type === "user_name" ? messages.userNameRequired : messages.userIdRequired,
          path: ["user"],
        });
      }
    });
}

export type QuotaOverrideFormValues = z.infer<ReturnType<typeof buildQuotaOverrideFormSchema>>;

export function quotaOverrideFormDefaults(quotaOverride?: QuotaOverride): QuotaOverrideFormValues {
  return {
    identifier_type: "user_name",
    user: quotaOverride ? quotaOverride.user_name || quotaOverride.user_id : "",
    max_nodes: quotaOverride ? String(quotaOverride.max_nodes) : "",
  };
}
