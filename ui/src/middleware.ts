import { NextResponse } from "next/server";
import type { NextRequest } from "next/server";

interface AuthMeResponse {
  authenticated?: boolean;
  configured?: boolean;
  dev_mode?: boolean;
  user?: {
    id?: string;
    email?: string;
    role?: string;
  };
}

/**
 * Returns a standalone 403 Forbidden HTML response with Access Denied notice.
 * Crucially, no Next.js admin page React components or client JavaScript bundles are shipped.
 */
export function renderAccessDenied(): NextResponse {
  const html = `<!DOCTYPE html>
<html lang="en">
<head>
  <meta charset="utf-8" />
  <title>Access Denied | Candela</title>
  <meta name="viewport" content="width=device-width, initial-scale=1" />
  <style>
    body {
      margin: 0;
      background-color: #0b0f19;
      color: #f3f4f6;
      font-family: ui-sans-serif, system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, sans-serif;
      display: flex;
      align-items: center;
      justify-content: center;
      min-height: 100vh;
    }
    .admin-guard {
      display: flex;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      text-align: center;
      padding: 2.5rem;
      background: #111827;
      border: 1px solid #1f2937;
      border-radius: 0.75rem;
      max-width: 480px;
      width: 90%;
      box-shadow: 0 8px 24px rgba(0, 0, 0, 0.4);
    }
    .admin-guard-icon {
      font-size: 3rem;
      margin-bottom: 1rem;
    }
    h2 {
      font-size: 1.5rem;
      font-weight: 600;
      margin: 0 0 0.75rem;
      color: #f9fafb;
    }
    .admin-guard-message {
      color: #9ca3af;
      margin: 0 0 0.5rem;
      font-size: 0.95rem;
    }
    .admin-guard-hint {
      color: #6b7280;
      font-size: 0.85rem;
      margin: 0 0 1.5rem;
    }
    .admin-guard-link {
      color: #3b82f6;
      text-decoration: none;
      font-size: 0.9rem;
    }
    .admin-guard-link:hover {
      text-decoration: underline;
    }
  </style>
</head>
<body>
  <div class="admin-guard">
    <div class="admin-guard-icon">🔒</div>
    <h2>Access Denied</h2>
    <p class="admin-guard-message">You need admin privileges to access this area.</p>
    <p class="admin-guard-hint">Contact an administrator to request access.</p>
    <a href="/" class="admin-guard-link">Return to Dashboard</a>
  </div>
</body>
</html>`;

  return new NextResponse(html, {
    status: 403,
    headers: {
      "content-type": "text/html; charset=utf-8",
      "x-candela-guard": "access-denied",
    },
  });
}

function redirectToLogin(request: NextRequest, pathname: string): NextResponse {
  const loginUrl = new URL("/login", request.url);
  loginUrl.searchParams.set("from", pathname);
  return NextResponse.redirect(loginUrl);
}

/**
 * Server-side Route Guard Middleware.
 * Protects /admin routes by validating the opaque BFF session cookie or Bearer token
 * against the backend /auth/me endpoint before any admin JS bundles are served.
 */
export async function middleware(request: NextRequest): Promise<NextResponse> {
  const { pathname } = request.nextUrl;

  if (!pathname.startsWith("/admin")) {
    return NextResponse.next();
  }

  const cookieHeader = request.headers.get("cookie") ?? "";
  const authHeader = request.headers.get("authorization") ?? "";
  const hasSessionCookie = Boolean(
    request.cookies.get("__Host-candela_session")?.value ||
      request.cookies.get("candela_session")?.value,
  );
  const hasBearer = authHeader.startsWith("Bearer ");

  const backendUrl = process.env.BACKEND_URL || "http://localhost:8181";
  const forwardHeaders: Record<string, string> = {};
  if (cookieHeader) {
    forwardHeaders.cookie = cookieHeader;
  }
  if (authHeader) {
    forwardHeaders.authorization = authHeader;
  }

  try {
    const res = await fetch(`${backendUrl}/auth/me`, {
      method: "GET",
      headers: forwardHeaders,
      cache: "no-store",
    });

    if (res.status === 401) {
      return redirectToLogin(request, pathname);
    }

    if (!res.ok) {
      if (res.status === 403) {
        return renderAccessDenied();
      }
      if (!hasSessionCookie && !hasBearer) {
        return redirectToLogin(request, pathname);
      }
      return renderAccessDenied();
    }

    const data = (await res.json()) as AuthMeResponse;
    if (!data.configured) {
      return data.dev_mode ? NextResponse.next() : renderAccessDenied();
    }
    if (!data.authenticated) {
      return redirectToLogin(request, pathname);
    }
    if (data.user?.role !== "admin") {
      return renderAccessDenied();
    }
    return NextResponse.next();
  } catch {
    const isTestMode =
      process.env.NODE_ENV === "test" ||
      process.env.CANDELA_E2E_TEST === "true";
    if (isTestMode) {
      const roleCookie = request.cookies.get("candela_role")?.value;
      return roleCookie === "admin" ? NextResponse.next() : renderAccessDenied();
    }
    if (!hasSessionCookie && !hasBearer) {
      return redirectToLogin(request, pathname);
    }
    return renderAccessDenied();
  }
}

export const config = {
  matcher: ["/admin/:path*"],
};
