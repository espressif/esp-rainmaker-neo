/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useMemo } from "react";
import { useTranslation } from "react-i18next";
import { Save, X } from "lucide-react";
import {
  Alert,
  Form,
  FormControl,
  FormField,
  FormItem,
  FormMessage,
  Input,
  RadioGroup,
  type RadioOption,
} from "@espressif/dashboard-ui-components/components";
import { FormFooterActions } from "@/components/form-footer-actions";
import {
  QUOTA_OVERRIDE_IDENTIFIER_TYPES,
  type QuotaOverrideIdentifierType,
} from "../../_utils/quota-overrides.utils";
import { useQuotaOverrideForm } from "./use-quota-override-form";
import type { QuotaOverrideFormProps } from "./quota-override-form.props";

const ICON_CLASS = "h-4 w-4 shrink-0";

function isIdentifierType(value: string): value is QuotaOverrideIdentifierType {
  return (QUOTA_OVERRIDE_IDENTIFIER_TYPES as readonly string[]).includes(value);
}

/** Adds an override for a user, or edits the quota of an existing one; the user is fixed once the override exists. */
export default function QuotaOverrideForm({
  quotaOverride,
  onCancel,
  onSuccess,
}: QuotaOverrideFormProps) {
  const { t } = useTranslation(["claiming", "common"]);
  const { form, isEdit, identifierType, submit, isSubmitting, submitError } = useQuotaOverrideForm({
    quotaOverride,
    onSuccess,
  });

  const identifierOptions = useMemo<RadioOption[]>(
    () => [
      { value: "user_name", label: t("form.identifierTypes.userName", "User name") },
      { value: "user_id", label: t("form.identifierTypes.userId", "User ID") },
    ],
    [t],
  );

  const isUserName = identifierType === "user_name";
  const identifierLabel = isUserName
    ? t("form.userNameLabel", "User name")
    : t("form.userIdLabel", "User ID");
  const userLabel = isEdit ? t("form.userLabel", "User") : identifierLabel;
  const userPlaceholder = isUserName
    ? t("form.userNamePlaceholder", "Email or phone number")
    : t("form.userIdPlaceholder", "User ID");

  return (
    <Form {...form}>
      <form noValidate onSubmit={submit} className="flex flex-col gap-5">
        {!isEdit && (
          <FormField
            control={form.control}
            name="identifier_type"
            render={({ field }) => (
              <FormItem>
                <FormControl>
                  <RadioGroup
                    options={identifierOptions}
                    value={field.value}
                    orientation="horizontal"
                    disabled={isSubmitting}
                    onValueChange={(value) => {
                      if (isIdentifierType(value)) {
                        field.onChange(value);
                        form.clearErrors("user");
                      }
                    }}
                  />
                </FormControl>
              </FormItem>
            )}
          />
        )}

        <FormField
          control={form.control}
          name="user"
          render={({ field, fieldState }) => (
            <FormItem>
              <FormControl>
                <Input
                  {...field}
                  autoComplete="off"
                  label={userLabel}
                  required
                  readOnly={isEdit}
                  disabled={isEdit || isSubmitting}
                  placeholder={userPlaceholder}
                  error={!!fieldState.error}
                />
              </FormControl>
              <FormMessage />
            </FormItem>
          )}
        />

        <FormField
          control={form.control}
          name="max_nodes"
          render={({ field, fieldState }) => (
            <FormItem>
              <FormControl>
                <Input
                  {...field}
                  type="number"
                  inputMode="numeric"
                  min={0}
                  step={1}
                  label={t("form.maxNodesLabel", "Quota")}
                  required
                  disabled={isSubmitting}
                  placeholder={t("form.maxNodesPlaceholder", "e.g. 50")}
                  hintContent={t("form.maxNodesHint", "Nodes this user can claim. 0 blocks new claims.")}
                  error={!!fieldState.error}
                />
              </FormControl>
              <FormMessage />
            </FormItem>
          )}
        />

        {submitError && (
          <Alert hideIcon type="error" variant="soft" description={t(submitError.labelKey, submitError.fallback)} />
        )}

        <FormFooterActions
          softAction={{
            label: t("common:actions.cancel", "Cancel"),
            startIcon: <X className={ICON_CLASS} aria-hidden />,
            onClick: onCancel,
            type: "button",
            disabled: isSubmitting,
          }}
          primaryAction={{
            label: isEdit ? t("form.updateSubmit", "Save quota") : t("form.createSubmit", "Add override"),
            startIcon: <Save className={ICON_CLASS} aria-hidden />,
            type: "submit",
            loading: isSubmitting,
          }}
        />
      </form>
    </Form>
  );
}
