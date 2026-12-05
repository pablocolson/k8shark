// @vitest-environment jsdom
import { act } from "react-dom/test-utils";
import { createRoot } from "react-dom/client";
import { afterEach, expect, it, vi } from "vitest";
import { useCaptureSession } from "./useCaptureSession";

afterEach(() => {
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it("polls a settled session every 5s and a transition every 2s", async () => {
  vi.useFakeTimers();
  let state = "starting";
  const request = vi.fn(() => Promise.resolve(Response.json({ enabled: true, state })));
  vi.stubGlobal("fetch", request);
  function Harness() {
    useCaptureSession();
    return null;
  }
  const root = createRoot(document.createElement("div"));
  await act(async () => root.render(<Harness />));
  const polls = async (ms: number) => {
    const before = request.mock.calls.length;
    for (let t = 0; t < ms; t += 1000) await act(() => vi.advanceTimersByTimeAsync(1000));
    return request.mock.calls.length - before;
  };

  expect(await polls(10_000)).toBe(5);
  state = "running";
  await polls(2_000); // the poll that observes it
  expect(await polls(10_000)).toBe(2);

  act(() => root.unmount());
});
