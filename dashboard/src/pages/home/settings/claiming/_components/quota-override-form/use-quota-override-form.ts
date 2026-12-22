/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useMemo } from "react";
import { useForm } from "react-hook-form";
import { zodResolver } from "@hookform/resolvers/zod";
import { useTranslation } from "react-i18next";
import { toast } from "@espressif/dashboard-ui-components/components";
import {
  useCreateQuotaOverride,
  useUpdateQuotaOverride,
  type QuotaOverride,
} from "@/api/claiming";
import { voidFormSubmit } from "@/lib/void-form-submit";
import {
  quotaOverrideErrorMessage,
  toQuotaOverrideTarget,
} from "../../_utils/quota-overrides.utils";
import {
  buildQuotaOverrideFormSchema,
  getQuotaOverrideFormSchemaMessages,
  quotaOverrideFormDefaults,
  type QuotaOverrideFormValues,
} from "./quota-override-form.schema";

interface UseQuotaOverrideFormOptions {
  quotaOverride?: QuotaOverride;
  onSuccess?: () => void;
}

/** Owns the add/edit quota form: schema, the matching mutation and its error state. */
export function useQuotaOverrideForm({ quotaOverride, onSuccess }: UseQuotaOverrideFormOptions) {
  const { t } = useTranslation("claiming");
  const createMutation = useCreateQuotaOverride();
  const updateMutation = useUpdateQuotaOverride();
  const isEdit = quotaOverride !== undefined;

  const schema = useMemo(
    () => buildQuotaOverrideFormSchema(getQuotaOverrideFormSchemaMessages(t)),
    [t],
  );

  const form = useForm<QuotaOverrideFormValues>({
    resolver: zodResolver(schema),
    defaultValues: quotaOverrideFormDefaults(quotaOverride),
    mode: "onSubmit",
  });

  const succeed = (message: string) => {
    toast.success(message);
    onSuccess?.();
  };

  const submit = voidFormSubmit(
    form.handleSubmit((values) => {
      const maxNodes = Number(values.max_nodes);
      if (quotaOverride) {
        updateMutation.mutate(
          { userId: quotaOverride.user_id, maxNodes },
          { onSuccess: () => succeed(t("form.updateSuccess", "Quota updated")) },
        );
        return;
      }
      createMutation.mutate(
        { ...toQuotaOverrideTarget(values.identifier_type, values.user), max_nodes: maxNodes },
        { onSuccess: () => succeed(t("form.createSuccess", "Quota override added")) },
      );
    }),
  );

  const activeMutation = isEdit ? updateMutation : createMutation;
  const submitError = useMemo(
    () => (activeMutation.error ? quotaOverrideErrorMessage(activeMutation.error, isEdit ? "update" : "create") : null),
    [activeMutation.error, isEdit],
  );

  const identifierType = form.watch("identifier_type");

  return {
    form,
    isEdit,
    identifierType,
    submit,
    isSubmitting: activeMutation.isPending,
    submitError,
  };
}
