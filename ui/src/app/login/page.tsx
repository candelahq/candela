"use client";

import { useAuth } from "@/components/AuthProvider";
import { useRouter } from "next/navigation";
import { useEffect, useState } from "react";
import { usePageTitle } from "@/hooks/usePageTitle";

export default function LoginPage() {
  usePageTitle("Sign In");
  const { user, loading, configured, signIn, authError, clearAuthError } = useAuth();
  const router = useRouter();
  const [localError, setLocalError] = useState<string | null>(null);
  const [signingIn, setSigningIn] = useState(false);

  useEffect(() => {
    if (!loading && user) {
      router.replace("/");
    }
  }, [user, loading, router]);

  const handleSignIn = async () => {
    if (!configured) {
      setLocalError("Authentication is currently unavailable. Please contact your administrator.");
      return;
    }
    setLocalError(null);
    clearAuthError();
    setSigningIn(true);
    try {
      await signIn();
    } catch (err) {
      // AuthProvider already sets authError, but we catch so it doesn't crash
      console.error("Sign-in error:", err);
    } finally {
      setSigningIn(false);
    }
  };

  if (loading) {
    return (
      <div className="login-container">
        <div className="login-card">
          <p>Loading...</p>
        </div>
      </div>
    );
  }

  return (
    <div className="login-container">
      <div className="login-card">
        <div className="login-logo">🕯️</div>
        <h1>Candela</h1>
        <p className="login-subtitle">LLM Observability & Proxy</p>
        {localError && (
          <p className="login-error" role="alert">{localError}</p>
        )}
        {authError && (
          <p className="login-error" role="alert">{authError}</p>
        )}
        <button
          className="login-button"
          onClick={handleSignIn}
          disabled={signingIn}
        >
          {signingIn ? (
            <span className="spinner" style={{ width: 20, height: 20 }} />
          ) : (
            <svg viewBox="0 0 24 24" width="20" height="20" aria-hidden="true" fill="none" stroke="currentColor" strokeWidth="2">
              <rect x="3" y="11" width="18" height="11" rx="2" ry="2" />
              <path d="M7 11V7a5 5 0 0 1 10 0v4" />
            </svg>
          )}
          {signingIn ? "Redirecting to SSO…" : "Sign in with SSO"}
        </button>
      </div>
    </div>
  );
}
