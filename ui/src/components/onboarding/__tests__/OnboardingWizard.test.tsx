import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { render, screen, fireEvent, waitFor, act } from "@testing-library/react";
import {
  OnboardingWizard,
  openOnboardingWizard,
} from "../OnboardingWizard";

const mockSignIn = vi.fn();
let mockUser: { email: string; id: string; role: string } | null = null;
let mockConfigured = false;

vi.mock("@/components/AuthProvider", () => ({
  useAuth: () => ({
    user: mockUser,
    loading: false,
    configured: mockConfigured,
    signIn: mockSignIn,
    signOut: vi.fn(),
    authError: null,
    clearAuthError: vi.fn(),
  }),
}));

describe("OnboardingWizard (Zero Browser Storage)", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    mockUser = null;
    mockConfigured = false;
    vi.stubGlobal("fetch", vi.fn());
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("stays closed on initial mount when forceOpen is not set", () => {
    const { container } = render(<OnboardingWizard />);
    expect(container.firstChild).toBeNull();
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("renders when forceOpen is true", () => {
    render(<OnboardingWizard forceOpen={true} />);
    expect(screen.getByRole("dialog")).toBeInTheDocument();
    expect(screen.getByText(/Authenticate Your Workspace/i)).toBeInTheDocument();
  });

  it("opens via openOnboardingWizard() custom event and closes on Skip or Finish", async () => {
    render(<OnboardingWizard />);
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    act(() => {
      openOnboardingWizard();
    });

    await waitFor(() => {
      expect(screen.getByRole("dialog")).toBeInTheDocument();
    });

    fireEvent.click(screen.getByRole("button", { name: /next →/i }));
    expect(screen.getByText(/Server Configuration/i)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /skip for now/i }));
    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();

    // Reopening via openOnboardingWizard() resets back to Step 1
    act(() => {
      openOnboardingWizard();
    });

    await waitFor(() => {
      expect(screen.getByRole("dialog")).toBeInTheDocument();
    });
    expect(screen.getByText(/Authenticate Your Workspace/i)).toBeInTheDocument();
  });

  it("displays authenticated user email when signed in", () => {
    mockUser = { email: "alice@example.com", id: "alice@example.com", role: "developer" };
    render(<OnboardingWizard forceOpen={true} />);

    expect(screen.getByText("alice@example.com")).toBeInTheDocument();
    expect(screen.getByText(/● Signed in/i)).toBeInTheDocument();
  });

  it("navigates through steps 1 to 4 using Next button", () => {
    render(<OnboardingWizard forceOpen={true} />);

    expect(screen.getByText(/Authenticate Your Workspace/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /next →/i }));

    expect(screen.getByText(/Server Configuration/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /next →/i }));

    expect(screen.getByText(/Set Up Your Proxy Client/i)).toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: /next →/i }));

    expect(screen.getByText(/Verify Connectivity/i)).toBeInTheDocument();
    expect(screen.getByRole("button", { name: /finish setup ✓/i })).toBeInTheDocument();
  });

  it("switches snippet tabs and copies snippet in Step 3", async () => {
    const writeTextSpy = vi.fn().mockResolvedValue(undefined);
    Object.assign(navigator, {
      clipboard: { writeText: writeTextSpy },
    });

    render(<OnboardingWizard forceOpen={true} />);
    fireEvent.click(screen.getByRole("button", { name: /proxy/i }));
    expect(screen.getByText(/Set Up Your Proxy Client/i)).toBeInTheDocument();

    expect(screen.getByText(/import openai/i)).toBeInTheDocument();

    fireEvent.click(screen.getByRole("button", { name: /curl/i }));
    expect(screen.getAllByText(/curl/i).length).toBeGreaterThan(0);

    const copyButton = screen.getByRole("button", { name: /copy/i });
    fireEvent.click(copyButton);

    await waitFor(() => {
      expect(screen.getByText(/copied!/i)).toBeInTheDocument();
    });
  });

  it("performs connectivity test and displays connected state in Step 4", async () => {
    const mockFetch = vi.fn().mockResolvedValue({
      ok: true,
      status: 200,
    });
    vi.stubGlobal("fetch", mockFetch);

    render(<OnboardingWizard forceOpen={true} />);
    fireEvent.click(screen.getByRole("button", { name: /verify/i }));

    const testButton = screen.getByRole("button", { name: /test connection/i });
    fireEvent.click(testButton);

    await waitFor(() => {
      expect(screen.getByText(/connected successfully!/i)).toBeInTheDocument();
    });

    const finishButton = screen.getByRole("button", { name: /finish setup ✓/i });
    fireEvent.click(finishButton);

    expect(screen.queryByRole("dialog")).not.toBeInTheDocument();
  });

  it("displays error state when connectivity probe fails", async () => {
    const mockFetch = vi.fn().mockResolvedValue({
      ok: false,
      status: 502,
    });
    vi.stubGlobal("fetch", mockFetch);

    render(<OnboardingWizard forceOpen={true} />);
    fireEvent.click(screen.getByRole("button", { name: /verify/i }));

    const testButton = screen.getByRole("button", { name: /test connection/i });
    fireEvent.click(testButton);

    await waitFor(() => {
      expect(screen.getByText(/server returned http 502/i)).toBeInTheDocument();
    });
  });
});
