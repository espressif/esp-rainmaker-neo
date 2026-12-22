/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useCallback, useMemo } from "react";
import { useTranslation } from "react-i18next";
import { useSetState } from "react-use";
import { Plus, UsersRound } from "lucide-react";
import {
  Button,
  SectionCard,
  toast,
} from "@espressif/dashboard-ui-components/components";
import {
  useDeleteQuotaOverride,
  useQuotaOverrides,
  type QuotaOverride,
} from "@/api/claiming";
import { quotaOverrideErrorMessage } from "../../_utils/quota-overrides.utils";
import QuotaOverridesMainContent from "../quota-overrides-main-content";
import QuotaOverrideFormDialog from "../quota-override-form-dialog";

const EMPTY_QUOTA_OVERRIDES: QuotaOverride[] = [];

interface QuotaOverridesCardState {
  isFormOpen: boolean;
  /** The row being edited; null while adding a new override. */
  editingOverride: QuotaOverride | null;
}

const INITIAL_STATE: QuotaOverridesCardState = {
  isFormOpen: false,
  editingOverride: null,
};

/** Per-user quota overrides: the full table with client-side search and paging, plus add, edit and delete. */
export default function QuotaOverridesCard() {
  const { t } = useTranslation("claiming");
  const { data, isLoading, error } = useQuotaOverrides();
  const deleteMutation = useDeleteQuotaOverride();
  const [state, setState] = useSetState<QuotaOverridesCardState>(INITIAL_STATE);

  const openCreate = useCallback(
    () => setState({ isFormOpen: true, editingOverride: null }),
    [setState],
  );

  const openEdit = useCallback(
    (quotaOverride: QuotaOverride) => setState({ isFormOpen: true, editingOverride: quotaOverride }),
    [setState],
  );

  const closeForm = useCallback(
    () => setState({ isFormOpen: false, editingOverride: null }),
    [setState],
  );

  const { mutate: deleteOverride, reset: clearDeleteError } = deleteMutation;

  // ConfirmationDialog closes itself once onConfirm settles, so a failure is reported above the table instead of in the dialog.
  const handleDelete = useCallback(
    (userId: string) =>
      deleteOverride(userId, {
        onSuccess: () => toast.success(t("delete.success", "Quota override removed")),
      }),
    [deleteOverride, t],
  );

  const deleteError = useMemo(
    () => (deleteMutation.error ? quotaOverrideErrorMessage(deleteMutation.error, "delete") : null),
    [deleteMutation.error],
  );

  return (
    <SectionCard
      icon={<UsersRound className="h-5 w-5" aria-hidden />}
      primaryText={t("overrides.heading", "Quota overrides")}
      secondaryText={t(
        "overrides.secondaryText",
        "Users whose claim quota differs from the default. A quota of 0 blocks new claims.",
      )}
      allowCollapse={false}
      color="silver"
      variant="outline"
      size="lg"
      actions={
        <Button
          type="button"
          variant="default"
          fullWidth={false}
          startIcon={<Plus className="h-4 w-4" aria-hidden />}
          onClick={openCreate}
        >
          {t("overrides.addButton", "Add override")}
        </Button>
      }
    >
      <QuotaOverridesMainContent
        quotaOverrides={data ?? EMPTY_QUOTA_OVERRIDES}
        isLoading={isLoading}
        error={error}
        deletingUserId={deleteMutation.isPending ? deleteMutation.variables : null}
        deleteError={deleteError}
        onEdit={openEdit}
        onDelete={handleDelete}
        onCancelDelete={clearDeleteError}
      />

      {state.isFormOpen && (
        <QuotaOverrideFormDialog
          quotaOverride={state.editingOverride ?? undefined}
          onClose={closeForm}
        />
      )}
    </SectionCard>
  );
}
