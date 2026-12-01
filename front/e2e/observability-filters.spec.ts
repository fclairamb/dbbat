import { test, expect } from "./fixtures";

/**
 * The observability filter bar.
 *
 * Two properties matter more than any individual control, and both are here:
 *
 *  1. **Filters round-trip through the URL.** Picking one puts it in the search
 *     params, and loading that URL restores the picked state — which is what
 *     makes a filtered view shareable and the back button meaningful.
 *  2. **Changing a filter clears the pagination cursor.** `before` is produced
 *     by one result set; carried into another it silently hides the head of the
 *     list, which is the failure nobody notices.
 */
test.describe("Observability filters", () => {
  test("connections: picking a user round-trips through the URL", async ({
    authenticatedPage: page,
  }) => {
    await page.goto("connections");
    await page.waitForLoadState("networkidle");

    await expect(page.getByTestId("observability-filters")).toBeVisible();

    // Open the User select and pick the first real option (the first entry is
    // the "Any user" reset).
    await page.getByTestId("filter-user").click();
    const options = page.locator('[role="option"]');
    await expect(options.first()).toBeVisible();

    const optionCount = await options.count();
    if (optionCount < 2) {
      test.skip(true, "No users available to filter by in this environment");
      return;
    }

    const picked = options.nth(1);
    const pickedLabel = (await picked.textContent())?.trim() ?? "";
    await picked.click();

    // The choice is now in the URL...
    await expect(page).toHaveURL(/[?&]user_id=/);

    // ...and reloading that URL restores it, rather than resetting the bar.
    await page.reload();
    await page.waitForLoadState("networkidle");
    await expect(page.getByTestId("filter-user")).toContainText(pickedLabel);
  });

  test("connections: changing a filter clears the pagination cursor", async ({
    authenticatedPage: page,
  }) => {
    // Start from a URL that already carries a cursor, as the "Older" button
    // produces. The cursor value need not name a real row — what is under test
    // is that it does not survive a filter change.
    await page.goto(
      "connections?size=50&before=ffffffff-ffff-7fff-bfff-ffffffffffff",
    );
    await page.waitForLoadState("networkidle");
    await expect(page).toHaveURL(/[?&]before=/);

    await page.getByTestId("filter-user").click();
    const options = page.locator('[role="option"]');
    await expect(options.first()).toBeVisible();

    if ((await options.count()) < 2) {
      test.skip(true, "No users available to filter by in this environment");
      return;
    }

    await options.nth(1).click();

    await expect(page).toHaveURL(/[?&]user_id=/);
    await expect(page).not.toHaveURL(/[?&]before=/);
  });

  test("connections: the active toggle is a server-side filter and clears the cursor", async ({
    authenticatedPage: page,
  }) => {
    // Same starting point as the test above: a URL that already carries a
    // cursor. The toggle used to keep it, which is the subtler half of the bug
    // — a cursor from the unfiltered list means nothing against the filtered
    // one.
    await page.goto(
      "connections?size=50&before=ffffffff-ffff-7fff-bfff-ffffffffffff",
    );
    await page.waitForLoadState("networkidle");
    await expect(page).toHaveURL(/[?&]before=/);

    const toggle = page.getByTestId("filter-active");
    await expect(toggle).toBeVisible();

    // The request the click produces must carry the filter: this is what
    // separates a server-side filter from narrowing the fetched page.
    const filtered = page.waitForRequest(
      (request) =>
        request.url().includes("/connections") &&
        request.url().includes("active=true"),
    );

    await toggle.click();
    await filtered;

    await expect(page).toHaveURL(/[?&]active=true/);
    await expect(page).not.toHaveURL(/[?&]before=/);
  });

  test("queries: the provenance and approval filters round-trip", async ({
    authenticatedPage: page,
  }) => {
    await page.goto("queries");
    await page.waitForLoadState("networkidle");

    await expect(page.getByTestId("observability-filters")).toBeVisible();

    // Grant provenance is a checkbox list: it says which *access* the session
    // ran under.
    await page.getByTestId("filter-grant-provenance-option-approved").click();
    await expect(page).toHaveURL(/[?&]grant_provenance=approved/);

    // Approval status is a different axis: which individual *statements* a
    // human released. Both must coexist in the URL.
    await page.getByTestId("filter-approval-status").click();
    await page.locator('[role="option"]', { hasText: "Pending" }).click();
    await expect(page).toHaveURL(/[?&]approval_status=pending/);
    await expect(page).toHaveURL(/[?&]grant_provenance=approved/);

    // Reload: both survive.
    await page.reload();
    await page.waitForLoadState("networkidle");
    await expect(
      page.getByTestId("filter-grant-provenance-option-approved"),
    ).toBeChecked();
    await expect(page.getByTestId("filter-approval-status")).toContainText(
      "Pending",
    );

    // Clearing everything empties the search params again.
    await page.getByTestId("filter-clear-all").click();
    await expect(page).not.toHaveURL(/[?&]grant_provenance=/);
    await expect(page).not.toHaveURL(/[?&]approval_status=/);
  });

  test("queries: the time range is a server-side filter and round-trips", async ({
    authenticatedPage: page,
  }) => {
    // Start with a cursor: a time-range change must drop it like any filter.
    await page.goto(
      "queries?size=50&before=ffffffff-ffff-7fff-bfff-ffffffffffff",
    );
    await page.waitForLoadState("networkidle");

    const from = page.getByTestId("filter-start-time");
    const to = page.getByTestId("filter-end-time");
    await expect(from).toBeVisible();
    await expect(to).toBeVisible();

    // The request must carry the bound: the API filters, not the page.
    const withStart = page.waitForRequest(
      (request) =>
        request.url().includes("/queries") &&
        request.url().includes("start_time="),
    );
    await from.fill("2026-01-02T03:04");
    await withStart;
    await expect(page).toHaveURL(/[?&]start_time=/);
    await expect(page).not.toHaveURL(/[?&]before=/);

    const withEnd = page.waitForRequest(
      (request) =>
        request.url().includes("/queries") &&
        request.url().includes("end_time="),
    );
    await to.fill("2026-01-02T05:06");
    await withEnd;
    await expect(page).toHaveURL(/[?&]end_time=/);

    // The end bound covers its whole minute (the API bound is inclusive).
    const endTime = new URL(page.url()).searchParams.get("end_time");
    expect(endTime).toMatch(/:59\.999Z$/);

    // Reload: the local values come back as typed.
    await page.reload();
    await page.waitForLoadState("networkidle");
    await expect(from).toHaveValue("2026-01-02T03:04");
    await expect(to).toHaveValue("2026-01-02T05:06");

    await page.getByTestId("filter-clear-all").click();
    await expect(page).not.toHaveURL(/[?&]start_time=/);
    await expect(page).not.toHaveURL(/[?&]end_time=/);
  });

  test("queries: a relative window stays relative and resolves on fetch", async ({
    authenticatedPage: page,
  }) => {
    await page.goto("queries");
    await page.waitForLoadState("networkidle");

    // A preset: the URL keeps "1h", the request carries a resolved start_time.
    const presetRequest = page.waitForRequest(
      (request) =>
        request.url().includes("/queries") &&
        request.url().includes("start_time="),
    );
    const before = Date.now();
    await page.getByTestId("filter-since-1h").click();
    const request = await presetRequest;
    await expect(page).toHaveURL(/[?&]since=1h/);
    await expect(page).not.toHaveURL(/[?&]start_time=/);
    const sent = new URL(request.url()).searchParams.get("start_time");
    expect(sent).not.toBeNull();
    const sentMs = new Date(sent as string).getTime();
    expect(sentMs).toBeGreaterThan(before - 3_600_000 - 60_000);
    expect(sentMs).toBeLessThan(Date.now() - 3_600_000 + 60_000);
    // The request never carries the relative form itself.
    expect(request.url()).not.toContain("since=");

    // Free text, normalized.
    const since = page.getByTestId("filter-since");
    await since.fill(" 2D ");
    await since.press("Enter");
    await expect(page).toHaveURL(/[?&]since=2d/);

    // Garbage is refused, the committed value stays.
    await since.fill("yesterday");
    await since.press("Enter");
    await expect(page.getByTestId("filter-since-error")).toBeVisible();
    await expect(page).toHaveURL(/[?&]since=2d/);

    // An absolute From replaces the relative window.
    await page.getByTestId("filter-start-time").fill("2026-01-02T03:04");
    await expect(page).toHaveURL(/[?&]start_time=/);
    await expect(page).not.toHaveURL(/[?&]since=/);

    // And a preset replaces the absolute From.
    await page.getByTestId("filter-since-1w").click();
    await expect(page).toHaveURL(/[?&]since=1w/);
    await expect(page).not.toHaveURL(/[?&]start_time=/);
    await expect(page.getByTestId("filter-start-time")).toHaveValue("");

    await page.getByTestId("filter-clear-all").click();
    await expect(page).not.toHaveURL(/[?&]since=/);
  });

  test("queries: the statement search is a server-side filter and round-trips", async ({
    authenticatedPage: page,
  }) => {
    // Start with a cursor: a search change must drop it like any filter.
    await page.goto(
      "queries?size=50&before=ffffffff-ffff-7fff-bfff-ffffffffffff",
    );
    await page.waitForLoadState("networkidle");

    const search = page.getByTestId("queries-search-input");
    await expect(search).toBeVisible();

    // Text no statement contains: the API filters, so the list empties.
    const needle = `no_such_statement_${Date.now()}`;
    const searched = page.waitForResponse(
      (response) =>
        response.url().includes("/queries") &&
        new URL(response.url()).searchParams.get("q") === needle,
    );
    await search.fill(`  ${needle}  `);
    const response = await searched;
    expect(response.status()).toBe(200);
    expect((await response.json()).queries).toEqual([]);

    await expect(page).toHaveURL(new RegExp(`[?&]q=${needle}`));
    await expect(page).not.toHaveURL(/[?&]before=/);
    await expect(page.locator("tbody tr td a")).toHaveCount(0);
    await expect(page.getByText("No queries recorded")).toBeVisible();

    // Reload: the box comes back with the committed text.
    await page.reload();
    await page.waitForLoadState("networkidle");
    await expect(search).toHaveValue(needle);

    // Clearing the box drops the parameter.
    await search.fill("");
    await expect(page).not.toHaveURL(/[?&]q=/);

    // And so does "Clear filters", which empties the box too.
    await search.fill("select");
    await expect(page).toHaveURL(/[?&]q=select/);
    await page.getByTestId("filter-clear-all").click();
    await expect(page).not.toHaveURL(/[?&]q=/);
    await expect(search).toHaveValue("");
  });

  test("users list shows last login and last SQL connection", async ({
    authenticatedPage: page,
  }) => {
    await page.goto("users");
    await page.waitForLoadState("networkidle");

    const headerRow = page.locator("thead tr");
    await expect(
      headerRow.getByText("Last login", { exact: true }),
    ).toBeVisible();
    await expect(
      headerRow.getByText("Last SQL connection", { exact: true }),
    ).toBeVisible();

    // The admin driving this test just signed in, so their Last login cell can
    // never read "Never".
    await expect(page.getByTestId("last-login-admin")).not.toHaveText("Never");
  });
});
