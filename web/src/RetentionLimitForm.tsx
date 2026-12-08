import { type ComponentPropsWithoutRef, type FormEventHandler, type ReactNode, useState } from "react";
import { Button } from "./ui/Button";
import { useDateTime } from "./ui/DateTime";
import { binarySize, formatNumber } from "./ui/formatNumber";
import { NumberField } from "./ui/NumberField";
import { SettingsRow } from "./ui/SettingsRow";
import { Tooltip } from "./ui/Tooltip";

function retentionUsage(used: number | undefined, limit: number | undefined) {
  if (used === undefined || limit === undefined || !Number.isFinite(used) || !Number.isFinite(limit) || used < 0 || limit <= 0) {
    return { text: "Usage unknown", overLimit: false, known: false };
  }
  const overLimit = used > limit;
  const percent = formatNumber(used / limit * 100);
  const percentText = overLimit && percent === "100" ? ">100%" : `${percent}%`;
  return {
    text: `Used ${binarySize(used)} of ${binarySize(limit)} (${percentText}${overLimit ? ", over limit" : ""})`,
    overLimit,
    known: true,
  };
}

type RetentionLimitFormProps = {
  id: "execution-output" | "conversation-history";
  label: string;
  formName: string;
  limitBytes?: number;
  usedBytes?: number;
  usageObservedAt?: string;
  input: Pick<ComponentPropsWithoutRef<"input">, "min" | "value" | "disabled" | "aria-invalid" | "onChange">;
  warning?: string;
  saving: boolean;
  canSave: boolean;
  onSubmit: FormEventHandler<HTMLFormElement>;
  children?: ReactNode;
};

export function RetentionLimitForm({
  id, label, formName, limitBytes, usedBytes, usageObservedAt, input, warning, saving, canSave, onSubmit, children,
}: RetentionLimitFormProps) {
  const { formatDateTime } = useDateTime();
  const [fieldTooltipOpen, setFieldTooltipOpen] = useState<boolean>();
  const usage = retentionUsage(usedBytes, limitBytes);
  const measuredAt = usage.known && usageObservedAt && Number.isFinite(Date.parse(usageObservedAt)) ? usageObservedAt : undefined;
  const measurement = measuredAt ? `Last measured: ${formatDateTime(measuredAt)}` : undefined;
  const measuredID = measurement && `${id}-measured`;
  const describedBy = [`${id}-usage`, `${id}-hint`, warning && `${id}-warning`, measuredID].filter(Boolean).join(" ");
  const usageLine = (
    <span
      id={`${id}-usage`}
      className="account-retention-usage"
      data-over-limit={usage.overLimit || undefined}
      onPointerEnter={() => { if (fieldTooltipOpen === false) setFieldTooltipOpen(true); }}
    >{usage.text}</span>
  );

  return (
    <form className="account-retention-form" aria-label={formName} noValidate onSubmit={onSubmit}>
      <SettingsRow
        label={label}
        labelFor={`${id}-limit`}
        labelID={`${id}-label`}
        hint={measurement ? <Tooltip label={measurement} opened={fieldTooltipOpen}>{usageLine}</Tooltip> : usageLine}
        detail={<span id={`${id}-hint`}>The oldest records are removed when the limit is reached.</span>}
      >
        <NumberField
          {...input}
          id={`${id}-limit`}
          unit="GiB"
          step="any"
          groupClassName="account-retention-control"
          aria-labelledby={`${id}-label`}
          aria-describedby={describedBy}
          onFocus={() => setFieldTooltipOpen(true)}
          onBlur={() => setFieldTooltipOpen(undefined)}
          onKeyDown={event => {
            if (event.key === "Escape" && measurement && fieldTooltipOpen) {
              setFieldTooltipOpen(false);
              event.stopPropagation();
            }
          }}
          action={<Button appearance="compact" variant="secondary" type="submit" disabled={!canSave}>{saving ? "Saving…" : "Save"}</Button>}
        />
      </SettingsRow>
      {measurement && <span id={measuredID} hidden>{measurement}</span>}
      {warning && <p id={`${id}-warning`} className="account-retention-warning">{warning}</p>}
      {children}
    </form>
  );
}
