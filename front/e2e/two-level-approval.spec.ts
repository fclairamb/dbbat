import { type APIRequestContext, type Page } from "@playwright/test";
import { test, expect, loginAs } from "./fixtures";

/**
 * Two-level access approval: when a server and one of its server groups both
 * name access approvers, a grant request needs one approval from each. The
 * grant-requests page shows one line per level in its Approvals column; an
 * approver whose own level is recorded sees "Waiting for <group>" instead of
 * Approve.
 */

const API_BASE = "http://localhost:8080/api/v1";

async function token(request: APIRequestContext, username: string, password: string) {
  const login = await request.post(`${API_BASE}/auth/login`, {
    data: { username, password },
  });
  expect(login.status()).toBe(200);
  return (await login.json()).token as string;
}

type Seeded = {
  definitionName: string;
  serverUid: string;
  serverName: string;
  appGroupName: string;
  opsGroupName: string;
  requestUid: string;
  users: { app: string; ops: string; requester: string };
};

const PASSWORD = "two-level-e2e-pass";

async function seed(request: APIRequestContext): Promise<Seeded> {
  const stamp = Date.now();
  const headers = { Authorization: `Bearer ${await token(request, "admin", "admintest")}` };

  const ok = async (p: Promise<{ status(): number; json(): Promise<unknown> }>) => {
    const res = await p;
    expect(res.status()).toBeLessThan(300);
    return res.json() as Promise<Record<string, unknown>>;
  };

  const newUser = async (name: string) => {
    const user = await ok(
      request.post(`${API_BASE}/users`, {
        headers,
        data: { username: name, password: `${PASSWORD}-initial`, roles: ["connector"] },
      }),
    );
    // An admin reset counts as a changed password, so the user can sign in.
    await ok(
      request.post(`${API_BASE}/users/${user.uid}/reset-password`, {
        headers,
        data: { new_password: PASSWORD },
      }),
    );
    return user.uid as string;
  };

  const users = {
    app: `e2e_tl_app_${stamp}`,
    ops: `e2e_tl_ops_${stamp}`,
    requester: `e2e_tl_req_${stamp}`,
  };
  const appUid = await newUser(users.app);
  const opsUid = await newUser(users.ops);
  await newUser(users.requester);

  const appGroupName = `e2e-tl-app-${stamp}`;
  const opsGroupName = `e2e-tl-ops-${stamp}`;
  const appGroup = await ok(request.post(`${API_BASE}/user-groups`, { headers, data: { name: appGroupName } }));
  const opsGroup = await ok(request.post(`${API_BASE}/user-groups`, { headers, data: { name: opsGroupName } }));
  await ok(request.put(`${API_BASE}/user-groups/${appGroup.uid}/members/${appUid}`, { headers }));
  await ok(request.put(`${API_BASE}/user-groups/${opsGroup.uid}/members/${opsUid}`, { headers }));

  const serverName = `e2e_tl_db_${stamp}`;
  const server = await ok(
    request.post(`${API_BASE}/servers`, {
      headers,
      data: {
        name: serverName,
        host: "localhost",
        port: 5432,
        database_name: "postgres",
        username: "postgres",
        password: "postgres",
        access_approver_user_group_uids: [appGroup.uid],
      },
    }),
  );

  await ok(
    request.post(`${API_BASE}/server-groups`, {
      headers,
      data: {
        name: `e2e-tl-sg-${stamp}`,
        member_uids: [server.uid],
        access_approver_user_group_uids: [opsGroup.uid],
      },
    }),
  );

  const definitionName = `E2E TwoLevel ${stamp}`;
  await ok(
    request.post(`${API_BASE}/grant-definitions`, {
      headers,
      data: {
        name: definitionName,
        slug: `e2e-two-level-${stamp}`,
        duration_seconds: 3600,
        controls: ["read_only"],
      },
    }),
  );

  const requesterHeaders = {
    Authorization: `Bearer ${await token(request, users.requester, PASSWORD)}`,
  };
  const created = await ok(
    request.post(`${API_BASE}/grant-requests`, {
      headers: requesterHeaders,
      data: {
        grant_definition_id: `e2e-two-level-${stamp}`,
        database_id: server.uid,
        justification: "two-level e2e",
      },
    }),
  );

  return {
    definitionName,
    serverUid: server.uid as string,
    serverName,
    appGroupName,
    opsGroupName,
    requestUid: created.uid as string,
    users,
  };
}

