import { trafficParams, type HistoricalRange } from "./query";
import type { GroupSummary } from "./types";
import { usePollingJson } from "./usePollingJson";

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
) {
  const params = trafficParams(filter, range, { groupBy, sort, order, minCount: String(minCount) });
  return usePollingJson<SummaryResponse>(`/api/summary?${params}`);
}
