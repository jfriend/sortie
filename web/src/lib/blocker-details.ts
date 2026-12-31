import type { BlockerDetailsResponse, HoldResponse } from "@/api/types.gen";

/** The hold reasons whose rows offer the blocker details control. */
const BLOCKER_REASONS: readonly HoldResponse["reason"][] = [
  "blocked_by",
  "blockers_unresolved",
  "blockers_incomplete",
];

/** Whether a held row held for its blockers carries the control that loads them on request. */
export function showsBlockerControl(reason: HoldResponse["reason"]): boolean {
  return BLOCKER_REASONS.includes(reason);
}

/** What an expanded held row shows for one issue detail's blocker details. */
export type BlockerDetailView =
  | { kind: "loaded"; names: readonly string[] }
  | { kind: "unavailable" };

/**
 * The identifier list of a loaded read, display form first, and unavailable for every other
 * outcome: a read that failed, one that does not apply, an absent member, and a loaded read
 * holding no blocker.
 */
export function blockerDetailView(
  details: BlockerDetailsResponse | null | undefined,
): BlockerDetailView {
  if (
    details?.status !== "loaded" ||
    details.blockers === undefined ||
    details.blockers.length === 0
  ) {
    return { kind: "unavailable" };
  }
  return {
    kind: "loaded",
    names: details.blockers.map(
      (blocker) => blocker.display_identifier || blocker.issue_identifier,
    ),
  };
}
