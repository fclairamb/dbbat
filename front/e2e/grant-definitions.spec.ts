import { type Page } from "@playwright/test";
import { test, expect, loginAs } from "./fixtures";

/**
 * Regression coverage for the grant-definition edit page.
 *
 * Bug: `DefinitionDialog` was mounted once (with `editing = null`) and seeded
 * all of its form fields from the `editing` prop via `useState` initializers,
 * which only run on first mount. Clicking "Edit" updated the prop but the
 * already-mounted dialog never re-read it, so the edit form opened empty —
 * silently overwriting the definition with blank/default values on save.
 *
 * The fix keys the page on `editing?.uid ?? "new"` so it remounts (and its
 * initializers re-run) whenever the target changes. These tests lock that in,
 * plus the sibling staleness paths (Edit A -> New, Edit A -> Edit B).
 */

const DEFS_URL = "grant-definitions";

/** Open the "New Grant Definition" dialog and wait for it to be interactive. */
async function openCreateDialog(page: Page) {
  await page.getByTestId("create-grant-definition-button").click();
  await page.waitForSelector('[role="dialog"]');
  await expect(page.getByTestId("grant-definition-name")).toBeVisible();
}

/**
 * Fill the definition page with the given values. Assumes the page is open
 * and freshly mounted (blank).
 */
async function fillDefinition(
  page: Page,
  opts: {
    name: string;
    description: string;
    durationValue: string;
    durationUnitLabel: "Minutes" | "Hours" | "Days";
    controls: string[]; // e.g. ["read_only", "block_ddl"]
    maxQueries?: string;
    maxBytesValue?: string;
    bytesUnit?: "KB" | "MB" | "GB";
  }
) {
  await page.getByTestId("grant-definition-name").fill(opts.name);
  await page.getByTestId("grant-definition-description").fill(opts.description);
  await page
    .getByTestId("grant-definition-duration-value")
    .fill(opts.durationValue);

  // Radix Select for the duration unit.
  await page.getByTestId("grant-definition-duration-unit").click();
  await page.getByRole("option", { name: opts.durationUnitLabel }).click();

  // Set every control deterministically (check the desired ones, uncheck the
  // rest) so the helper is idempotent regardless of any state the page may
  // have retained from a prior open.
  for (const c of [
    "read_only",
    "block_copy",
    "block_ddl",
    "block_opaque_dynamic_sql",
  ]) {
    const box = page.locator(`#def-${c}`);
    const want = opts.controls.includes(c);
    if ((await box.isChecked()) !== want) {
      await box.click();
    }
  }

  if (opts.maxQueries) {
    await page.getByTestId("grant-definition-max-queries").fill(opts.maxQueries);
  }
  if (opts.maxBytesValue) {
    await page.getByTestId("grant-definition-max-bytes").fill(opts.maxBytesValue);
    if (opts.bytesUnit) {
      await page.getByTestId("grant-definition-bytes-unit").click();
      await page.getByRole("option", { name: opts.bytesUnit, exact: true }).click();
    }
  }
}

/** Submit the page and wait for it to close. */
async function submitDialog(page: Page) {
  await page.getByTestId("grant-definition-submit").click();
  await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);
}

/** Locate the table row for a definition by its (unique) name. */
function rowByName(page: Page, name: string) {
  return page.locator("tr", { hasText: name });
}

/** Open the edit page for the definition whose row contains `name`. */
async function openEditDialog(page: Page, name: string) {
  const row = rowByName(page, name);
  await expect(row).toBeVisible();
  await row.locator('[data-testid^="edit-grant-definition-"]').click();
  await expect(page.getByTestId("edit-definition-page")).toBeVisible();
  await expect(page.getByTestId("grant-definition-name")).toBeVisible();
}

