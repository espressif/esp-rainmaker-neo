/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import { Power } from "lucide-react";
import {
  Form,
  FormControl,
  FormField,
  FormItem,
  FormMessage,
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@espressif/dashboard-ui-components/components";
import { FormFooterActions } from "@/components/form-footer-actions";
import {
  CLAIMING_MODE_LABELS,
  CLAIMING_MODES,
  SERVER_DEFAULTS,
} from "../../_utils/claiming-config.utils";
import ConfigTextField from "./_components/config-text-field";
import EnableClaimingError from "./_components/enable-claiming-error";
import { useEnableClaimingForm } from "./use-enable-claiming-form";
import type { EnableClaimingFormProps } from "./enable-claiming-form.props";

const SECTION_HEADING_CLASS = "text-sm font-medium";
const GRID_CLASS = "grid grid-cols-1 gap-4 sm:grid-cols-2";

/** Takes the whole claiming configuration, stores it and mints the CA. Every field but the mode is optional and falls back to the server default. */
export default function EnableClaimingForm({ storedConfig, caKeyMismatch }: EnableClaimingFormProps) {
  const { t } = useTranslation(["claiming", "common"]);
  const { form, submit, replaceCA, isSubmitting, submitError } = useEnableClaimingForm({ storedConfig, caKeyMismatch });

  return (
    <Form {...form}>
      <form noValidate onSubmit={submit} className="flex flex-col gap-6">
        <section className="flex flex-col gap-4">
          <h3 className={SECTION_HEADING_CLASS}>{t("enable.sections.claiming", "Claiming")}</h3>
          <div className={GRID_CLASS}>
            <FormField
              control={form.control}
              name="mode"
              render={({ field }) => (
                <FormItem>
                  <Select value={field.value} onValueChange={field.onChange} disabled={isSubmitting}>
                    <FormControl>
                      <SelectTrigger ref={field.ref} label={t("enable.fields.mode", "Claiming mode")} required>
                        <SelectValue />
                      </SelectTrigger>
                    </FormControl>
                    <SelectContent>
                      {CLAIMING_MODES.map((mode) => (
                        <SelectItem key={mode} value={mode}>
                          {t(CLAIMING_MODE_LABELS[mode].labelKey, CLAIMING_MODE_LABELS[mode].fallback)}
                        </SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                  <FormMessage />
                </FormItem>
              )}
            />
            <ConfigTextField
              name="max_nodes_per_claimant"
              numeric
              disabled={isSubmitting}
              label={t("enable.fields.maxNodesPerClaimant", "Default quota per user")}
              placeholder={String(SERVER_DEFAULTS.maxNodesPerClaimant)}
              hint={t("enable.hints.maxNodesPerClaimant", "Nodes each user can claim unless overridden. Blank uses {{count}}.", { count: SERVER_DEFAULTS.maxNodesPerClaimant })}
            />
          </div>
        </section>

        <section className="flex flex-col gap-4">
          <div>
            <h3 className={SECTION_HEADING_CLASS}>{t("enable.sections.subject", "Certificate subject")}</h3>
            <p className="text-sm text-muted-foreground">
              {t("enable.hints.subject", "Shared by the CA and every device certificate. Blank attributes are left out.")}
            </p>
          </div>
          <div className={GRID_CLASS}>
            <ConfigTextField name="country" disabled={isSubmitting} label={t("enable.fields.country", "Country")} placeholder={t("enable.placeholders.country", "Two letters, e.g. IN")} />
            <ConfigTextField name="state" disabled={isSubmitting} label={t("enable.fields.state", "State or province")} />
            <ConfigTextField name="locality" disabled={isSubmitting} label={t("enable.fields.locality", "Locality")} />
            <ConfigTextField name="organization" disabled={isSubmitting} label={t("enable.fields.organization", "Organization")} />
            <ConfigTextField name="organizational_unit" disabled={isSubmitting} label={t("enable.fields.organizationalUnit", "Organizational unit")} />
            <ConfigTextField name="email" disabled={isSubmitting} label={t("enable.fields.email", "Email")} />
          </div>
        </section>

        <section className="flex flex-col gap-4">
          <h3 className={SECTION_HEADING_CLASS}>{t("enable.sections.certificates", "Certificate authority")}</h3>
          <div className={GRID_CLASS}>
            <ConfigTextField
              name="ca_common_name"
              disabled={isSubmitting}
              label={t("enable.fields.caCommonName", "CA common name")}
              hint={t("enable.hints.caCommonName", "Blank derives a name from this account and region.")}
            />
            <ConfigTextField
              name="ca_validity_years"
              numeric
              disabled={isSubmitting}
              label={t("enable.fields.caValidityYears", "CA validity (years)")}
              placeholder={String(SERVER_DEFAULTS.caValidityYears)}
            />
            <ConfigTextField
              name="leaf_validity_years"
              numeric
              disabled={isSubmitting}
              label={t("enable.fields.leafValidityYears", "Device certificate validity (years)")}
              placeholder={String(SERVER_DEFAULTS.leafValidityYears)}
              hint={t("enable.hints.leafValidityYears", "Cannot exceed the CA validity.")}
            />
          </div>
        </section>

        {submitError && (
          <EnableClaimingError error={submitError} isSubmitting={isSubmitting} onReplaceCA={replaceCA} />
        )}

        <FormFooterActions
          primaryAction={{
            label: t("enable.submit", "Enable claiming"),
            startIcon: <Power className="h-4 w-4 shrink-0" aria-hidden />,
            type: "submit",
            loading: isSubmitting,
          }}
        />
      </form>
    </Form>
  );
}
