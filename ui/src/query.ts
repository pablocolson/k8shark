export interface HistoricalRange {
  since: string;
  until: string;
}

export function readRange(params: URLSearchParams): HistoricalRange | null {
  const since = params.get("since");
  const until = params.get("until");
  if (!since || !until || !(Date.parse(since) < Date.parse(until))) return null;
  return { since: new Date(since).toISOString(), until: new Date(until).toISOString() };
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
