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

        if (!res.ok) {
          setConfigured(false);
          setUser(null);
          return;
        }

        const data: AuthMeResponse = await res.json();
        if (controller.signal.aborted) return;

        const isConfigured = Boolean(data.configured);
        setConfigured(isConfigured);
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
    authNavigation.redirect(`${API_BASE_URL}/auth/login`);
  };

  const signOut = async () => {
    try {
      const res = await fetch(`${API_BASE_URL}/auth/logout`, {
        method: "POST",
        credentials: "include",
      });
      setUser(null);
      setAuthError(null);
      if (res.ok) {
        const data = (await res.json().catch(() => ({}))) as {
          logout_url?: string;
        };
        authNavigation.redirect(data.logout_url || "/login");
      } else {
        authNavigation.redirect("/login");
      }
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
