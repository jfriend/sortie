import assert from "node:assert/strict";
import { describe, test } from "node:test";

import { blockerDetailView, showsBlockerControl } from "./blocker-details.ts";

describe("showsBlockerControl", () => {
  test("blocker holds carry the control", () => {
    for (const reason of ["blocked_by", "blockers_unresolved", "blockers_incomplete"]) {
      assert.equal(showsBlockerControl(reason), true, reason);
    }
  });

  test("every other hold does not", () => {
    for (const reason of ["wip_limit", "agent_slots_full", "blockers_not_read", "usage_limit"]) {
      assert.equal(showsBlockerControl(reason), false, reason);
    }
  });
});

describe("blockerDetailView", () => {
  test("loaded names prefer the display identifier", () => {
    const view = blockerDetailView({
      status: "loaded",
      blockers: [
        { issue_id: "1", issue_identifier: "MT-1", display_identifier: "org/MT-1" },
        { issue_id: "2", issue_identifier: "MT-2" },
      ],
    });
    assert.deepEqual(view, { kind: "loaded", names: ["org/MT-1", "MT-2"] });
  });

  test("unavailable and not applicable read as unavailable", () => {
    assert.deepEqual(blockerDetailView({ status: "unavailable", error_kind: "unknown" }), {
      kind: "unavailable",
    });
    assert.deepEqual(blockerDetailView({ status: "not_applicable" }), { kind: "unavailable" });
  });

  test("an absent member and an empty loaded list read as unavailable", () => {
    assert.deepEqual(blockerDetailView(undefined), { kind: "unavailable" });
    assert.deepEqual(blockerDetailView(null), { kind: "unavailable" });
    assert.deepEqual(blockerDetailView({ status: "loaded", blockers: [] }), {
      kind: "unavailable",
    });
    assert.deepEqual(blockerDetailView({ status: "loaded" }), { kind: "unavailable" });
  });
});
