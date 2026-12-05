import { iflString } from "./iflClause";

export interface HistoricalRange {
  since: string;
  until: string;
}

export function localInput(iso: string) {
  const date = new Date(iso);
  return new Date(date.getTime() - date.getTimezoneOffset() * 60_000).toISOString().slice(0, 23);
}

export function rangeLabel(range: HistoricalRange) {
  const format = (iso: string) => new Date(iso).toLocaleString();
  return `${format(range.since)} – ${format(range.until)} (end exclusive)`;
}

export const DEFAULT_LIVE_MINUTES = 15;

export function trailingRange(minutes: number, now = Date.now()): HistoricalRange {
  return { since: new Date(now - minutes * 60_000).toISOString(), until: new Date(now).toISOString() };
}

export function precedingRange({ since, until }: HistoricalRange): HistoricalRange {
  return { since: new Date(2 * Date.parse(since) - Date.parse(until)).toISOString(), until: since };
}

export function readRange(params: URLSearchParams): HistoricalRange | null {
  const since = params.get("since");
  const until = params.get("until");
  if (!since || !until || !(Date.parse(since) < Date.parse(until))) return null;
  // The hub returns rolling window bounds with sub-millisecond precision.
  const utc = (value: string) => /\.\d{4,9}Z$/.test(value) ? value : new Date(value).toISOString();
  return { since: utc(since), until: utc(until) };
}

export function setRangeParams(params: URLSearchParams, range: HistoricalRange | null) {
  if (range) {
    params.set("since", range.since);
    params.set("until", range.until);
  }
  return params;
}

export function trafficParams(filter: string, range: HistoricalRange | null, extra?: Record<string, string>) {
  const params = setRangeParams(new URLSearchParams(extra), range);
  if (filter) params.set("filter", filter);
  return params;
}

export interface FilterChip {
  kind: "clause" | "protocol" | "status";
  value: string;
}

export interface IncidentQuery {
  base: string;
  chips: FilterChip[];
  range: HistoricalRange | null;
}

export function readIncidentQuery(params: URLSearchParams): IncidentQuery {
  const chips: FilterChip[] = [];
  for (const [param, value] of params) {
    if (!value.trim()) continue;
    if (param === "chip") chips.push({ kind: "clause", value });
    if ((param === "protocol" || param === "status") && !chips.some((chip) => chip.kind === param)) {
      chips.push({ kind: param, value });
    }
  }
  return { base: params.get("filter") ?? "", chips, range: readRange(params) };
}

export function incidentParams({ base, chips, range }: IncidentQuery): URLSearchParams {
  const params = setRangeParams(new URLSearchParams(), range);
  if (base) params.set("filter", base);
  for (const { kind, value } of chips) params.append(kind === "clause" ? "chip" : kind, value);
  return params;
}

export function chipClause({ kind, value }: FilterChip): string {
  return kind === "clause" ? value : `${kind} == ${iflString(value)}`;
}

export function effectiveFilter(base: string, chips: FilterChip[]): string {
  const clauses = [base.trim(), ...chips.map(chipClause)].filter(Boolean);
  return clauses.length > 1 ? clauses.map((clause) => `(${clause})`).join(" and ") : clauses[0] ?? "";
}


// An entry-only link is also used in finding previews, where filter text could
// contain values from captured traffic.
export function incidentLink(search: string, entryId?: string | null): URL {
  const url = new URL(location.pathname, location.origin);
  const params = new URLSearchParams(search);
  if (entryId) params.set("entry", entryId);
  url.search = params.toString();
  return url;
}
