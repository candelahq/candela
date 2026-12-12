import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, waitFor, fireEvent } from "@testing-library/react";
import { AuthProvider, useAuth } from "@/components/AuthProvider";
import { authNavigation } from "@/lib/connect";
import { API_BASE_URL } from "@/lib/constants";

function Consumer() {
  const { user, loading, configured, signIn, signOut, authError } = useAuth();
  return (
    <div>
      <span data-testid="loading">{String(loading)}</span>
      <span data-testid="configured">{String(configured)}</span>
      <span data-testid="user">{user ? user.email : "null"}</span>
      <span data-testid="error">{authError ?? "none"}</span>
      <button onClick={() => void signIn()}>Sign In</button>
      <button onClick={() => void signOut()}>Sign Out</button>
    </div>
  );
}

describe("AuthProvider", () => {
  const originalFetch = global.fetch;

  beforeEach(() => {
    vi.restoreAllMocks();
    window.history.replaceState({}, "", "/login");
  });

  afterEach(() => {
    global.fetch = originalFetch;
    window.history.replaceState({}, "", "/");
  });

  it("reads configured=true from HTTP 401 /auth/me JSON response", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: false,
      status: 401,
      json: async () => ({ authenticated: false, configured: true }),
    }) as unknown as typeof fetch;

    render(
      <AuthProvider>
        <Consumer />
      </AuthProvider>,
    );

    await waitFor(() => {
      expect(screen.getByTestId("loading").textContent).toBe("false");
    });
    expect(screen.getByTestId("configured").textContent).toBe("true");
    expect(screen.getByTestId("user").textContent).toBe("null");
  });

  it("forwards validated relative ?from= as ?return_to= on signIn and rejects open redirects", async () => {
    global.fetch = vi.fn().mockResolvedValue({
      ok: false,
      status: 401,
      json: async () => ({ authenticated: false, configured: true }),
    }) as unknown as typeof fetch;

    const redirectSpy = vi.spyOn(authNavigation, "redirect").mockImplementation(() => {});
    window.history.replaceState({}, "", "/login?from=%2Ftraces%3Fmodel%3Dgpt-4o");

    render(
      <AuthProvider>
        <Consumer />
      </AuthProvider>,
    );

    await waitFor(() => {
      expect(screen.getByTestId("loading").textContent).toBe("false");
    });

    fireEvent.click(screen.getByText("Sign In"));
    expect(redirectSpy).toHaveBeenCalledWith(
      `${API_BASE_URL}/auth/login?return_to=${encodeURIComponent("/traces?model=gpt-4o")}`,
    );

    redirectSpy.mockClear();
    window.history.replaceState({}, "", "/login?from=//evil.example.com");
    fireEvent.click(screen.getByText("Sign In"));
    expect(redirectSpy).toHaveBeenCalledWith(`${API_BASE_URL}/auth/login`);

    for (const badFrom of [
      "/\\evil.example",
      "/%5Cevil.example",
      encodeURIComponent("/%5Cevil.example"),
      encodeURIComponent("/%2Fevil.example"),
      "/traces%0d%0aSet-Cookie:x=1",
      "/traces%09",
      encodeURIComponent("/traces\x7f"),
    ]) {
      redirectSpy.mockClear();
      window.history.replaceState({}, "", `/login?from=${badFrom}`);
      fireEvent.click(screen.getByText("Sign In"));
      expect(redirectSpy).toHaveBeenCalledWith(`${API_BASE_URL}/auth/login`);
    }
  });

  it("redirects to post_logout_url on successful signOut", async () => {
    global.fetch = vi
      .fn()
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({
          authenticated: true,
          configured: true,
          user: { id: "u1", email: "alice@example.com", role: "developer" },
        }),
      })
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({
          logged_out: true,
          post_logout_url: "https://idp.example.com/logout",
        }),
      }) as unknown as typeof fetch;

    const redirectSpy = vi.spyOn(authNavigation, "redirect").mockImplementation(() => {});

    render(
      <AuthProvider>
        <Consumer />
      </AuthProvider>,
    );

    await waitFor(() => {
      expect(screen.getByTestId("user").textContent).toBe("alice@example.com");
    });

    fireEvent.click(screen.getByText("Sign Out"));

    await waitFor(() => {
      expect(redirectSpy).toHaveBeenCalledWith("https://idp.example.com/logout");
    });
    expect(screen.getByTestId("user").textContent).toBe("null");
    expect(screen.getByTestId("error").textContent).toBe("none");
  });

  it("keeps user and sets authError when /auth/logout fails", async () => {
    global.fetch = vi
      .fn()
      .mockResolvedValueOnce({
        ok: true,
        status: 200,
        json: async () => ({
          authenticated: true,
          configured: true,
          user: { id: "u1", email: "alice@example.com", role: "developer" },
        }),
      })
      .mockResolvedValueOnce({
        ok: false,
        status: 500,
        json: async () => ({ error: "session store unavailable" }),
      }) as unknown as typeof fetch;

    const redirectSpy = vi.spyOn(authNavigation, "redirect").mockImplementation(() => {});

    render(
      <AuthProvider>
        <Consumer />
      </AuthProvider>,
    );

    await waitFor(() => {
      expect(screen.getByTestId("user").textContent).toBe("alice@example.com");
    });

    fireEvent.click(screen.getByText("Sign Out"));

    await waitFor(() => {
      expect(screen.getByTestId("error").textContent).toBe("session store unavailable");
    });
    expect(screen.getByTestId("user").textContent).toBe("alice@example.com");
    expect(redirectSpy).not.toHaveBeenCalled();
  });
});
