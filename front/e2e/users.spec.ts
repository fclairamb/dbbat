import { test, expect, loginAs } from "./fixtures";

test.describe("Users Management", () => {
  test("should display users list page", async ({ authenticatedPage }) => {
    await authenticatedPage.goto("users");

    // Wait for page to load
    await authenticatedPage.waitForLoadState("networkidle");

    // Take screenshot of users page
    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-list.png",
      fullPage: true,
    });

    // Verify we're on the users page
    await expect(authenticatedPage).toHaveURL(/\/users/);

    // Check for common elements (table, buttons, etc.)
    const pageContent = await authenticatedPage.textContent("body");
    expect(pageContent).toBeTruthy();
  });

  test("should show create user button or form", async ({
    authenticatedPage,
  }) => {
    await authenticatedPage.goto("users");
    await authenticatedPage.waitForLoadState("networkidle");

    // Look for create/add button (could be various text)
    const createButton = authenticatedPage.getByRole("button", {
      name: /create|add|new/i,
    });

    if (await createButton.isVisible()) {
      await createButton.click();

      // Take screenshot of create user dialog/form
      await authenticatedPage.screenshot({
        path: "test-results/screenshots/users-create-dialog.png",
      });

      // Look for form fields
      const formContent = await authenticatedPage.textContent("body");
      expect(formContent?.toLowerCase()).toMatch(/username|password|name/);
    }
  });

  test("should navigate to users page", async ({ authenticatedPage }) => {
    await authenticatedPage.goto("users");
    await authenticatedPage.waitForLoadState("load");

    // Take screenshot
    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-navigation.png",
      fullPage: true,
    });

    // Verify we're on the users page
    await expect(authenticatedPage).toHaveURL(/\/users/);
  });

  test("should prevent demoting the last admin", async ({
    authenticatedPage,
  }) => {
    await authenticatedPage.goto("users");
    await authenticatedPage.waitForLoadState("networkidle");

    // In test mode "admin" is the only admin user: its Administrator
    // checkbox must be locked in the edit dialog.
    await authenticatedPage.getByTestId("edit-user-admin").click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeVisible();
    await expect(
      authenticatedPage.getByTestId("edit-user-username")
    ).toHaveValue("admin");
    await expect(
      authenticatedPage.getByTestId("edit-user-role-admin")
    ).toBeDisabled();

    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-edit-last-admin-locked.png",
    });

    // Close the dialog without changes
    await authenticatedPage.getByTestId("form-cancel").click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeHidden();
  });

  test("should promote and demote a user's admin role", async ({
    authenticatedPage,
  }) => {
    await authenticatedPage.goto("users");
    await authenticatedPage.waitForLoadState("networkidle");

    // Scope assertions to the row of the "connector" test user
    const connectorRow = authenticatedPage.getByRole("row").filter({
      has: authenticatedPage.getByTestId("edit-user-connector"),
    });
    await expect(connectorRow).toBeVisible();
    await expect(
      connectorRow.getByText("admin", { exact: true })
    ).toHaveCount(0);

    // Promote: open the edit dialog and check the Administrator role
    await authenticatedPage.getByTestId("edit-user-connector").click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeVisible();
    await expect(
      authenticatedPage.getByTestId("edit-user-username")
    ).toHaveValue("connector");

    const adminCheckbox = authenticatedPage.getByTestId(
      "edit-user-role-admin"
    );
    await expect(adminCheckbox).toHaveAttribute("aria-checked", "false");
    await adminCheckbox.click();
    await expect(adminCheckbox).toHaveAttribute("aria-checked", "true");

    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-edit-promote-dialog.png",
    });

    await authenticatedPage.getByTestId("edit-user-submit").click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeHidden();

    // Verify the admin badge now shows in the connector row
    await expect(
      connectorRow.getByText("admin", { exact: true })
    ).toBeVisible();

    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-promoted.png",
      fullPage: true,
    });

    // Demote: uncheck the Administrator role again
    await authenticatedPage.getByTestId("edit-user-connector").click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeVisible();
    await expect(adminCheckbox).toHaveAttribute("aria-checked", "true");
    await adminCheckbox.click();
    await expect(adminCheckbox).toHaveAttribute("aria-checked", "false");
    await authenticatedPage.getByTestId("edit-user-submit").click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeHidden();

    // Verify the admin badge is gone from the connector row
    await expect(
      connectorRow.getByText("admin", { exact: true })
    ).toHaveCount(0);

    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-demoted.png",
      fullPage: true,
    });
  });

  // The E2E server runs with DBB_OIDC_ROLE_MAPPING="viewer=analysts", so
  // `viewer` is owned by the directory and re-applied at every login. The page
  // has to say so — otherwise an admin edits it, sees a success toast, and the
  // next SSO login quietly reverts them.
  test("should mark SSO-managed roles and warn before editing one", async ({
    authenticatedPage,
  }) => {
    await authenticatedPage.goto("users");
    await authenticatedPage.waitForLoadState("networkidle");

    const viewerRow = authenticatedPage.getByRole("row").filter({
      has: authenticatedPage.getByTestId("edit-user-viewer"),
    });

    // The list badges the managed role, and carries the "last synced from SSO"
    // column (test mode seeds one sync against the viewer).
    await expect(viewerRow.getByTestId("managed-role-viewer")).toBeVisible();
    await expect(authenticatedPage.getByTestId("last-sync-viewer")).toBeVisible();

    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-sso-managed-roles.png",
      fullPage: true,
    });

    // The edit form says the same, and answers "why did this change?" with the
    // last sync, groups included.
    await authenticatedPage.getByTestId("edit-user-viewer").click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeVisible();
    await expect(
      authenticatedPage.getByTestId("managed-role-badge-viewer")
    ).toBeVisible();
    const lastSync = authenticatedPage.getByTestId("last-role-sync");
    await expect(lastSync).toBeVisible();
    await expect(lastSync).toContainText("analysts");

    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-edit-sso-managed.png",
    });

    await authenticatedPage.getByTestId("form-cancel").click();
    await expect(authenticatedPage.getByTestId("edit-user-page")).toBeHidden();

    // Touching a managed role must be confirmed. Cancelling leaves the edit
    // page open with the change still pending, not saved.
    await authenticatedPage.getByTestId("edit-user-connector").click();
    const viewerCheckbox = authenticatedPage.getByTestId(
      "edit-user-role-viewer"
    );
    await expect(viewerCheckbox).toHaveAttribute("aria-checked", "false");
    await viewerCheckbox.click();
    await authenticatedPage.getByTestId("edit-user-submit").click();

    const warning = authenticatedPage.getByTestId(
      "edit-user-managed-roles-dialog"
    );
    await expect(warning).toBeVisible();
    await expect(warning).toContainText("viewer");

    await authenticatedPage.screenshot({
      path: "test-results/screenshots/users-managed-role-warning.png",
    });

    await authenticatedPage.getByTestId("edit-user-managed-roles-cancel").click();
    await expect(warning).toBeHidden();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeVisible();

    // Confirming saves it: the role is editable, just not durable.
    await authenticatedPage.getByTestId("edit-user-submit").click();
    await authenticatedPage
      .getByTestId("edit-user-managed-roles-confirm")
      .click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeHidden();

    const connectorRow = authenticatedPage.getByRole("row").filter({
      has: authenticatedPage.getByTestId("edit-user-connector"),
    });
    await expect(
      connectorRow.getByText("viewer", { exact: true })
    ).toBeVisible();

    // Put the connector user back the way the other tests expect it.
    await authenticatedPage.getByTestId("edit-user-connector").click();
    await viewerCheckbox.click();
    await authenticatedPage.getByTestId("edit-user-submit").click();
    await authenticatedPage
      .getByTestId("edit-user-managed-roles-confirm")
      .click();
    await expect(
      authenticatedPage.getByTestId("edit-user-page")
    ).toBeHidden();
    await expect(
      connectorRow.getByText("viewer", { exact: true })
    ).toHaveCount(0);
  });

  // The column is fed by GET /users/role-syncs, which answers per user rather
  // than from a window over the audit log. That is what makes "Never" truthful:
  // a user missing from the response has genuinely never been synced, instead
  // of merely having dropped off the end of a bounded audit fetch.
  test("should read the last SSO sync from the per-user endpoint", async ({
    authenticatedPage,
  }) => {
    const syncsResponse = authenticatedPage.waitForResponse(
      (response) =>
        response.url().includes("/api/v1/users/role-syncs") &&
        response.request().method() === "GET"
    );

    await authenticatedPage.goto("users");
    await authenticatedPage.waitForLoadState("networkidle");

    const response = await syncsResponse;
    expect(response.status()).toBe(200);

    const body = (await response.json()) as {
      role_syncs: {
        user_id: string;
        username: string;
        event_type: string;
        created_at: string;
        details?: { groups?: string[] };
      }[];
    };

    // Test mode seeds exactly one sync, against the viewer — one row per user.
    const viewerSync = body.role_syncs.find((s) => s.username === "viewer");
    expect(viewerSync).toBeDefined();
    expect(viewerSync?.event_type).toBe("user.roles_synced");
    // The groups ride along, so the edit form can answer "why did this change?".
    expect(viewerSync?.details?.groups).toContain("analysts");
    expect(
      body.role_syncs.filter((s) => s.user_id === viewerSync?.user_id)
    ).toHaveLength(1);

    // Users the directory never touched are absent from the response, and the
    // list says so rather than showing a stale-window artefact.
    expect(body.role_syncs.some((s) => s.username === "admin")).toBe(false);
    await expect(authenticatedPage.getByTestId("last-sync-viewer")).toBeVisible();
    await expect(authenticatedPage.getByTestId("last-sync-admin")).toHaveCount(0);

    const adminRow = authenticatedPage.getByRole("row").filter({
      has: authenticatedPage.getByTestId("edit-user-admin"),
    });
    await expect(adminRow.getByText("Never", { exact: true })).toBeVisible();
  });

  test("edit page opens by URL, survives reload and back returns to the list", async ({
    authenticatedPage: page,
  }) => {
    await page.goto("users");
    await page.waitForLoadState("networkidle");
    await page.getByTestId("edit-user-connector").click();
    await expect(page.getByTestId("edit-user-page")).toBeVisible();
    const url = page.url();
    expect(url).toMatch(/\/users\/[^/]+$/);

    await page.reload();
    await expect(page.getByTestId("edit-user-username")).toHaveValue(
      "connector"
    );

    await page.goto(url);
    await expect(page.getByTestId("edit-user-username")).toHaveValue(
      "connector"
    );

    // An unsaved change is dropped when going back.
    await page.getByTestId("edit-user-role-viewer").click();
    await page.goBack();
    await page.goto("users");
    await page.getByTestId("edit-user-connector").click();
    await expect(page.getByTestId("edit-user-role-viewer")).toHaveAttribute(
      "aria-checked",
      "false"
    );
  });

  test("an unknown uid shows the not-found state", async ({
    authenticatedPage: page,
  }) => {
    await page.goto("users/00000000-0000-0000-0000-000000000000");
    await expect(page.getByTestId("entity-not-found")).toBeVisible();
    await expect(page.getByTestId("edit-user-username")).toHaveCount(0);
  });

  test("a failed users fetch shows a retryable error, not not-found", async ({
    authenticatedPage: page,
  }) => {
    let failing = true;
    await page.route(/\/api\/v1\/users(\?.*)?$/, (route) =>
      failing
        ? route.fulfill({
            status: 500,
            contentType: "application/json",
            body: JSON.stringify({ error: "internal", message: "boom" }),
          })
        : route.continue()
    );
    await page.goto("users/00000000-0000-0000-0000-000000000000");
    await expect(page.getByTestId("load-error")).toBeVisible();
    await expect(page.getByTestId("entity-not-found")).toHaveCount(0);

    failing = false;
    await page.getByTestId("load-error-retry").click();
    await expect(page.getByTestId("entity-not-found")).toBeVisible();
  });

  test("a failed query detail fetch is an error, a 404 is not found", async ({
    authenticatedPage: page,
  }) => {
    const uid = "00000000-0000-0000-0000-000000000000";
    let status = 500;
    await page.route(`**/api/v1/queries/${uid}`, (route) =>
      route.fulfill({
        status,
        contentType: "application/json",
        body: JSON.stringify({ error: "x", message: "failed" }),
      })
    );
    await page.goto(`queries/${uid}`);
    await expect(page.getByTestId("load-error")).toBeVisible();
    await expect(page.getByTestId("entity-not-found")).toHaveCount(0);

    status = 404;
    await page.getByTestId("load-error-retry").click();
    await expect(page.getByTestId("entity-not-found")).toBeVisible();
  });

  test("a viewer is refused on the user edit routes", async ({ page }) => {
    await loginAs(page, "viewer", "viewer");
    await page.goto("users/00000000-0000-0000-0000-000000000000");
    await expect(page.getByText("Access Denied")).toBeVisible();
  });
});
