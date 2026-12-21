import { test, expect } from "./fixtures";

/**
 * A statement whose stored text was cut at 8 KB carries
 * `sql_text_truncated: true`; the pages say so, and say nothing for a statement
 * shown whole. The API is mocked: what is under test is the page.
 */
const CUT_UID = "0193a000-0000-7000-8000-00000000e501";
const WHOLE_UID = "0193a000-0000-7000-8000-00000000e502";
const CONNECTION_UID = "0193a000-0000-7000-8000-00000000c502";

const base = {
  connection_id: CONNECTION_UID,
  executed_at: new Date(Date.now() - 60_000).toISOString(),
  duration_ms: 1.5,
  rows_affected: 1,
  error: null,
  chained: true,
};

const cut = {
  ...base,
  uid: CUT_UID,
  sql_text: "db.runCommand({delete ...",
  sql_text_truncated: true,
};
const whole = { ...base, uid: WHOLE_UID, sql_text: "SELECT 1" };

test.describe("Truncated statement notice", () => {
  test("the list notices a cut statement, and only that one", async ({
    authenticatedPage: page,
  }) => {
    await page.route("**/api/v1/queries?**", (route) =>
      route.fulfill({ json: { queries: [whole, cut] } }),
    );

    await page.goto("queries");
    await page.waitForLoadState("domcontentloaded");

    const notice = page.getByTestId(`query-sql-truncated-${CUT_UID}`);
    await expect(notice).toBeVisible();
    await expect(notice).toContainText("truncated to 8 KB");
    await expect(
      page.locator('[data-testid^="query-sql-truncated-"]'),
    ).toHaveCount(1);
  });

  test("the query page shows the notice for a cut statement", async ({
    authenticatedPage: page,
  }) => {
    await page.route(`**/api/v1/queries/${CUT_UID}`, (route) =>
      route.fulfill({ json: cut }),
    );
    await page.route(`**/api/v1/queries/${CUT_UID}/rows**`, (route) =>
      route.fulfill({ json: { rows: [], total: 0, has_more: false } }),
    );

    await page.goto(`queries/${CUT_UID}`);
    await expect(page.getByTestId("query-detail-sql-truncated")).toContainText(
      "full text was matched but is not shown",
    );
  });

  test("the query page shows no notice for a whole statement", async ({
    authenticatedPage: page,
  }) => {
    await page.route(`**/api/v1/queries/${WHOLE_UID}`, (route) =>
      route.fulfill({ json: whole }),
    );
    await page.route(`**/api/v1/queries/${WHOLE_UID}/rows**`, (route) =>
      route.fulfill({ json: { rows: [], total: 0, has_more: false } }),
    );

    await page.goto(`queries/${WHOLE_UID}`);
    await expect(page.getByText("SELECT 1").first()).toBeVisible();
    await expect(page.getByTestId("query-detail-sql-truncated")).toHaveCount(0);
  });
});
