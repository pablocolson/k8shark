import { useCallback, useEffect, useState } from "react";
import { trafficParams, type HistoricalRange } from "./query";
import type { GroupSummary } from "./types";

const POLL_MS = 5_000;

export type SummaryGroupBy = "workload" | "namespace" | "src.workload" | "dst.workload";
export type SummarySort = "count" | "errors" | "errorRate" | "p50" | "p95";
export type SummaryOrder = "desc" | "asc";

interface SummaryResponse {
  groupBy: string;
  total: number;
  groups: GroupSummary[] | null;
  totalGroups?: number;
  truncated?: boolean;
}

interface SummaryResult {
  url: string;
  data: SummaryResponse | null;
  updatedAt: number | null;
  error: boolean;
}

export function useSummary(
  filter: string,
  groupBy: SummaryGroupBy,
  range: HistoricalRange | null,
  sort: SummarySort,
  order: SummaryOrder,
  minCount: number
) {
  const params = trafficParams(filter, range, { groupBy, sort, order, minCount: String(minCount) });
  const url = `/api/summary?${params}`;
  const [result, setResult] = useState<SummaryResult | null>(null);
  const [attempt, setAttempt] = useState(0);
  const retry = useCallback(() => setAttempt((previous) => previous + 1), []);

  useEffect(() => {
    const controller = new AbortController();
    let pending = false;
    const load = async () => {
      if (pending) return;
      pending = true;
      try {
        const response = await fetch(url, { signal: controller.signal });
        if (!response.ok) throw new Error(`Hub returned HTTP ${response.status}.`);
        const data: SummaryResponse = await response.json();
        if (!controller.signal.aborted) setResult({ url, data, updatedAt: Date.now(), error: false });
      } catch {
        if (controller.signal.aborted) return;
        setResult((previous) => previous?.url === url
          ? { ...previous, error: true }
          : { url, data: null, updatedAt: null, error: true });
      } finally {
        pending = false;
      }
    };
    void load();
    const id = setInterval(load, POLL_MS);
    return () => {
      controller.abort();
      clearInterval(id);
    };
  }, [url, attempt]);

  return { result: result?.url === url ? result : null, retry };
}
