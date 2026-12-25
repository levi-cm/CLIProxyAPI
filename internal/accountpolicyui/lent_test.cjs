const { test } = require("node:test");
const assert = require("node:assert/strict");
const dashboard = require("./assets/account-policy-dashboard.js");

const at = (value) => "at " + value;
const status = {
  profile: "friend",
  used_percent: 58,
  kept_percent: 27.246,
  usable_percent: 14.754,
  release_at: "R",
  reset_at: "W",
  active_requests: 1,
  max_parallel: 2,
};

test("own accounts have no lent lines", () => {
  assert.deepEqual(dashboard.lentView(undefined, at), []);
});

test("an open lent account shows kept, usable and release", () => {
  assert.deepEqual(dashboard.lentView(status, at), [
    "Weekly allowance: kept now 27.2%, still usable 14.7%, kept share released at R",
    "Requests at the same time: 1 of 2",
    "Open for new conversations.",
  ]);
});

test("the reason, the timers and a tighter Fable window are named", () => {
  const paused = dashboard.lentView(
    { ...status, paused_until: "P", reason: "lent_paused" },
    at,
  );
  assert.ok(paused.includes("Paused until at P"));
  assert.match(paused.at(-1), /^No new conversations/);
  const more = dashboard.lentView({ ...status, use_more_until: "M" }, at);
  assert.doesNotMatch(more[0], /released/);
  assert.ok(more.includes("Uses more until at M: only the floor is kept"));
  const window = dashboard.lentView(
    { ...status, reason: "lent_five_hour_share", five_hour_reset_at: "F" },
    at,
  );
  assert.match(window.at(-1), /It ends at F\.$/);
  const fable = dashboard.lentView(
    {
      ...status,
      fable: { ...status, usable_percent: 0, reason: "lent_kept_share" },
    },
    at,
  );
  assert.ok(fable.includes("Fable: kept now 27.2%, still usable 0%"));
  assert.match(fable.at(-1), /^Fable: No new conversations: the kept share/);
});

test("usage that is not known yet is never shown as a number", () => {
  const lines = dashboard.lentView(
    {
      profile: "friend",
      kept_percent: 50,
      usable_percent: 0,
      active_requests: 0,
      max_parallel: 0,
      reason: "lent_usage_unknown",
    },
    at,
  );
  assert.equal(lines[0], "Weekly allowance: kept now 50%, still usable unknown");
  assert.match(lines.at(-1), /not known yet/);
});

test("addresses are shown shortened", () => {
  assert.equal(dashboard.maskEmail("friend@example.com"), "fr***@example.com");
  assert.equal(dashboard.maskEmail("f@example.com"), "f***@example.com");
  assert.equal(dashboard.maskEmail("nonsense"), "***");
});
