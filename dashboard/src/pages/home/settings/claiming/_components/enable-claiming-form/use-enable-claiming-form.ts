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
import { useEnableClaiming, type ClaimingConfig, type ClaimingConfigRequest } from "@/api/claiming";
import { voidFormSubmit } from "@/lib/void-form-submit";
import { CA_KEY_MISMATCH_ERROR, enableClaimingErrorMessage } from "../../_utils/claiming-config.utils";
import {
  buildEnableClaimingFormSchema,
  enableClaimingFormDefaults,
  getEnableClaimingFormSchemaMessages,
  toClaimingConfig,
  type EnableClaimingFormValues,
} from "./enable-claiming-form.schema";

interface UseEnableClaimingFormOptions {
  storedConfig: ClaimingConfig;
  caKeyMismatch: boolean;
}

/** Owns the enable form: schema, the store-then-mint mutation, and the forced re-mint a stale CA needs. */
export function useEnableClaimingForm({ storedConfig, caKeyMismatch }: UseEnableClaimingFormOptions) {
  const { t } = useTranslation("claiming");
  const enableMutation = useEnableClaiming();

  const schema = useMemo(
    () => buildEnableClaimingFormSchema(getEnableClaimingFormSchemaMessages(t)),
    [t],
  );

  const form = useForm<EnableClaimingFormValues>({
    resolver: zodResolver(schema),
    defaultValues: enableClaimingFormDefaults(storedConfig),
    mode: "onSubmit",
  });

  const enable = (config: ClaimingConfigRequest, forceCA: boolean) => {
    enableMutation.mutate(
      { config, forceCA },
      { onSuccess: () => toast.success(t("enable.success", "Assisted claiming is enabled")) },
    );
  };

  const submit = voidFormSubmit(
    form.handleSubmit((values) => enable(toClaimingConfig(values), false)),
  );

  // Validates and sends the form as it stands, so it works for a mismatch the page opened on as well as one a submit hit.
  const replaceCA = form.handleSubmit((values) => enable(toClaimingConfig(values), true));

  // The page can open on a CA mismatch before any submit, so that error shows until the first attempt.
  const submitError = useMemo(() => {
    if (enableMutation.error) {
      return enableClaimingErrorMessage(enableMutation.error);
    }
    if (caKeyMismatch && enableMutation.isIdle) {
      return CA_KEY_MISMATCH_ERROR;
    }
    return null;
  }, [caKeyMismatch, enableMutation.error, enableMutation.isIdle]);

  return {
    form,
    submit,
    replaceCA,
    isSubmitting: enableMutation.isPending,
    submitError,
  };
}
