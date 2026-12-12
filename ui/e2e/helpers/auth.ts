import type { Page } from "@playwright/test";

export const API_BASE = process.env.NEXT_PUBLIC_API_URL ?? "http://localhost:8181";

export async function mockConnectRPC(
  page: Page,
  servicePath: string,
  responseBody: Record<string, unknown>,
) {
  await page.route(`${API_BASE}${servicePath}`, async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify(responseBody),
    });
  });
}

export async function mockConnectRPCError(
  page: Page,
  servicePath: string,
  code: string,
  message: string,
) {
  await page.route(`${API_BASE}${servicePath}`, async (route) => {
    await route.fulfill({
      status: 403,
      contentType: "application/json",
      body: JSON.stringify({ code, message }),
    });
  });
}

async function mockBFFAuthMe(
  page: Page,
  user: { id: string; email: string; display_name: string; role: "admin" | "developer" },
) {
  await page.route("**/auth/me", async (route) => {
    await route.fulfill({
      status: 200,
      contentType: "application/json",
      body: JSON.stringify({
        authenticated: true,
        configured: true,
        user,
      }),
    });
  });
}

export async function mockAdminUser(page: Page) {
  await page.context().addCookies([
    {
      name: "candela_role",
      value: "admin",
      domain: "localhost",
      path: "/",
    },
  ]);
  await mockBFFAuthMe(page, {
    id: "admin-1",
    email: "admin@test.com",
    display_name: "Admin User",
    role: "admin",
  });
  await mockConnectRPC(page, "/candela.v1.UserService/GetCurrentUser", {
    user: {
      id: "admin-1",
      email: "admin@test.com",
      displayName: "Admin User",
      role: 2, // ADMIN
      status: 2, // ACTIVE
    },
    budget: { limitUsd: 100, spentUsd: 10, periodType: 1 },
    activeGrants: [],
  });
}

export async function mockDevUser(page: Page) {
  await page.context().addCookies([
    {
      name: "candela_role",
      value: "developer",
      domain: "localhost",
      path: "/",
    },
  ]);
  await mockBFFAuthMe(page, {
    id: "dev-1",
    email: "dev@test.com",
    display_name: "Dev User",
    role: "developer",
  });
  await mockConnectRPC(page, "/candela.v1.UserService/GetCurrentUser", {
    user: {
      id: "dev-1",
      email: "dev@test.com",
      displayName: "Dev User",
      role: 1, // DEVELOPER
      status: 2, // ACTIVE
    },
    budget: { limitUsd: 50, spentUsd: 5, periodType: 1 },
    activeGrants: [],
  });
}
