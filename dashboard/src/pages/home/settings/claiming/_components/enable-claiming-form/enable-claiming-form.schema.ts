/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import type { TFunction } from "i18next";
import { z } from "zod";
import type { ClaimingConfig, ClaimingConfigRequest, ClaimingSubject } from "@/api/claiming";
import {
  CLAIMING_MODES,
  MAX_NODES_LIMIT,
  SERVER_DEFAULTS,
  isClaimingMode,
} from "../../_utils/claiming-config.utils";

export interface EnableClaimingFormSchemaMessages {
  maxNodesPerClaimantInvalid: string;
  positiveWholeNumber: string;
  countryInvalid: string;
  emailInvalid: string;
  leafExceedsCA: string;
}

export function getEnableClaimingFormSchemaMessages(t: TFunction): EnableClaimingFormSchemaMessages {
  return {
    maxNodesPerClaimantInvalid: t("enable.errors.maxNodesPerClaimantInvalid", "Enter a whole number from 0 to {{max}}, or leave it blank for the default.", { max: MAX_NODES_LIMIT }),
    positiveWholeNumber: t("enable.errors.positiveWholeNumber", "Enter a whole number of 1 or more, or leave it blank for the default."),
    countryInvalid: t("enable.errors.countryInvalid", "Enter a two-letter country code, e.g. IN."),
    emailInvalid: t("enable.errors.emailInvalid", "Enter a valid email address."),
    leafExceedsCA: t("enable.errors.leafExceedsCA", "Device certificate validity cannot exceed the CA validity."),
  };
}

const WHOLE_NUMBER = /^\d+$/;
const POSITIVE_WHOLE_NUMBER = /^[1-9]\d*$/;
const COUNTRY_CODE = /^[A-Za-z]{2}$/;

/** Blank means "server default"; 0 is refused because the server reads it as blank too, which would surprise an admin who typed it. */
function optionalPositiveWholeNumber(message: string) {
  return z
    .string()
    .trim()
    .refine((value) => value === "" || (POSITIVE_WHOLE_NUMBER.test(value) && Number.isSafeInteger(Number(value))), message);
}

/** Blank leaves the quota out so the server stores its default; 0 is a real quota that blocks new claims. */
function optionalQuota(message: string) {
  return z
    .string()
    .trim()
    .refine((value) => value === "" || (WHOLE_NUMBER.test(value) && Number(value) <= MAX_NODES_LIMIT), message);
}

/** A validated numeric field as a number: "" -> fallback, "12" -> 12. */
function parseNumberOrFallback(value: string, fallback: number): number {
  return value === "" ? fallback : Number(value);
}

export function buildEnableClaimingFormSchema(messages: EnableClaimingFormSchemaMessages) {
  return z
    .object({
      mode: z.enum(CLAIMING_MODES),
      max_nodes_per_claimant: optionalQuota(messages.maxNodesPerClaimantInvalid),
      country: z.string().trim().refine((value) => value === "" || COUNTRY_CODE.test(value), messages.countryInvalid),
      state: z.string().trim(),
      locality: z.string().trim(),
      organization: z.string().trim(),
      organizational_unit: z.string().trim(),
      email: z.string().trim().refine((value) => value === "" || z.email().safeParse(value).success, messages.emailInvalid),
      ca_common_name: z.string().trim(),
      ca_validity_years: optionalPositiveWholeNumber(messages.positiveWholeNumber),
      leaf_validity_years: optionalPositiveWholeNumber(messages.positiveWholeNumber),
    })
    .superRefine((values, ctx) => {
      // Mirrors the server check on effective values, so the mistake is caught before the request.
      const leaf = parseNumberOrFallback(values.leaf_validity_years, SERVER_DEFAULTS.leafValidityYears);
      const ca = parseNumberOrFallback(values.ca_validity_years, SERVER_DEFAULTS.caValidityYears);
      if (leaf > ca) {
        ctx.addIssue({ code: "custom", message: messages.leafExceedsCA, path: ["leaf_validity_years"] });
      }
    });
}

export type EnableClaimingFormValues = z.infer<ReturnType<typeof buildEnableClaimingFormSchema>>;

function blankIfZero(value: number): string {
  return value > 0 ? String(value) : "";
}

/** Prefills from the stored configuration, since saving replaces it whole and a blank form would silently reset it. */
export function enableClaimingFormDefaults(config: ClaimingConfig): EnableClaimingFormValues {
  const subject = config.subject ?? {};
  return {
    mode: isClaimingMode(config.mode) ? config.mode : CLAIMING_MODES[0],
    // A configuration never saved reads back with no mode and a quota of 0, which nobody chose.
    max_nodes_per_claimant: config.mode ? String(config.max_nodes_per_claimant) : "",
    country: subject.country ?? "",
    state: subject.state ?? "",
    locality: subject.locality ?? "",
    organization: subject.organization ?? "",
    organizational_unit: subject.organizational_unit ?? "",
    email: subject.email ?? "",
    ca_common_name: config.ca_common_name ?? "",
    ca_validity_years: blankIfZero(config.ca_validity_years),
    leaf_validity_years: blankIfZero(config.leaf_validity_years),
  };
}

/** Builds the full document the config API stores; blank subject attributes are left out, as the server omits them too. */
export function toClaimingConfig(values: EnableClaimingFormValues): ClaimingConfigRequest {
  const subjectEntries: [keyof ClaimingSubject, string][] = [
    ["country", values.country.toUpperCase()],
    ["state", values.state],
    ["locality", values.locality],
    ["organization", values.organization],
    ["organizational_unit", values.organizational_unit],
    ["email", values.email],
  ];
  return {
    mode: values.mode,
    ...(values.max_nodes_per_claimant !== "" && { max_nodes_per_claimant: Number(values.max_nodes_per_claimant) }),
    subject: Object.fromEntries(subjectEntries.filter(([, value]) => value !== "")),
    ca_common_name: values.ca_common_name,
    ca_validity_years: parseNumberOrFallback(values.ca_validity_years, 0),
    leaf_validity_years: parseNumberOrFallback(values.leaf_validity_years, 0),
  };
}
