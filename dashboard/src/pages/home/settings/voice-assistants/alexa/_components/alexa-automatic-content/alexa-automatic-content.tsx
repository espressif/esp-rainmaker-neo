/*
 * SPDX-FileCopyrightText: 2024-2026 Espressif Systems (Shanghai) CO LTD
 *
 * SPDX-License-Identifier: Apache-2.0
 */

import { useTranslation } from "react-i18next";
import { CheckCircle2, RefreshCw, RotateCcw, Sparkles } from "lucide-react";
import {
  Button,
  MonospaceContent,
  SectionCard,
  Skeleton,
  StatusBadge,
  Typography,
} from "@espressif/dashboard-ui-components/components";
import { CustomIcon } from "@/components/custom-icon";
import { isNotFoundError, normalizeApiError } from "@/lib/normalize-api-error";
import type { AlexaSetupStatus } from "@/api/integrations";
import { isSetupConfigured } from "../../_utils/alexa-setup-status";
import type { AlexaAutomaticContentProps } from "./alexa-automatic-content.props";

function SetupFailedNote({ status }: { status: AlexaSetupStatus }) {
  const { t } = useTranslation("voice-assistants");
  const stage = status.stage ?? "-";
  return (
    <Typography variant="body2" as="p" className="text-destructive">
      {status.status === "FAILED"
        ? t(
            "alexa.autoCreate.failedDescription",
            'Configuration failed at "{{stage}}": {{error}}',
            {
              stage,
              error: status.error ?? "-",
            },
          )
        : t(
            "alexa.autoCreate.stalledDescription",
            'Configuration stopped responding at "{{stage}}". Create the skill again.',
            {
              stage,
            },
          )}
    </Typography>
  );
}

interface SetupActionProps {
  isConfigured: boolean;
  isRunning: boolean;
  hasFailed: boolean;
  onClick: () => void;
}

function SetupAction({ isConfigured, isRunning, hasFailed, onClick }: SetupActionProps) {
  const { t } = useTranslation("voice-assistants");

  if (isConfigured) {
    return (
      <div className="flex items-center gap-3">
        <StatusBadge
          label={t("alexa.autoCreate.configured", "Configured")}
          icon={CheckCircle2}
          color="success"
          variant="gradient"
        />
        <Button
          type="button"
          variant="outline"
          size="lg"
          fullWidth={false}
          onClick={onClick}
          startIcon={<RefreshCw className="h-4 w-4" aria-hidden />}
        >
          {t("alexa.autoCreate.reconfigureButton", "Reconfigure")}
        </Button>
      </div>
    );
  }

  let label = t("alexa.autoCreate.startButton", "Set up Alexa");
  if (isRunning) {
    label = t("alexa.autoCreate.settingUpButton", "Setting up…");
  } else if (hasFailed) {
    label = t("alexa.autoCreate.retryButton", "Retry setup");
  }
  const Icon = hasFailed ? RotateCcw : Sparkles;

  return (
    <Button
      type="button"
      variant="default"
      color="primary"
      size="lg"
      fullWidth={false}
      onClick={onClick}
      disabled={isRunning}
      loading={isRunning}
      startIcon={<Icon className="h-4 w-4" aria-hidden />}
    >
      {label}
    </Button>
  );
}

/**
 * Automatic mode's half of the Alexa tab, laid out like the manual card it sits beside:
 * one SectionCard whose action lives top-right. A 404 (or an empty payload) means "no
 * skill created yet" rather than a fault, same as the manual side reads it.
 */
export default function AlexaAutomaticContent({
  data,
  isLoading,
  error,
  onCreateSkill,
  pendingSkillId,
  pendingStage,
  failedStatus,
}: AlexaAutomaticContentProps) {
  const { t } = useTranslation(["voice-assistants", "common"]);
  // A failed run's skill is not the live one; its id is in the failure message.
  const shownSkillId = pendingSkillId ?? data?.skill_id;

  if (isLoading) {
    return (
      <div className="flex flex-col gap-4">
        <Skeleton className="h-24 w-full" />
        <Skeleton className="h-16 w-full" />
      </div>
    );
  }

  if (error && !isNotFoundError(error)) {
    return (
      <SectionCard
        variant="outline"
        color="error"
        primaryText={normalizeApiError(
          error,
          t("alexa.fetchError", "Failed to load Alexa configuration"),
        )}
        icon={<CustomIcon type="amazon-alexa" size={20} aria-hidden />}
        allowCollapse={false}
      />
    );
  }

  return (
    <SectionCard
      icon={<CustomIcon type="amazon-alexa" size={24} aria-hidden />}
      primaryText={t("alexa.autoCreate.heading", "Automatic Alexa Configuration")}
      secondaryText={t(
        "alexa.autoCreate.secondaryText",
        "Creates or updates your Alexa skill and connects it to Neo in one step",
      )}
      allowCollapse={false}
      color="mist"
      variant="outline"
      size="lg"
      actions={
        <SetupAction
          isConfigured={isSetupConfigured(data, pendingSkillId, failedStatus)}
          isRunning={Boolean(pendingSkillId)}
          hasFailed={Boolean(failedStatus)}
          onClick={onCreateSkill}
        />
      }
    >
      <div className="flex flex-col gap-4">
        {pendingSkillId ? (
          <Typography variant="body2" as="p">
            {t(
              "alexa.autoCreate.pendingDescription",
              "The skill is being configured. This usually takes a minute or two.",
            )}
            {pendingStage
              ? ` ${t("alexa.autoCreate.pendingStage", "Current step: {{stage}}.", { stage: pendingStage })}`
              : null}
          </Typography>
        ) : null}

        {failedStatus ? <SetupFailedNote status={failedStatus} /> : null}

        {shownSkillId ? (
          <MonospaceContent
            title={t("alexa.skillId", "Skill ID")}
            value={shownSkillId}
            color="mist"
          />
        ) : null}

        {data?.lwa_client_id ? (
          <MonospaceContent
            title={t("alexa.autoCreate.connectedAccount", "Amazon account used for setup (security profile)")}
            value={data.lwa_client_id}
            color="mist"
          />
        ) : null}

        {shownSkillId || failedStatus ? null : (
          <Typography variant="body2" as="p" className="text-muted-foreground">
            {t(
              "alexa.autoCreate.emptyDescription",
              "No skill created from here yet. You need a Login with Amazon security profile.",
            )}
          </Typography>
        )}
      </div>
    </SectionCard>
  );
}
