"use client";

import {
  createContext,
  useContext,
  useEffect,
  useState,
  type ReactNode,
} from "react";
import { API_BASE_URL } from "@/lib/constants";
import { authNavigation } from "@/lib/connect";

export interface AuthUser {
  id: string;
  email: string;
  role: string;
}

interface AuthMeResponse {
  authenticated?: boolean;
  configured?: boolean;
  dev_mode?: boolean;
  user?: AuthUser;
}

interface AuthContextType {
  user: AuthUser | null;
  loading: boolean;
  /** Whether server-side BFF OIDC auth is configured (false in local dev mode). */
  configured: boolean;
  signIn: () => Promise<void>;
  signOut: () => Promise<void>;
  authError: string | null;
  clearAuthError: () => void;
}

const AuthContext = createContext<AuthContextType>({
  user: null,
  loading: true,
  configured: false,
  signIn: async () => {},
  signOut: async () => {},
  authError: null,
  clearAuthError: () => {},
});

export function useAuth() {
  return useContext(AuthContext);
}

function hasUnsafeRedirectChars(value: string): boolean {
  if (value.includes("\\")) return true;
  for (let i = 0; i < value.length; i++) {
    const code = value.charCodeAt(i);
    if (code < 0x20 || code === 0x7f) return true;
  }
  return false;
}

function getValidatedFromParam(): string | null {
  if (typeof window === "undefined") return null;
  const from = new URLSearchParams(window.location.search).get("from");
  if (!from || !from.startsWith("/") || from.startsWith("//") || hasUnsafeRedirectChars(from)) {
    return null;
  }
  try {
    const decoded = decodeURIComponent(from);
    if (!decoded.startsWith("/") || decoded.startsWith("//") || hasUnsafeRedirectChars(decoded)) {
      return null;
    }
  } catch {
    return null;
  }
  return from;
}

export function AuthProvider({ children }: { children: ReactNode }) {
  const [user, setUser] = useState<AuthUser | null>(null);
  const [configured, setConfigured] = useState(false);
  const [loading, setLoading] = useState(true);
  const [authError, setAuthError] = useState<string | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    (async () => {
      try {
        const res = await fetch(`${API_BASE_URL}/auth/me`, {
          credentials: "include",
          cache: "no-store",
          signal: controller.signal,
        });
        if (controller.signal.aborted) return;

        const data = (await res.json().catch(() => ({}))) as AuthMeResponse;
        if (controller.signal.aborted) return;

        const isConfigured = Boolean(data.configured);
        setConfigured(isConfigured);

        if (!res.ok) {
          setUser(null);
          return;
        }

        if (data.authenticated && data.user) {
          setUser(data.user);
        } else {
          setUser(null);
        }
      } catch (err) {
        if (err instanceof DOMException && err.name === "AbortError") return;
        setConfigured(false);
        setUser(null);
      } finally {
        if (!controller.signal.aborted) {
          setLoading(false);
        }
      }
    })();
    return () => controller.abort();
  }, []);

  const clearAuthError = () => setAuthError(null);

  const signIn = async () => {
    setAuthError(null);
    const from = getValidatedFromParam();
    const loginUrl = from
      ? `${API_BASE_URL}/auth/login?return_to=${encodeURIComponent(from)}`
      : `${API_BASE_URL}/auth/login`;
    authNavigation.redirect(loginUrl);
  };

  const signOut = async () => {
    try {
      const res = await fetch(`${API_BASE_URL}/auth/logout`, {
        method: "POST",
        credentials: "include",
      });
      const data = (await res.json().catch(() => ({}))) as {
        post_logout_url?: string;
        logout_url?: string;
        error?: string;
        message?: string;
      };
      if (!res.ok) {
        setAuthError(data.error || data.message || `Failed to sign out (${res.status})`);
        return;
      }
      setUser(null);
      setAuthError(null);
      authNavigation.redirect(data.post_logout_url || data.logout_url || "/login");
    } catch (err: unknown) {
      setAuthError(err instanceof Error ? err.message : "Failed to sign out");
    }
  };

  return (
    <AuthContext.Provider
      value={{
        user,
        loading,
        configured,
        signIn,
        signOut,
        authError,
        clearAuthError,
      }}
    >
      {children}
    </AuthContext.Provider>
  );
}