test.describe("Grant Definition edit page prefill", () => {
  test("edit page is pre-filled with the definition's saved values", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const name = `E2E Prefill ${Date.now()}`;
    const description = "distinctive prefill description";

    await openCreateDialog(page);
    await fillDefinition(page, {
      name,
      description,
      durationValue: "3",
      durationUnitLabel: "Days",
      controls: ["read_only", "block_ddl"],
      maxQueries: "4200",
      maxBytesValue: "7",
      bytesUnit: "GB",
    });
    await submitDialog(page);

    // Re-open via the pencil — this is the assertion that failed before the fix.
    await openEditDialog(page, name);

    await expect(page.getByTestId("grant-definition-name")).toHaveValue(name);
    await expect(page.getByTestId("grant-definition-description")).toHaveValue(
      description
    );
    await expect(
      page.getByTestId("grant-definition-duration-value")
    ).toHaveValue("3");
    await expect(
      page.getByTestId("grant-definition-duration-unit")
    ).toContainText("Days");

    await expect(page.locator("#def-read_only")).toBeChecked();
    await expect(page.locator("#def-block_ddl")).toBeChecked();
    await expect(page.locator("#def-block_copy")).not.toBeChecked();

    await expect(page.getByTestId("grant-definition-max-queries")).toHaveValue(
      "4200"
    );
    await expect(page.getByTestId("grant-definition-max-bytes")).toHaveValue(
      "7"
    );
    await expect(
      page.getByTestId("grant-definition-bytes-unit")
    ).toContainText("GB");
  });

  test("editing one field persists it and leaves the rest intact", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const name = `E2E EditOne ${Date.now()}`;
    const description = "edit-one description";

    await openCreateDialog(page);
    await fillDefinition(page, {
      name,
      description,
      durationValue: "2",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
      maxQueries: "100",
    });
    await submitDialog(page);

    // Change only the max-queries value.
    await openEditDialog(page, name);
    await page.getByTestId("grant-definition-max-queries").fill("500");
    await submitDialog(page);

    // Re-open: the edit stuck and every other field survived.
    await openEditDialog(page, name);
    await expect(page.getByTestId("grant-definition-max-queries")).toHaveValue(
      "500"
    );
    await expect(page.getByTestId("grant-definition-name")).toHaveValue(name);
    await expect(page.getByTestId("grant-definition-description")).toHaveValue(
      description
    );
    await expect(
      page.getByTestId("grant-definition-duration-value")
    ).toHaveValue("2");
    await expect(
      page.getByTestId("grant-definition-duration-unit")
    ).toContainText("Hours");
    await expect(page.locator("#def-read_only")).toBeChecked();
  });

  test("staleness: Edit A then New opens a blank form", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const name = `E2E EditThenNew ${Date.now()}`;

    await openCreateDialog(page);
    await fillDefinition(page, {
      name,
      description: "edit-then-new",
      durationValue: "5",
      durationUnitLabel: "Days",
      controls: ["block_copy"],
    });
    await submitDialog(page);

    // Edit A, then close.
    await openEditDialog(page, name);
    await expect(page.getByTestId("grant-definition-name")).toHaveValue(name);
    await page.getByRole("button", { name: "Cancel" }).click();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);

    // New must be blank — not carrying A's values.
    await openCreateDialog(page);
    await expect(page.getByTestId("grant-definition-name")).toHaveValue("");
    await expect(page.getByTestId("grant-definition-description")).toHaveValue(
      ""
    );
    await expect(page.locator("#def-block_copy")).not.toBeChecked();
  });

  test("staleness: New then New opens a blank form", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const name = `E2E NewThenNew ${Date.now()}`;

    // Create a definition (first New).
    await openCreateDialog(page);
    await fillDefinition(page, {
      name,
      description: "new-then-new",
      durationValue: "4",
      durationUnitLabel: "Hours",
      controls: ["read_only", "block_ddl"],
      maxQueries: "321",
    });
    await submitDialog(page);

    // Two consecutive New opens share the uid->"new" key, so only unmounting the
    // dialog on close guarantees the second New starts blank rather than
    // retaining the values just submitted.
    await openCreateDialog(page);
    await expect(page.getByTestId("grant-definition-name")).toHaveValue("");
    await expect(page.getByTestId("grant-definition-description")).toHaveValue(
      ""
    );
    await expect(page.getByTestId("grant-definition-max-queries")).toHaveValue(
      ""
    );
    await expect(page.locator("#def-read_only")).not.toBeChecked();
    await expect(page.locator("#def-block_copy")).not.toBeChecked();
    await expect(page.locator("#def-block_ddl")).not.toBeChecked();
  });

  test("staleness: Edit A then Edit B loads B's values", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const stamp = Date.now();
    const nameA = `E2E DefA ${stamp}`;
    const nameB = `E2E DefB ${stamp}`;

    await openCreateDialog(page);
    await fillDefinition(page, {
      name: nameA,
      description: "definition A",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await submitDialog(page);

    await openCreateDialog(page);
    await fillDefinition(page, {
      name: nameB,
      description: "definition B",
      durationValue: "9",
      durationUnitLabel: "Days",
      controls: ["block_ddl"],
    });
    await submitDialog(page);

    // Edit A, close, then Edit B — B's values must load, not A's.
    await openEditDialog(page, nameA);
    await expect(page.getByTestId("grant-definition-name")).toHaveValue(nameA);
    await page.getByRole("button", { name: "Cancel" }).click();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);

    await openEditDialog(page, nameB);
    await expect(page.getByTestId("grant-definition-name")).toHaveValue(nameB);
    await expect(page.getByTestId("grant-definition-description")).toHaveValue(
      "definition B"
    );
    await expect(
      page.getByTestId("grant-definition-duration-value")
    ).toHaveValue("9");
    await expect(
      page.getByTestId("grant-definition-duration-unit")
    ).toContainText("Days");
    await expect(page.locator("#def-block_ddl")).toBeChecked();
    await expect(page.locator("#def-read_only")).not.toBeChecked();
  });
});

