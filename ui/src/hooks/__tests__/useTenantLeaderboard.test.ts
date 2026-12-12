import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { renderHook, waitFor, act } from "@testing-library/react";
import { useTenantLeaderboard } from "../useTenantLeaderboard";

describe("useTenantLeaderboard", () => {
  const fetchMock = vi.fn();

  beforeEach(() => {
    fetchMock.mockReset();
    vi.stubGlobal("fetch", fetchMock);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("queries /api/v1/leaderboard/tenants with credentials and maps snake_case rows", async () => {
    fetchMock.mockResolvedValue({
      ok: true,
      json: async () => ({
        tenants: [
          {
            tenant_id: "acme-corp",
            call_count: 18,
            total_tokens: 9500,
            cost_usd: 1.75,
            avg_latency_ms: 240,
            top_model: "gemini-2.5-pro",
          },
        ],
      }),
    });

    const { result } = renderHook(() => useTenantLeaderboard());

    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });

    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(url).toContain("/api/v1/leaderboard/tenants?");
    expect(url).toContain("limit=50");
    expect(url).toContain("startTime=");
    expect(url).toContain("endTime=");
    expect(init.credentials).toBe("include");

    expect(result.current.error).toBeNull();
    expect(result.current.tenants).toEqual([
      {
        tenantId: "acme-corp",
        callCount: 18,
        totalTokens: 9500,
        costUsd: 1.75,
        avgLatencyMs: 240,
        topModel: "gemini-2.5-pro",
      },
    ]);
  });

  it("handles empty tenant list and time range changes", async () => {
    fetchMock.mockResolvedValue({
      ok: true,
      json: async () => ({ tenants: [] }),
    });

    const { result } = renderHook(() => useTenantLeaderboard());

    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });

    expect(result.current.tenants).toEqual([]);

    act(() => {
      result.current.setTimeRange("24h");
    });

    await waitFor(() => {
      expect(fetchMock).toHaveBeenCalledTimes(2);
    });
    expect(result.current.timeRange).toBe("24h");
  });

  it("surfaces JSON error message on failed response", async () => {
    fetchMock.mockResolvedValue({
      ok: false,
      status: 403,
      statusText: "Forbidden",
      json: async () => ({ error: "tenant leaderboard is admin-only" }),
    });

    const { result } = renderHook(() => useTenantLeaderboard());

    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });

    expect(result.current.error).toBe("tenant leaderboard is admin-only");
  });

  it("falls back to HTTP status when error body is not JSON", async () => {
    fetchMock.mockResolvedValue({
      ok: false,
      status: 500,
      statusText: "Internal Server Error",
      json: async () => {
        throw new Error("not json");
      },
    });

    const { result } = renderHook(() => useTenantLeaderboard());

    await waitFor(() => {
      expect(result.current.loading).toBe(false);
    });

    expect(result.current.error).toBe("HTTP 500: Internal Server Error");
  });
});
