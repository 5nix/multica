"use client";

import { useId } from "react";
import type { PersonalPublishMode } from "@multica/core/types/project";
import { useT } from "../../i18n";

const modes = ["local", "branch", "pr", "main"] as const;

export function usePublishModeLabels() {
  const { t } = useT("projects");
  return {
    local: t(($) => $.web.personal_repo.local),
    branch: t(($) => $.web.personal_repo.branch),
    pr: t(($) => $.web.personal_repo.pr),
    main: t(($) => $.web.personal_repo.main),
  };
}

export function PublishModeField({ value, disabled, onChange }: {
  value: PersonalPublishMode;
  disabled: boolean;
  onChange: (mode: PersonalPublishMode) => void;
}) {
  const id = useId();
  const { t } = useT("projects");
  const labels = usePublishModeLabels();
  const hints = {
    local: t(($) => $.web.personal_repo.local_hint),
    branch: t(($) => $.web.personal_repo.branch_hint),
    pr: t(($) => $.web.personal_repo.pr_hint),
    main: t(($) => $.web.personal_repo.main_hint),
  };
  return (
    <div className="space-y-1 text-caption">
      <label htmlFor={id} className="font-medium">{t(($) => $.web.personal_repo.publish_mode)}</label>
      <select
        id={id}
        name="personal_publish_mode"
        value={value}
        disabled={disabled}
        aria-describedby={`${id}-hint`}
        className="h-8 w-full rounded-md border bg-background px-2 focus-visible:ring-1 focus-visible:ring-ring"
        onChange={(event) => {
          const mode = modes.find((item) => item === event.target.value);
          if (mode) onChange(mode);
        }}
      >
        {modes.map((mode) => <option key={mode} value={mode}>{labels[mode]}</option>)}
      </select>
      <p id={`${id}-hint`} className="text-muted-foreground">{hints[value]}</p>
    </div>
  );
}
