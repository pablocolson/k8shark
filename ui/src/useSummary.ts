import { useEffect, useState } from "react";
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

export function useSummary(
  filter: string,
  groupBy: SummaryGroupBy,
  range: HistoricalRange | null,
  sort: SummarySort,
  order: SummaryOrder,
  minCount: number
): SummaryResponse | null {
  const params = trafficParams(filter, range, { groupBy, sort, order, minCount: String(minCount) });
  const url = `/api/summary?${params}`;
  const [result, setResult] = useState<{ url: string; data: SummaryResponse } | null>(null);

  useEffect(() => {
    const controller = new AbortController();
    let pending = false;
    const load = async () => {
      if (pending) return;
      pending = true;
      try {
        const response = await fetch(url, { signal: controller.signal });
        if (!response.ok) return;
        const data: SummaryResponse = await response.json();
        if (!controller.signal.aborted) setResult({ url, data });
      } catch {
        // Keep the last response for this query on a transient error.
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
  }, [url]);

  return result?.url === url ? result.data : null;
}
