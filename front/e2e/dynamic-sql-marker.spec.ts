import { test, expect } from "./fixtures";

/**
 * The dynamic-SQL marker: a statement whose dynamic SQL dbbat could not read
 * (`EXEC(@v)`, `EXECUTE IMMEDIATE v`, `PREPARE s FROM @v`) carries
 * `dynamic_sql: "opaque"`. The test-mode sample data holds no such statement,
 * so the API is mocked: what is under test is the page, not the proxy.
 */
const MARKED_UID = "0193a000-0000-7000-8000-00000000d501";
const PLAIN_UID = "0193a000-0000-7000-8000-00000000d502";
const CONNECTION_UID = "0193a000-0000-7000-8000-00000000c501";

const marked = {
  uid: MARKED_UID,
  connection_id: CONNECTION_UID,
  sql_text: "DECLARE @v nvarchar(max) = N'SELECT 1'; EXEC(@v)",
  executed_at: new Date(Date.now() - 60_000).toISOString(),
  duration_ms: 1.5,
  rows_affected: 1,
  error: null,
  chained: true,
  dynamic_sql: "opaque",
};

const plain = {
  uid: PLAIN_UID,
  connection_id: CONNECTION_UID,
  sql_text: "SELECT 1",
  executed_at: new Date(Date.now() - 30_000).toISOString(),
  duration_ms: 0.5,
  rows_affected: 1,
  error: null,
  chained: true,
};

test.describe("Dynamic SQL marker", () => {
  test("the list badges a marked row, and only that one", async ({
    authenticatedPage: page,
  }) => {
    await page.route("**/api/v1/queries?**", (route) =>
      route.fulfill({ json: { queries: [plain, marked] } }),
    );

    await page.goto("queries");
    await page.waitForLoadState("domcontentloaded");

    const badge = page.getByTestId(`query-dynamic-sql-badge-${MARKED_UID}`);
    await expect(badge).toBeVisible();
    await expect(badge).toHaveText("Dynamic SQL");
    await expect(badge).toHaveAttribute("title", /could not read/);

    await expect(page.locator('[data-testid^="query-dynamic-sql-badge-"]')).toHaveCount(1);
  });

  test("the filter sets the request parameter and round-trips", async ({
    authenticatedPage: page,
  }) => {
    await page.goto("queries?size=50&before=ffffffff-ffff-7fff-bfff-ffffffffffff");
    await page.waitForLoadState("networkidle");

    const filtered = page.waitForRequest(
      (request) =>
        request.url().includes("/queries?") &&
        request.url().includes("dynamic_sql=opaque"),
    );

    await page.getByTestId("filter-dynamic-sql").click();
    await page.locator('[role="option"]', { hasText: "Unreadable by dbbat" }).click();

    await filtered;
    await expect(page).toHaveURL(/[?&]dynamic_sql=opaque/);
    // Like every filter, it drops the cursor.
    await expect(page).not.toHaveURL(/[?&]before=/);

    await page.reload();
    await page.waitForLoadState("networkidle");
    await expect(page.getByTestId("filter-dynamic-sql")).toContainText("Unreadable by dbbat");

    await page.getByTestId("filter-clear-all").click();
    await expect(page).not.toHaveURL(/[?&]dynamic_sql=/);
  });

  test("the query page explains the marker", async ({ authenticatedPage: page }) => {
    await page.route(`**/api/v1/queries/${MARKED_UID}`, (route) =>
      route.fulfill({ json: marked }),
    );
    await page.route(`**/api/v1/queries/${MARKED_UID}/rows**`, (route) =>
      route.fulfill({ json: { rows: [], total: 0, has_more: false } }),
    );

    await page.goto(`queries/${MARKED_UID}`);
    await page.waitForLoadState("domcontentloaded");

    const section = page.getByTestId("query-detail-dynamic-sql");
    await expect(section).toBeVisible();
    await expect(page.getByTestId("query-detail-dynamic-sql-badge")).toHaveText("Dynamic SQL");
    await expect(section).toContainText("block_opaque_dynamic_sql");
  });
});
