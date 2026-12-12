import { describe, it, expect, vi, beforeEach } from "vitest";
import { ConnectError, Code, type AnyMessage } from "@connectrpc/connect";
import { authInterceptor, authNavigation } from "@/lib/connect";

describe("connect authInterceptor (BFF cookie mode)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
  });

  const createFakeRequest = () => ({
    stream: false,
    service: { typeName: "candela.v1.UserService" },
    method: { name: "GetCurrentUser", I: {} as unknown, O: {} as unknown, kind: 0 },
    url: "http://localhost:8181/candela.v1.UserService/GetCurrentUser",
    init: {},
    header: new Headers(),
    message: {} as AnyMessage,
    signal: new AbortController().signal,
  });

  it("forwards requests without injecting Authorization header (uses HttpOnly cookies)", async () => {
    const req = createFakeRequest();
    const next = vi.fn().mockResolvedValue({ message: { ok: true } });

    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const res = await authInterceptor(next)(req as any);

    expect(req.header.has("Authorization")).toBe(false);
    expect(next).toHaveBeenCalledWith(req);
    expect(res).toEqual({ message: { ok: true } });
  });

  it("redirects to /login?from=... and rethrows on Code.Unauthenticated", async () => {
    const redirectSpy = vi.spyOn(authNavigation, "redirect").mockImplementation(() => {});
    const originalUrl = window.location.pathname + window.location.search;
    window.history.replaceState({}, "", "/traces?model=gpt-4o");
    const req = createFakeRequest();
    const next = vi.fn().mockRejectedValue(new ConnectError("session expired", Code.Unauthenticated));

    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    await expect(authInterceptor(next)(req as any)).rejects.toThrow(ConnectError);
    expect(redirectSpy).toHaveBeenCalledWith("/login?from=%2Ftraces%3Fmodel%3Dgpt-4o");

    window.history.replaceState({}, "", originalUrl || "/");
    redirectSpy.mockRestore();
  });

  it("does not redirect on non-auth ConnectError", async () => {
    const redirectSpy = vi.spyOn(authNavigation, "redirect").mockImplementation(() => {});
    const req = createFakeRequest();
    const next = vi.fn().mockRejectedValue(new ConnectError("internal failure", Code.Internal));

    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    await expect(authInterceptor(next)(req as any)).rejects.toThrow(ConnectError);
    expect(redirectSpy).not.toHaveBeenCalled();

    redirectSpy.mockRestore();
  });
});
