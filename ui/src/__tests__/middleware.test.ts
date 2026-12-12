import { describe, it, expect, beforeEach, afterEach, vi } from "vitest";
import { NextRequest } from "next/server";
import { middleware, renderAccessDenied } from "@/middleware";

describe("middleware helper functions", () => {
  it("renderAccessDenied returns 403 Forbidden with Access Denied HTML", async () => {
    const res = renderAccessDenied();
    expect(res.status).toBe(403);
    expect(res.headers.get("content-type")).toContain("text/html");
    const text = await res.text();
    expect(text).toContain("Access Denied");
    expect(text).toContain("You need admin privileges");
    expect(text).not.toContain("/_next/static/chunks/app/admin");
  });
});

describe("server-side route guard middleware (BFF OIDC)", () => {
  const originalEnv = { ...process.env };
  const originalFetch = global.fetch;

  beforeEach(() => {
    process.env = { ...originalEnv, BACKEND_URL: "http://backend.local:8181" };
  });

  afterEach(() => {
    process.env = { ...originalEnv };
    global.fetch = originalFetch;
    vi.restoreAllMocks();
  });

  it("passes through non-admin routes untouched", async () => {
    const req = new NextRequest("http://localhost:3000/traces");
    const res = await middleware(req);
    expect(res.status).toBe(200);
    expect(res.headers.get("x-middleware-next")).toBe("1");
  });

  it("allows /admin in unconfigured dev_mode=true", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({ configured: false, dev_mode: true, authenticated: true }),
    }) as unknown as typeof fetch;

    const req = new NextRequest("http://localhost:3000/admin/users");
    const res = await middleware(req);
    expect(res.status).toBe(200);
    expect(res.headers.get("x-middleware-next")).toBe("1");
  });

  it("blocks /admin when BFF is unconfigured and dev_mode is false", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({ configured: false, dev_mode: false, authenticated: false }),
    }) as unknown as typeof fetch;

    const req = new NextRequest("http://localhost:3000/admin/users");
    const res = await middleware(req);
    expect(res.status).toBe(403);
  });

  it("redirects unauthenticated user to /login when BFF is configured", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({ configured: true, authenticated: false }),
    }) as unknown as typeof fetch;

    const req = new NextRequest("http://localhost:3000/admin/users");
    const res = await middleware(req);
    expect(res.status).toBe(307);
    expect(res.headers.get("location")).toContain("/login?from=%2Fadmin%2Fusers");
  });

  it("blocks non-admin BFF user on /admin/users with 403", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({
        configured: true,
        authenticated: true,
        user: { id: "dev@example.com", email: "dev@example.com", role: "developer" },
      }),
    }) as unknown as typeof fetch;

    const req = new NextRequest("http://localhost:3000/admin/users", {
      headers: { cookie: "__Host-candela_session=opaque-session-id" },
    });
    const res = await middleware(req);
    expect(res.status).toBe(403);
    const body = await res.text();
    expect(body).toContain("Access Denied");
    expect(body).not.toContain("/_next/static/chunks/app/admin");
  });

  it("allows admin BFF user and forwards session cookie to /auth/me", async () => {
    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({
        configured: true,
        authenticated: true,
        user: { id: "admin@example.com", email: "admin@example.com", role: "admin" },
      }),
    });
    global.fetch = fetchMock as unknown as typeof fetch;

    const req = new NextRequest("http://localhost:3000/admin/budgets", {
      headers: { cookie: "__Host-candela_session=opaque-session-id" },
    });
    const res = await middleware(req);
    expect(res.status).toBe(200);
    expect(res.headers.get("x-middleware-next")).toBe("1");
    expect(fetchMock).toHaveBeenCalledWith(
      "http://backend.local:8181/auth/me",
      expect.objectContaining({
        headers: expect.objectContaining({
          cookie: "__Host-candela_session=opaque-session-id",
        }),
      }),
    );
  });

  it("uses candela_role fallback in NODE_ENV=test when backend is unreachable", async () => {
    process.env.NODE_ENV = "test";
    global.fetch = vi.fn().mockRejectedValue(new Error("ECONNREFUSED")) as unknown as typeof fetch;

    const adminReq = new NextRequest("http://localhost:3000/admin/users", {
      headers: { cookie: "candela_role=admin" },
    });
    const adminRes = await middleware(adminReq);
    expect(adminRes.status).toBe(200);

    const devReq = new NextRequest("http://localhost:3000/admin/users", {
      headers: { cookie: "candela_role=developer" },
    });
    const devRes = await middleware(devReq);
    expect(devRes.status).toBe(403);
  });

  it("fails closed in production when backend is unreachable", async () => {
    process.env.NODE_ENV = "production";
    global.fetch = vi.fn().mockRejectedValue(new Error("ECONNREFUSED")) as unknown as typeof fetch;

    const unauthReq = new NextRequest("http://localhost:3000/admin/users", {
      headers: { cookie: "candela_role=admin" },
    });
    const unauthRes = await middleware(unauthReq);
    expect(unauthRes.status).toBe(307);

    const cookieReq = new NextRequest("http://localhost:3000/admin/users", {
      headers: { cookie: "__Host-candela_session=opaque-session" },
    });
    const cookieRes = await middleware(cookieReq);
    expect(cookieRes.status).toBe(403);
  });

  it("redirects to /login on 401 even when an expired session cookie is present", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: false,
      status: 401,
      json: async () => ({ configured: true, authenticated: false }),
    }) as unknown as typeof fetch;

    const req = new NextRequest("http://localhost:3000/admin/users", {
      headers: { cookie: "__Host-candela_session=expired-session-id" },
    });
    const res = await middleware(req);
    expect(res.status).toBe(307);
    expect(res.headers.get("location")).toContain("/login?from=%2Fadmin%2Fusers");
  });

  it("returns 403 Access Denied when /auth/me returns 403 or 5xx with credentials", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: false,
      status: 403,
    }) as unknown as typeof fetch;

    const forbiddenRes = await middleware(new NextRequest("http://localhost:3000/admin/users"));
    expect(forbiddenRes.status).toBe(403);

    global.fetch = vi.fn().mockResolvedValue({
      ok: false,
      status: 500,
    }) as unknown as typeof fetch;

    const serverErrRes = await middleware(
      new NextRequest("http://localhost:3000/admin/users", {
        headers: { cookie: "__Host-candela_session=opaque-session" },
      }),
    );
    expect(serverErrRes.status).toBe(403);
  });

  it("defaults BACKEND_URL to http://localhost:8181 when unset", async () => {
    delete process.env.BACKEND_URL;
    const fetchMock = vi.fn().mockResolvedValue({
      ok: true,
      json: async () => ({
        configured: true,
        authenticated: true,
        user: { id: "admin@example.com", email: "admin@example.com", role: "admin" },
      }),
    });
    global.fetch = fetchMock as unknown as typeof fetch;

    const res = await middleware(
      new NextRequest("http://localhost:3000/admin/users", {
        headers: { cookie: "__Host-candela_session=opaque-session" },
      }),
    );
    expect(res.status).toBe(200);
    expect(fetchMock).toHaveBeenCalledWith(
      "http://localhost:8181/auth/me",
      expect.any(Object),
    );
  });
});