test.describe("Grant Definition inline auto-approve toggle", () => {
  test("toggling the inline switch enables auto-approve and a subsequent request is approved instantly", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const name = `E2E AutoApprove ${Date.now()}`;

    // Create a manual (non-auto-approve) definition via the dialog.
    await openCreateDialog(page);
    await fillDefinition(page, {
      name,
      description: "starts manual, flipped via inline toggle",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await submitDialog(page);

    const row = rowByName(page, name);
    await expect(row).toBeVisible();
    const toggle = row.locator('[data-testid^="grant-definition-auto-approve-"]');
    await expect(toggle).toBeVisible();
    await expect(toggle).toHaveAttribute("data-state", "unchecked");

    // Flip it on: a confirmation dialog must appear before it takes effect.
    await toggle.click();
    await page.waitForSelector('[role="alertdialog"]');
    await expect(
      page.getByTestId("confirm-grant-definition-auto-approve")
    ).toBeVisible();
    await page.getByTestId("confirm-grant-definition-auto-approve").click();
    await expect(page.locator('[role="alertdialog"]')).toBeHidden();

    await expect(toggle).toHaveAttribute("data-state", "checked");

    // A request against this now-auto-approved definition should be approved
    // instantly rather than landing in the pending queue.
    await page.goto("grant-requests");
    await page.waitForLoadState("networkidle");
    await page.getByTestId("request-grant-button").click();
    await page.waitForSelector('[role="dialog"]');

    await page.getByTestId("grant-request-definition").click();
    await page.getByRole("option", { name }).click();

    await page.getByTestId("grant-request-database").click();
    await page.getByRole("option").first().click();

    await page
      .getByTestId("grant-request-justification")
      .fill("E2E auto-approve verification");
    await page.getByTestId("grant-request-submit").click();
    await expect(page.locator('[role="dialog"]')).toBeHidden();

    // Switch to "All" so the (already-resolved) request is visible, then
    // confirm it shows as approved, not pending.
    await page.getByRole("button", { name: "All" }).click();
    const requestRow = page.locator("tr", { hasText: name });
    await expect(requestRow.first()).toBeVisible();
    await expect(requestRow.first()).toContainText("approved");

    // Flip it back off: no confirmation dialog should be required this time.
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");
    const toggleAfter = rowByName(page, name).locator(
      '[data-testid^="grant-definition-auto-approve-"]'
    );
    await toggleAfter.click();
    await expect(page.locator('[role="alertdialog"]')).toHaveCount(0);
    await expect(toggleAfter).toHaveAttribute("data-state", "unchecked");
  });
});

test.describe("Grant definition priority", () => {
  test("priority is prefilled from the controls and pinned once edited", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    await openCreateDialog(page);

    const priority = page.getByTestId("grant-definition-priority");
    const hint = page.getByTestId("grant-definition-priority-auto-hint");

    // A fresh definition has no controls: top tier.
    await expect(priority).toHaveValue("100");
    await expect(hint).toHaveText("auto: 100");

    await page.locator("#def-block_copy").check();
    await expect(priority).toHaveValue("50");

    await page.locator("#def-read_only").check();
    await expect(priority).toHaveValue("10");

    // Editing the field pins it: further control changes leave it alone, and
    // the hint marks it as an override.
    await priority.fill("80");
    await page.locator("#def-read_only").uncheck();
    await expect(priority).toHaveValue("80");
    await expect(hint).toHaveText("auto: 50 (overridden)");

    // Reset re-links it.
    await page.getByTestId("grant-definition-priority-reset").click();
    await expect(priority).toHaveValue("50");
    await expect(hint).toHaveText("auto: 50");
  });
});

