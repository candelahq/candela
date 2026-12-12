"use client";

import React, { createContext, useCallback, useContext, useMemo, useState } from "react";

// ──────────────────────────────────────────
// Types
// ──────────────────────────────────────────

export type ScopeMode = "personal" | "global";

export interface UserScopeContextValue {
  /** Current data scope — "personal" shows only the current user's data */
  mode: ScopeMode;
  /** Toggle between personal and global views */
  setMode: (mode: ScopeMode) => void;
  /** Whether the GetDashboardData RPC should set include_budget=true */
  includeBudget: boolean;
  /** Whether the user is viewing their own data */
  isPersonalScope: boolean;
}

const UserScopeContext = createContext<UserScopeContextValue | undefined>(undefined);

export function UserScopeProvider({ children }: { children: React.ReactNode }) {
  const [mode, setModeRaw] = useState<ScopeMode>("personal");

  const setMode = useCallback((m: ScopeMode) => {
    setModeRaw(m);
  }, []);

  const value = useMemo<UserScopeContextValue>(
    () => ({
      mode,
      setMode,
      includeBudget: mode === "personal",
      isPersonalScope: mode === "personal",
    }),
    [mode, setMode]
  );

  return (
    <UserScopeContext.Provider value={value}>
      {children}
    </UserScopeContext.Provider>
  );
}

/**
 * Read the current data scope.
 * Must be used inside <UserScopeProvider>.
 */
export function useScope(): UserScopeContextValue {
  const ctx = useContext(UserScopeContext);
  if (!ctx) {
    throw new Error("useScope must be used within <UserScopeProvider>");
  }
  return ctx;
}
