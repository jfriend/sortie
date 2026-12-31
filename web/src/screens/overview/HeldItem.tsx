import { useQuery } from "@tanstack/react-query";
import { useId, useState } from "react";

import { getIssue } from "@/api/client";
import { queryKeys } from "@/api/queries";
import { ChevronDownIcon, ExternalLinkIcon, LoaderCircleIcon } from "@/components/icons";
import { ServedText } from "@/components/ServedText";
import { Button, buttonStyles } from "@/components/ui/button";
import { blockerDetailView, showsBlockerControl } from "@/lib/blocker-details";
import { cn } from "@/lib/cn";
import { fmtAgo } from "@/lib/format";
import { safeHttpUrl } from "@/lib/links";

import type { HeldIssueResponse } from "@/api/types.gen";

export interface HeldItemProps {
  row: HeldIssueResponse;
  /** Server-clock time in epoch milliseconds that the hold's age measures against. */
  now: number;
}

/** What the expanded blocker region shows while its read runs, fails, or answers. */
function BlockerDetails({ row, open }: { row: HeldIssueResponse; open: boolean }) {
  const detail = useQuery({
    queryKey: queryKeys.issue(row.issue_identifier),
    queryFn: ({ signal }) => getIssue(row.issue_identifier, signal),
    enabled: open,
  });
  if (detail.isPending) {
    return (
      <p className="flex items-center gap-xs text-body-sm text-ink-muted">
        <LoaderCircleIcon className="animate-spin motion-reduce:animate-none" />
        Loading blocker details
      </p>
    );
  }
  if (detail.isError) {
    return <p className="text-body-sm text-ink-muted">blocker details unavailable</p>;
  }
  const view = blockerDetailView(detail.data.blocker_details);
  if (view.kind === "unavailable") {
    return <p className="text-body-sm text-ink-muted">blocker details unavailable</p>;
  }
  return (
    <ul className="flex flex-wrap gap-x-md gap-y-xxs">
      {view.names.map((name, index) => (
        <li key={`${name}#${index}`} className="text-body-sm text-ink-body tabular-nums">
          {name}
        </li>
      ))}
    </ul>
  );
}

/** It opens nothing inside the dashboard except, for a blocker hold, the row's blocker details. */
export function HeldItem({ row, now }: HeldItemProps) {
  const key = row.display_identifier || row.issue_identifier;
  const url = safeHttpUrl(row.issue_url);
  const canExpand = showsBlockerControl(row.hold.reason);
  const [open, setOpen] = useState(false);
  const regionId = useId();

  return (
    <li className="grid grid-cols-[minmax(0,1fr)_auto] gap-x-md gap-y-xxs p-md max-md:grid-cols-[minmax(0,1fr)]">
      <p className="flex min-w-0 flex-wrap items-baseline gap-x-sm gap-y-xxs">
        <span className="text-body-md font-medium text-ink">{row.issue_title || key}</span>
        {row.issue_title ? (
          <span className="text-body-sm whitespace-nowrap text-ink-muted tabular-nums">{key}</span>
        ) : undefined}
      </p>
      <p className="text-body-md text-ink-body">
        <ServedText text={row.hold.reason_text} />
      </p>
      <p className="text-body-sm text-ink-muted">
        <ServedText text={row.hold.release_text} />
      </p>
      <div className="col-start-2 row-span-3 row-start-1 flex flex-col items-end justify-between gap-xs max-md:col-start-1 max-md:row-span-1 max-md:row-start-auto max-md:flex-row-reverse max-md:items-center max-md:justify-end">
        {/* Takes the first line's height, so the age stands on the title's baseline. */}
        <span className="text-body-sm leading-(--text-body-md--line-height) whitespace-nowrap text-ink-muted tabular-nums">
          {fmtAgo(row.hold.held_since, now)}
        </span>
        <div className="flex flex-col items-end gap-xs max-md:flex-row max-md:items-center">
          {url === null ? undefined : (
            <a
              href={url}
              target="_blank"
              rel="noopener noreferrer"
              title={`Open ${key} in the tracker`}
              className={buttonStyles("secondary")}
            >
              <ExternalLinkIcon />
              Issue
            </a>
          )}
          {canExpand ? (
            <Button
              variant="secondary"
              aria-expanded={open}
              aria-controls={regionId}
              onClick={() => setOpen((wasOpen) => !wasOpen)}
            >
              <ChevronDownIcon className={cn(!open && "-rotate-90")} />
              Blockers
            </Button>
          ) : undefined}
        </div>
      </div>
      {canExpand && open ? (
        <div id={regionId} className="col-span-full">
          <BlockerDetails row={row} open={open} />
        </div>
      ) : undefined}
    </li>
  );
}