test.describe("Grant definition deactivated visibility toggle", () => {
  test("a deactivated definition disappears from the default list and reappears via the toggle", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const name = `E2E Deactivate ${Date.now()}`;

    await openCreateDialog(page);
    await fillDefinition(page, {
      name,
      description: "will be deactivated",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await submitDialog(page);

    const row = rowByName(page, name);
    await expect(row).toBeVisible();

    // The toggle defaults to off: only active definitions load.
    const toggle = page.getByTestId("show-deactivated-toggle");
    await expect(toggle).toBeVisible();
    await expect(toggle).toHaveAttribute("data-state", "unchecked");

    // Deactivate it.
    await row.locator('[data-testid^="deactivate-grant-definition-"]').click();
    await page.waitForSelector('[role="alertdialog"]');
    await page.getByRole("button", { name: "Deactivate" }).click();
    await expect(page.locator('[role="alertdialog"]')).toBeHidden();

    // Gone from the default (active-only) view.
    await expect(row).toHaveCount(0);

    // Flip the toggle: the deactivated definition reappears, badged as such.
    await toggle.click();
    await expect(toggle).toHaveAttribute("data-state", "checked");
    await expect(row).toBeVisible();
    await expect(row).toContainText("deactivated");

    // Flip it back off: it disappears again.
    await toggle.click();
    await expect(toggle).toHaveAttribute("data-state", "unchecked");
    await expect(row).toHaveCount(0);
  });
});

/**
 * The per-definition statement timeout is the one numeric field on this form
 * where an empty input and a `0` mean different things: empty inherits the
 * instance-wide default, `0` means "no limit" and *overrides* it. A form that
 * folded one into the other would silently change access policy — either
 * un-bounding a definition that was meant to inherit a limit, or bounding the
 * dump/ETL definition the `0` exists for.
 *
 * These tests drive the three states through the page and back.
 */
test.describe("Grant Definition statement timeout", () => {
  test("empty, zero and a positive value are three distinct saved states", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const stamp = Date.now();
    const inheritName = `E2E Inherit ${stamp}`;
    const noLimitName = `E2E No Limit ${stamp}`;
    const boundedName = `E2E Bounded ${stamp}`;

    // 1. Left empty: inherits. The placeholder says so rather than leaving the
    //    operator to guess what an empty field does.
    await openCreateDialog(page);
    await expect(
      page.getByTestId("grant-definition-statement-timeout")
    ).toHaveAttribute("placeholder", /Inherit/i);
    await fillDefinition(page, {
      name: inheritName,
      description: "inherits the instance-wide limit",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await submitDialog(page);

    await openEditDialog(page, inheritName);
    await expect(
      page.getByTestId("grant-definition-statement-timeout")
    ).toHaveValue("");
    await page.getByTestId("form-cancel").click();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);

    // 2. An explicit 0: no limit, overriding the global one. It must come back
    //    as "0" and not as an empty field.
    await openCreateDialog(page);
    await fillDefinition(page, {
      name: noLimitName,
      description: "no limit, on purpose",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await page.getByTestId("grant-definition-statement-timeout").fill("0");
    await submitDialog(page);

    await openEditDialog(page, noLimitName);
    await expect(
      page.getByTestId("grant-definition-statement-timeout")
    ).toHaveValue("0");
    await page.getByTestId("form-cancel").click();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);

    // 3. A positive value round-trips as itself.
    await openCreateDialog(page);
    await fillDefinition(page, {
      name: boundedName,
      description: "bounded at 30 seconds",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await page.getByTestId("grant-definition-statement-timeout").fill("30");
    await submitDialog(page);

    await openEditDialog(page, boundedName);
    await expect(
      page.getByTestId("grant-definition-statement-timeout")
    ).toHaveValue("30");

    // Clearing it in an edit restores inheritance — the path that needs the
    // clear flag on the wire, because a bare null cannot express it.
    await page.getByTestId("grant-definition-statement-timeout").fill("");
    await submitDialog(page);

    await openEditDialog(page, boundedName);
    await expect(
      page.getByTestId("grant-definition-statement-timeout")
    ).toHaveValue("");
    await page.getByTestId("form-cancel").click();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);
  });
});

/**
 * The byte soft limit follows the statement timeout's three states: empty
 * inherits DBB_SLACK_NOTIFY_BYTES_STEP, `0` turns the Slack notice off for
 * the definition, a positive value (GiB in the form) is the step.
 */
test.describe("Grant Definition byte soft limit", () => {
  test("empty, zero and a positive step are three distinct saved states", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const stamp = Date.now();
    const offName = `E2E Notice Off ${stamp}`;
    const stepName = `E2E Notice Step ${stamp}`;
    const field = () => page.getByTestId("grant-definition-notify-bytes-step");

    // An explicit 0 comes back as "0", not as an empty (inherit) field.
    await openCreateDialog(page);
    await expect(field()).toHaveValue("");
    await fillDefinition(page, {
      name: offName,
      description: "dump definition, no notice",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await field().fill("0");
    await submitDialog(page);

    await openEditDialog(page, offName);
    await expect(field()).toHaveValue("0");
    await page.getByTestId("form-cancel").click();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);

    // A positive step round-trips, and clearing it restores inheritance.
    await openCreateDialog(page);
    await fillDefinition(page, {
      name: stepName,
      description: "notice every 2 GiB",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["read_only"],
    });
    await field().fill("2");
    await submitDialog(page);

    await openEditDialog(page, stepName);
    await expect(field()).toHaveValue("2");
    await field().fill("");
    await submitDialog(page);

    await openEditDialog(page, stepName);
    await expect(field()).toHaveValue("");
    await page.getByTestId("form-cancel").click();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);
  });
});

test.describe("Grant Definition routes", () => {
  test("edit page opens by URL, survives reload and back returns to the list", async ({
    authenticatedPage: page,
  }) => {
    const name = `route-def-${Date.now()}`;
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");
    await openCreateDialog(page);
    await page.getByTestId("grant-definition-name").fill(name);
    await page.getByTestId("grant-definition-duration-value").fill("2");
    await submitDialog(page);
    await expect(page).toHaveURL(/\/grant-definitions\/?$/);

    await rowByName(page, name)
      .locator('[data-testid^="edit-grant-definition-"]')
      .click();
    await expect(page.getByTestId("edit-definition-page")).toBeVisible();
    const url = page.url();
    expect(url).toMatch(/\/grant-definitions\/[^/]+$/);

    await page.reload();
    await expect(page.getByTestId("grant-definition-name")).toHaveValue(name);

    await page.getByTestId("grant-definition-name").fill("never-saved");
    await page.goBack();
    await expect(page).toHaveURL(/\/grant-definitions\/?$/);
    await expect(rowByName(page, name)).toBeVisible();
    await expect(page.getByText("never-saved")).toHaveCount(0);
  });

  test("saving lands on the list with the new version; the old uid no longer resolves", async ({
    authenticatedPage: page,
  }) => {
    const name = `versioned-def-${Date.now()}`;
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");
    await openCreateDialog(page);
    await page.getByTestId("grant-definition-name").fill(name);
    await page.getByTestId("grant-definition-duration-value").fill("2");
    await submitDialog(page);

    await rowByName(page, name)
      .locator('[data-testid^="edit-grant-definition-"]')
      .click();
    await expect(page.getByTestId("edit-definition-page")).toBeVisible();
    const oldUrl = page.url();
    await page.getByTestId("grant-definition-description").fill("v2");
    await submitDialog(page);

    // Lands on the list, which now shows the successor version.
    await expect(page).toHaveURL(/\/grant-definitions\/?$/);
    await expect(rowByName(page, name)).toContainText("v2");

    // The superseded uid is archived: not-found, never an editable form.
    await page.goto(oldUrl);
    await expect(page.getByTestId("entity-not-found")).toBeVisible();
    await expect(page.getByTestId("grant-definition-name")).toHaveCount(0);
  });

  test("an unknown uid shows the not-found state", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(`${DEFS_URL}/00000000-0000-0000-0000-000000000000`);
    await expect(page.getByTestId("entity-not-found")).toBeVisible();
  });

  test("a viewer is refused on the edit routes", async ({ page }) => {
    await loginAs(page, "viewer", "viewer");
    await page.goto(`${DEFS_URL}/00000000-0000-0000-0000-000000000000`);
    await expect(page.getByText("Access Denied")).toBeVisible();
  });
});

test.describe("Grant Definition start-anchored approval patterns", () => {
  // 2026-12-14 security scan M1: a pattern anchored with `^` only sees the
  // first statement of a T-SQL batch, a PL/SQL block or a CTE. The form warns
  // (never blocks), on a new definition, after "Test patterns", and on a saved
  // definition as soon as its page opens.
  test("an anchored pattern is warned about, saved, and flagged when reopened", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    const name = `E2E Anchored ${Date.now()}`;
    const anchored = "(?i)^\\s*DELETE\\s+FROM";
    const bounded = "(?i)\\bDELETE\\s+FROM\\b";

    await openCreateDialog(page);
    await fillDefinition(page, {
      name,
      description: "anchored approval pattern",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: [],
    });

    const patterns = page.getByTestId("grant-definition-approval-patterns");
    const warnings = page.getByTestId("grant-definition-pattern-warnings");

    await patterns.fill(bounded);
    await expect(warnings).toHaveCount(0);

    await patterns.fill(`${anchored}\n${bounded}`);
    await expect(warnings).toBeVisible();
    await expect(warnings.locator("li")).toHaveCount(1);
    await expect(
      page.getByTestId("grant-definition-pattern-warning-0")
    ).toContainText(anchored);

    // The API's own warning replaces the client-side one after a test run.
    await page
      .getByTestId("grant-definition-sample-queries")
      .fill("SELECT 1; DELETE FROM users");
    await page.getByTestId("grant-definition-test-patterns").click();
    await expect(page.getByTestId("grant-definition-test-results")).toBeVisible();
    await expect(warnings.locator("li")).toHaveCount(1);
    await expect(
      page.getByTestId("grant-definition-pattern-warning-0")
    ).toContainText("only sees the first statement");
    await expect(page.getByTestId("grant-definition-pattern-errors")).toHaveCount(
      0
    );

    // A warning never blocks the save.
    await submitDialog(page);

    await openEditDialog(page, name);
    await expect(warnings).toBeVisible();
    await expect(
      page.getByTestId("grant-definition-pattern-warning-0")
    ).toContainText(anchored);

    await patterns.fill(bounded);
    await expect(warnings).toHaveCount(0);
  });
});

test.describe("Grant Definition block_opaque_dynamic_sql control", () => {
  test("is off by default, explains itself and round-trips", async ({
    authenticatedPage: page,
  }) => {
    await page.goto(DEFS_URL);
    await page.waitForLoadState("networkidle");

    await openCreateDialog(page);
    const box = page.getByTestId(
      "grant-definition-control-block_opaque_dynamic_sql"
    );
    await expect(box).not.toBeChecked();
    await expect(
      page.getByTestId("grant-definition-control-block_opaque_dynamic_sql-help")
    ).toContainText("built at run time");

    const name = `E2E Opaque ${Date.now()}`;
    await fillDefinition(page, {
      name,
      description: "opaque dynamic SQL refused",
      durationValue: "1",
      durationUnitLabel: "Hours",
      controls: ["block_opaque_dynamic_sql"],
    });
    await submitDialog(page);

    await openEditDialog(page, name);
    await expect(
      page.getByTestId("grant-definition-control-block_opaque_dynamic_sql")
    ).toBeChecked();
    await expect(page.locator("#def-read_only")).not.toBeChecked();
    await expect(page.locator("#def-block_ddl")).not.toBeChecked();
  });
});
