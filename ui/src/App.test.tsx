import { fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { App } from "./App";
import type { Entry } from "./types";

const entry: Entry = {
  id: "demo/1",
  protocol: "http",
  timestamp: "2026-01-01T10:01:00.000Z",
  elapsedMs: 42,
  node: "demo",
  src: { ip: "10.0.0.1", port: 9000 },
  dst: { ip: "10.0.0.2", port: 80, name: "backend", namespace: "shop" },
  request: { summary: "GET /cart" },
  response: {},
  status: "success",
  statusCode: 200,

  traceId: "trace-a",
};

const range = { since: "2026-01-01T10:00:00.000Z", until: "2026-01-01T10:05:00.000Z" };

beforeEach(() => {
  class Socket { close() {} }
  vi.stubGlobal("WebSocket", Socket);
  vi.stubGlobal("fetch", vi.fn((url: string) => {
    if (url === "/api/entry/demo%2F1") return Promise.resolve(Response.json(entry));
    if (url.startsWith("/api/entries?")) return Promise.resolve(Response.json([entry]));
    if (url === "/api/stats/history") return Promise.resolve(Response.json([]));
    return Promise.resolve(new Response(null, { status: 404 }));
  }));
});

afterEach(() => {
  history.replaceState(null, "", "/");
  vi.unstubAllGlobals();
});

it("narrows a permalink query with a removable destination chip while keeping its range", async () => {
  const base = "protocol == http or protocol == dns";
  history.replaceState(null, "", `?${new URLSearchParams({ ...range, filter: base, entry: entry.id })}`);
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: "Filter to destination" }));

  const chip = 'dst.name == "backend" and dst.namespace == "shop"';
  const remove = screen.getByRole("button", { name: `Remove filter ${chip}` });
  expect(screen.getByRole("combobox")).toHaveValue(base);
  const params = new URLSearchParams(location.search);
  expect(params.get("chip")).toBe(chip);
  expect(params.get("since")).toBe(range.since);
  expect(params.get("until")).toBe(range.until);
  await waitFor(() => {
    const calls = vi.mocked(fetch).mock.calls.map(([url]) => new URL(String(url), location.origin));
    expect(calls.some((url) => url.pathname === "/api/entries" &&
      url.searchParams.get("filter") === `(${base}) and (${chip})`)).toBe(true);
  });

  fireEvent.click(remove);
  expect(new URLSearchParams(location.search).has("chip")).toBe(false);
  expect(screen.getByRole("combobox")).toHaveFocus();
});

it("opens a trace across the retained history and restores the previous scope", async () => {
  const params = new URLSearchParams({ ...range, filter: "A or B", status: "error", entry: entry.id });
  history.replaceState(null, "", `?${params}`);
  render(<App />);
  fireEvent.click(await screen.findByRole("button", { name: "Open whole trace" }));

  const trace = new URLSearchParams(location.search);
  expect(trace.get("filter")).toBe('trace.id == "trace-a"');
  expect(trace.has("since")).toBe(false);
  expect(trace.has("status")).toBe(false);
  fireEvent.click(screen.getByRole("button", { name: "Restore previous scope" }));

  const restored = new URLSearchParams(location.search);
  for (const key of ["since", "until", "filter", "status"]) expect(restored.get(key)).toBe(params.get(key));
});

it("opens the slowest requests in List with the same window and filter", async () => {
  const params = new URLSearchParams({ ...range, filter: "protocol == http", view: "top" });
  history.replaceState(null, "", `?${params}`);
  render(<App />);
  fireEvent.click(screen.getByRole("button", { name: "Slowest requests" }));

  await screen.findByRole("button", { name: "Return to recent entries" });
  const calls = vi.mocked(fetch).mock.calls.map(([url]) => new URL(String(url), location.origin));
  const sorted = calls.find((url) => url.pathname === "/api/entries" && url.searchParams.get("sort") === "elapsedMs");
  expect(sorted?.searchParams.get("order")).toBe("desc");
  for (const key of ["since", "until", "filter"]) expect(sorted?.searchParams.get(key)).toBe(params.get(key));
  expect(screen.queryByRole("button", { name: "load older" })).not.toBeInTheDocument();
});
