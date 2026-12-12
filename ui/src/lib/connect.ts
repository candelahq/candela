import { createConnectTransport } from "@connectrpc/connect-web";
import { ConnectError, Code, type Interceptor } from "@connectrpc/connect";
import { API_BASE_URL } from "@/lib/constants";

/**
 * Navigation adapter for auth redirects.
 * Allows safe mocking in test environments without mutating window.location.
 */
export const authNavigation = {
  redirect(path: string) {
    if (typeof window !== "undefined") {
      window.location.href = path;
    }
  },
};

/**
 * ConnectRPC interceptor handling BFF session expiration.
 * When the server returns Code.Unauthenticated, redirects the browser to /login.
 */
export const authInterceptor: Interceptor = (next) => async (req) => {
  try {
    return await next(req);
  } catch (err) {
    if (
      err instanceof ConnectError &&
      err.code === Code.Unauthenticated &&
      typeof window !== "undefined" &&
      window.location.pathname !== "/login"
    ) {
      const target = `${window.location.pathname}${window.location.search}`;
      authNavigation.redirect(`/login?from=${encodeURIComponent(target)}`);
    }
    throw err;
  }
};

/** ConnectRPC transport — sends HttpOnly BFF session cookies via credentials: "include". */
export const transport = createConnectTransport({
  baseUrl: API_BASE_URL,
  interceptors: [authInterceptor],
  fetch: (input, init) =>
    globalThis.fetch(input, {
      ...init,
      credentials: "include",
    }),
});