async function signInAs(page: Page, username: string, password: string) {
  await page.context().clearCookies();
  await page.evaluate(() => localStorage.clear());
  await loginAs(page, username, password);
  await page.goto("grant-requests");
  await page.waitForLoadState("networkidle");
}

test.describe("Grant Requests: two-level approval", () => {
  test("a server approver and a server group approver both approve before the grant is issued", async ({
    authenticatedPage: page,
    request,
  }) => {
    const s = await seed(request);
    const uid = s.requestUid;

    // The server page names both levels.
    await page.goto(`servers/${s.serverUid}`);
    await expect(page.getByTestId("server-approval-levels")).toContainText("one approval from each line");
    await expect(page.getByTestId("server-approval-level-server")).toContainText(s.appGroupName);
    await expect(page.getByTestId("server-approval-level-server_group")).toContainText(s.opsGroupName);

    // The server-level approver sees both levels waiting, and approves theirs.
    await signInAs(page, s.users.app, PASSWORD);
    const row = page.locator("tr", { hasText: s.definitionName }).first();
    await expect(row.getByTestId(`request-approval-level-${uid}-server`)).toHaveAttribute("data-approved", "false");
    await expect(row.getByTestId(`request-approval-level-${uid}-server_group`)).toHaveAttribute("data-approved", "false");
    await expect(row.getByTestId(`request-approver-role-${uid}`)).toContainText("server approver");

    await row.getByTestId(`approve-${uid}`).click();
    await expect(page.getByText(`Your approval is recorded — waiting for ${s.opsGroupName}`)).toBeVisible();

    // Still pending: their level is recorded, Approve gives way to "Waiting for".
    await expect(row).toContainText("pending");
    await expect(row.getByTestId(`request-approval-level-${uid}-server`)).toHaveAttribute("data-approved", "true");
    await expect(row.getByTestId(`request-approval-level-${uid}-server`)).toContainText(s.users.app);
    await expect(row.getByTestId(`waiting-${uid}`)).toContainText(`Waiting for ${s.opsGroupName}`);
    await expect(row.getByTestId(`approve-${uid}`)).toHaveCount(0);
    await expect(row.getByTestId(`deny-${uid}`)).toBeVisible();

    // The server group approver completes it.
    await signInAs(page, s.users.ops, PASSWORD);
    const opsRow = page.locator("tr", { hasText: s.definitionName }).first();
    await expect(opsRow.getByTestId(`request-approver-role-${uid}`)).toContainText("server group approver");
    await opsRow.getByTestId(`approve-${uid}`).click();
    await expect(page.getByText("Approved", { exact: true })).toBeVisible();

    // The admin's listing shows it approved, both levels recorded.
    await signInAs(page, "admin", "admintest");
    await page.getByRole("button", { name: "All", exact: true }).click();
    const adminRow = page.locator("tr", { hasText: s.definitionName }).first();
    await expect(adminRow).toContainText("approved");
    await expect(adminRow.getByTestId(`request-approval-level-${uid}-server`)).toHaveAttribute("data-approved", "true");
    await expect(adminRow.getByTestId(`request-approval-level-${uid}-server_group`)).toHaveAttribute("data-approved", "true");
    await expect(adminRow.getByTestId(`request-approval-level-${uid}-server_group`)).toContainText(s.users.ops);
  });
});
