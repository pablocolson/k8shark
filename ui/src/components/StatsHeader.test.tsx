import { render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { StatsHeader } from "./StatsHeader";
import { useCaptureSession } from "../useCaptureSession";

const base = { enabled: true, desiredWorkers: 0, readyWorkers: 0, defaultDuration: "15m", maxDuration: "1h", idleTimeout: "10m" };

function mockHub(session: object) {
  vi.stubGlobal("fetch", vi.fn(async (url: string) => {
    const body = url.startsWith("/api/capture/session") ? session : [];
    return new Response(JSON.stringify(body), { status: 200 });
  }));
}

function HeaderWithCapture() {
  const capture = useCaptureSession();
  return <StatsHeader stats={null} statsHistory={[]} connected capture={capture} />;
}

describe("StatsHeader capture session", () => {
  afterEach(() => vi.unstubAllGlobals());

  it("shows an explicit off state when no worker is scheduled", async () => {
    mockHub({ ...base, state: "stopped" });
    render(<HeaderWithCapture />);
    expect(await screen.findByText("capture off")).toBeTruthy();
    expect(screen.getByRole("button", { name: "start capture" })).toBeTruthy();
  });

  it("tells a running session when it will switch itself off", async () => {
    mockHub({ ...base, state: "running", desiredWorkers: 3, readyWorkers: 3, expiresAt: new Date(Date.now() + 600_000).toISOString() });
    render(<HeaderWithCapture />);
    expect(await screen.findByText(/auto-off after 10m idle/)).toBeTruthy();
    expect(screen.getByRole("button", { name: /stop capture/ })).toBeTruthy();
  });
});
