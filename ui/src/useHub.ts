import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { invalidateDetail, skipPausedFrame } from "./entryDetail";
import { trafficParams, type HistoricalRange } from "./query";
import type { Entry, Envelope, Stats, StatsPoint } from "./types";

export const MAX_ENTRIES = 2000;

// Mirrors the hub's statsHistoryCap (server.go) so the client-side rolling
// history the front appends to (on top of the hydrated server history) stays
// bounded the same way.
const STATS_HISTORY_CAP = 300;

// Reconnect backoff: exponential with jitter, capped, reset on a healthy open.
const BACKOFF_BASE = 1000;
const BACKOFF_FACTOR = 2;
const BACKOFF_MAX = 15000;

// Flush cadence used in place of requestAnimationFrame while the document is
// hidden. Browsers throttle background setTimeout (typically to ~1/s) but,
// unlike rAF, never fully suspend it — see the comment on scheduleFlush.
const HIDDEN_FLUSH_INTERVAL_MS = 250;

// wsURL builds the hub WebSocket URL from the current origin. Works behind
// nginx (in-cluster) and behind the vite dev proxy (local).
// view=compact asks for table rows instead of full entries; a hub that predates
// it ignores the parameter and keeps sending full entries.
function wsURL(filter: string): string {
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const q = filter ? `&filter=${encodeURIComponent(filter)}` : "";
  return `${proto}//${location.host}/ws?view=compact${q}`;
}

export interface HubState {
  entries: Entry[];
  stats: Stats | null;
  connected: boolean;
  paused: boolean;
  pausedCount: number;
  setPaused: (p: boolean) => void;
  clear: () => void;
  filterError: string | null;
  truncated: boolean;
  loadOlder: () => void;
  loadingOlder: boolean;
  noMoreHistory: boolean;
  statsHistory: StatsPoint[];
  loadingRange: boolean;
  refreshSnapshot: () => void;
  requestError: string | null;
  olderError: string | null;
}

async function fetchEntries(query: URLSearchParams, signal: AbortSignal): Promise<Entry[]> {
  const response = await fetch(`/api/entries?${query}`, { signal });
  if (!response.ok) {
    const message = response.status === 400 ? (await response.text()).trim() : "";
    throw new Error(message || `Hub returned HTTP ${response.status}.`);
  }
  return (await response.json()) ?? [];
}

function errorMessage(error: unknown): string {
  return error instanceof Error ? error.message : "Unable to load entries.";
}

// flushUpdater builds the setEntries updater one flush uses: prepend this
// frame's batch (already newest-first) and trim to the cap. Factored out of
// flush() — and exported — purely so it can be invoked repeatedly in a test:
// React treats an updater as a pure function of `prev` and may call it more
// than once for a single update, so it must not mutate the captured batch.
// (This used to end up doing `batch.reverse().concat(prev)`, which silently
// re-ordered the batch oldest-first on the second call.)
function correctionRank(entry: Entry): number {
  return (entry.httpStreamRevision ? 2 : 0) + (entry.appsec ? 1 : 0);
}

export function flushUpdater(batch: Entry[], cap: number, removed = new Set<string>()): (prev: Entry[]) => Entry[] {
  const corrections = new Map<string, Entry>();
  for (const e of batch) {
    const previous = corrections.get(e.id);
    const rank = correctionRank(e);
    if (rank > (previous ? correctionRank(previous) : 0)) corrections.set(e.id, e);
  }
  return (prev) => {
    if (removed.size) prev = prev.filter((e) => !removed.has(e.id));
    let next: Entry[];
    if (corrections.size === 0 && !prev.some((e) => correctionRank(e))) {
      next = (removed.size ? batch.filter((e) => !removed.has(e.id)) : batch).concat(prev);
    } else {
      // The hub publishes a verdict as a second copy, not a second capture.
      // Keep rows already on screen in place; a verdict can also be the
      // first copy to match the viewer's filter.
      const placed = new Set<string>();
      const updated = prev.map((e) => {
        const correction = corrections.get(e.id);
        if (correction || correctionRank(e)) placed.add(e.id);
        return correction && correctionRank(correction) >= correctionRank(e) ? correction : e;
      });
      next = [];
      for (const e of batch) {
        if (placed.has(e.id) || removed.has(e.id)) continue;
        const correction = corrections.get(e.id);
        if (correction) placed.add(e.id);
        next.push(correction ?? e);
      }
      next = next.concat(updated);
    }
    if (next.length > cap) next.length = cap;
    return next;
  };
}

// useHub owns the live connection: it streams entries, keeps a bounded rolling
// buffer, tracks stats, and loads fixed-range and ranked snapshots from REST.
export function useHub(filter: string, range: HistoricalRange | null = null, ranked = false): HubState {
  const useSnapshot = !!range || ranked;
  // Snapshot views still need live header stats. A match-none subscription
  // keeps the WebSocket open without streaming entries into the REST results.
  const liveFilter = useSnapshot ? "protocol == http and protocol != http" : filter;
  const [entries, setEntries] = useState<Entry[]>([]);
  const [stats, setStats] = useState<Stats | null>(null);
  const [connected, setConnected] = useState(false);
  const [paused, setPaused] = useState(false);
  // Entries that arrived while paused, dropped rather than buffered — surfaced
  // as a count so pausing doesn't silently hide how much traffic went by.
  const [pausedCount, setPausedCount] = useState(0);
  const [filterError, setFilterError] = useState<string | null>(null);
  // True once the client-side buffer has evicted an entry for exceeding
  // MAX_ENTRIES, so the UI can say "showing latest N" instead of implying a
  // complete result set.
  const [truncated, setTruncated] = useState(false);
  const [loadingOlder, setLoadingOlder] = useState(false);
  const [noMoreHistory, setNoMoreHistory] = useState(false);
  const [statsHistory, setStatsHistory] = useState<StatsPoint[]>([]);
  const [loadingRange, setLoadingRange] = useState(false);
  const [snapshotRequest, setSnapshotRequest] = useState(0);
  const [requestError, setRequestError] = useState<string | null>(null);
  const [olderError, setOlderError] = useState<string | null>(null);
  const refreshSnapshot = useCallback(() => setSnapshotRequest((count) => count + 1), []);
  // The effective cap live flushes trim to. Starts at MAX_ENTRIES but is
  // raised by loadOlder() so a deliberate "load more history" click doesn't
  // get silently trimmed back away by the next live-traffic flush.
  const capRef = useRef(MAX_ENTRIES);

  // Counter baseline captured on clear(): the header then shows counts "since
  // clear" (server totals minus this) instead of "since hub start". statsRef
  // mirrors stats so clear() can snapshot without re-creating on every update.
  const [baseline, setBaseline] = useState<StatsBaseline | null>(null);
  const statsRef = useRef<Stats | null>(null);

  const wsRef = useRef<WebSocket | null>(null);
  const pausedRef = useRef(paused);
  pausedRef.current = paused;
  const restRef = useRef<AbortController | null>(null);
  const backoffRef = useRef(BACKOFF_BASE);

  // Coalesce arriving entries: buffer them and flush to state once per animation
  // frame so a burst of messages triggers a single re-render, not one per entry.
  //
  // Chromium-family browsers fully suspend requestAnimationFrame callbacks for a
  // hidden document (backgrounded tab/window) rather than merely throttling them.
  // If a flush were scheduled via rAF right as the tab goes hidden, it would never
  // fire: frameRef.current stays non-null, scheduleFlush's guard keeps early-
  // returning, and entries pile up in bufRef unflushed for as long as the tab
  // stays hidden. setTimeout is throttled but not suspended in the background
  // (browsers cap it to ~1/s), so we fall back to it whenever the document isn't
  // visible and switch back to rAF once it is.
  const bufRef = useRef<Entry[]>([]);
  const removedRef = useRef(new Set<string>());
  const frameRef = useRef<number | null>(null);
  const frameKindRef = useRef<"raf" | "timeout">("raf");

  // Mirrors the last committed entries.length so flush() can decide whether a
  // batch overflows the cap *outside* the setEntries updater. React treats an
  // updater as a pure function of `prev` and is free to call it more than once
  // for the same update (<StrictMode> deliberately double-invokes it in dev),
  // so the updater must neither mutate its inputs nor call another setState —
  // see flush() below. Worst case this is one flush stale (React commits
  // between frames, so in practice it isn't), which would only delay the
  // "showing latest N" note by a frame.
  const entriesLenRef = useRef(0);
  entriesLenRef.current = entries.length;

  const cancelScheduledFlush = useCallback(() => {
    if (frameRef.current === null) return;
    if (frameKindRef.current === "raf") cancelAnimationFrame(frameRef.current);
    else clearTimeout(frameRef.current);
    frameRef.current = null;
  }, []);

  const scheduleFlush = useCallback(() => {
    if (frameRef.current !== null) return;
    const flush = () => {
      frameRef.current = null;
      const buf = bufRef.current;
      const removed = removedRef.current;
      if (buf.length === 0 && removed.size === 0) return;
      bufRef.current = [];
      removedRef.current = new Set();
      // buf holds this frame's entries oldest-first; newest goes to the front.
      // Reversed here rather than inside the updater because reverse() mutates
      // in place: a second invocation of the updater (StrictMode, dev) would
      // flip the batch back to oldest-first and render it upside down.
      buf.reverse();
      // Likewise hoisted out of the updater — queueing a further state update
      // from inside one is a side effect in what must be a pure function.
      if (entriesLenRef.current + buf.length > capRef.current) setTruncated(true);
      setEntries(flushUpdater(buf, capRef.current, removed));
    };
    if (document.visibilityState === "hidden") {
      frameKindRef.current = "timeout";
      frameRef.current = setTimeout(flush, HIDDEN_FLUSH_INTERVAL_MS) as unknown as number;
    } else {
      frameKindRef.current = "raf";
      frameRef.current = requestAnimationFrame(flush);
    }
  }, []);

  const connect = useCallback((filter: string) => {
    wsRef.current?.close();
    setConnected(false);
    const ws = new WebSocket(wsURL(filter));
    wsRef.current = ws;
    ws.onopen = () => {
      setConnected(true);
      backoffRef.current = BACKOFF_BASE; // healthy connection resets the backoff
    };
    ws.onerror = (ev) => {
      console.error("hub websocket error", ev);
    };
    ws.onclose = () => {
      if (wsRef.current !== ws) return;
      setConnected(false);
      // exponential backoff + jitter, capped, unless this socket was replaced
      const delay = backoffRef.current + Math.random() * BACKOFF_BASE;
      backoffRef.current = Math.min(backoffRef.current * BACKOFF_FACTOR, BACKOFF_MAX);
      setTimeout(() => {
        if (wsRef.current === ws) connect(filter);
      }, delay);
    };
    ws.onmessage = (ev) => {
      if (wsRef.current !== ws) return;
      if (pausedRef.current) {
        const skipped = skipPausedFrame(ev.data);
        if (skipped !== null) {
          setPausedCount((c) => c + skipped);
          return;
        }
      }
      let msg: Envelope;
      try {
        msg = JSON.parse(ev.data);
      } catch {
        return; // ignore a malformed frame rather than throwing in onmessage
      }
      if (msg.type === "stats" && msg.stats) {
        statsRef.current = msg.stats;
        setStats(msg.stats);
        const point: StatsPoint = {
          timestamp: new Date().toISOString(),
          entriesPerSec: msg.stats.entriesPerSec,
          totalEntries: msg.stats.totalEntries,
        };
        setStatsHistory((prev) => {
          const next = prev.concat(point);
          if (next.length > STATS_HISTORY_CAP) next.shift();
          return next;
        });
      } else if (msg.type === "entry" && msg.entry) {
        invalidateDetail(msg.entry.id);
        if (pausedRef.current) {
          setPausedCount((c) => c + 1);
          return;
        }
        removedRef.current.delete(msg.entry.id);
        bufRef.current.push(msg.entry);
        scheduleFlush();
      } else if (msg.type === "entryBatch") {
        // A batch is equivalent to its entries arriving as individual frames,
        // oldest first — feed them through the same buffer/pause path.
        const batch = msg.entries ?? [];
        for (const e of batch) invalidateDetail(e.id);
        for (const id of msg.removedIds ?? []) invalidateDetail(id);
        if (pausedRef.current) {
          setPausedCount((c) => c + batch.length);
          return;
        }
        for (const e of batch) {
          removedRef.current.delete(e.id);
          bufRef.current.push(e);
        }
        for (const id of msg.removedIds ?? []) removedRef.current.add(id);
        scheduleFlush();
      } else if (msg.type === "filterError") {
        setFilterError(msg.error ?? "invalid filter");
      }
    };
  }, [scheduleFlush]);

  // Hydrate history once from the hub's rolling buffer so a fresh page load
  // shows a trend immediately instead of an empty sparkline that only fills
  // in as live "stats" ticks arrive over the next several minutes.
  useEffect(() => {
    fetch("/api/stats/history")
      .then((r) => (r.ok ? r.json() : []))
      .then((points: StatsPoint[]) => setStatsHistory(points))
      .catch(() => {});
  }, []);

  useLayoutEffect(() => {
    connect(liveFilter);
    return () => {
      const ws = wsRef.current;
      wsRef.current = null;
      ws?.close();
      cancelScheduledFlush();
    };
  }, [connect, cancelScheduledFlush, liveFilter]);

  // Keep the scheduled flush mechanism matched to the current visibility
  // state, in both directions: a timeout fallback still pending after the tab
  // comes back to the foreground shouldn't make the user wait out the rest of
  // its (throttled, up to ~1s) interval, and — symmetrically — a rAF still
  // pending right as the tab goes to the background must be migrated to the
  // timeout fallback, since that rAF may never fire once hidden (the whole
  // reason scheduleFlush avoids rAF while hidden in the first place). Either
  // way, cancel and reschedule immediately rather than leaving a stale/stuck
  // timer in place.
  useEffect(() => {
    const onVisibilityChange = () => {
      if (frameRef.current === null) return;
      const wantKind = document.visibilityState === "hidden" ? "timeout" : "raf";
      if (frameKindRef.current === wantKind) return;
      cancelScheduledFlush();
      scheduleFlush();
    };
    document.addEventListener("visibilitychange", onVisibilityChange);
    return () => document.removeEventListener("visibilitychange", onVisibilityChange);
  }, [cancelScheduledFlush, scheduleFlush]);

  // Wraps setPaused so resuming clears the "arrived while paused" count —
  // otherwise it would keep climbing from the previous pause window.
  const togglePause = useCallback((p: boolean) => {
    setPaused(p);
    if (!p) setPausedCount(0);
  }, []);

  // The range and filter identify one REST snapshot. Abort both its first
  // page and any in-flight pagination when the query changes.
  useLayoutEffect(() => {
    const controller = new AbortController();
    restRef.current = controller;
    cancelScheduledFlush();
    bufRef.current = [];
    removedRef.current = new Set();
    setEntries([]);
    setTruncated(false);
    setFilterError(null);
    setNoMoreHistory(false);
    setLoadingOlder(false);
    setRequestError(null);
    setOlderError(null);
    capRef.current = MAX_ENTRIES;
    setLoadingRange(useSnapshot);

    if (useSnapshot) {
      const q = trafficParams(filter, range, ranked
        ? { limit: "1000", sort: "elapsedMs", order: "desc" }
        : { limit: "1000" });
      fetchEntries(q, controller.signal)
        .then((snapshot) => {
          if (!controller.signal.aborted) setEntries(snapshot);
        })
        .catch((error: unknown) => {
          if (!controller.signal.aborted) setRequestError(errorMessage(error));
        })
        .finally(() => {
          if (!controller.signal.aborted) setLoadingRange(false);
        });
    }

    return () => restRef.current?.abort();
  }, [filter, range, ranked, snapshotRequest, useSnapshot, cancelScheduledFlush]);

  const clear = useCallback(() => {
    restRef.current?.abort();
    restRef.current = new AbortController();
    setLoadingOlder(false);
    setLoadingRange(false);
    setRequestError(null);
    setOlderError(null);
    bufRef.current = [];
    removedRef.current = new Set();
    setEntries([]);
    setTruncated(false);
    setNoMoreHistory(false);
    capRef.current = MAX_ENTRIES;
    // Reset the header counters too: snapshot the current totals as the new
    // baseline (workers/rate are live and stay untouched).
    const s = statsRef.current;
    setBaseline(s ? { total: s.totalEntries, byProto: { ...s.byProtocol } } : null);
  }, []);

  // Pages further back than the WS replay/live buffer via the REST history
  // endpoint, anchored on the oldest entry currently shown. Appended results
  // don't get MAX_ENTRIES-trimmed away by the next live flush (capRef is
  // raised to cover them) since the user explicitly asked to see more.
  //
  // Anchors on the entry's Seq (before_seq) when present rather than its id
  // (before): Seq is a plain numeric comparison the hub can apply even once
  // the anchoring entry itself has aged out of the ring buffer, whereas an
  // id-based anchor that's no longer present can't be located at all. Falls
  // back to id for an entry from a hub that predates Seq (seq === 0/absent).
  const loadOlder = useCallback(() => {
    const oldest = entries[entries.length - 1];
    const controller = restRef.current;
    if (ranked || !oldest || loadingOlder || !controller) return;
    setLoadingOlder(true);
    setOlderError(null);
    const q = trafficParams(filter, range,
      oldest.seq ? { before_seq: String(oldest.seq), limit: "200" } : { before: oldest.id, limit: "200" }
    );
    fetchEntries(q, controller.signal)
      .then((older) => {
        if (controller.signal.aborted) return;
        if (!older.length) {
          setNoMoreHistory(true);
          return;
        }
        capRef.current += older.length;
        setEntries((cur) => cur.concat(older));
      })
      .catch((error: unknown) => {
        if (!controller.signal.aborted) setOlderError(errorMessage(error));
      })
      .finally(() => {
        if (!controller.signal.aborted) setLoadingOlder(false);
      });
  }, [entries, filter, loadingOlder, range, ranked]);

  const displayStats = useMemo(() => applyBaseline(stats, baseline), [stats, baseline]);

  return {
    entries,
    stats: displayStats,
    connected,
    paused,
    pausedCount,
    setPaused: togglePause,
    clear,
    filterError,
    truncated,
    loadOlder,
    loadingOlder,
    noMoreHistory,
    statsHistory,
    loadingRange,
    refreshSnapshot,
    requestError,
    olderError,
  };
}

interface StatsBaseline {
  total: number;
  byProto: Record<string, number>;
}

// applyBaseline subtracts the counts captured at the last clear() so the header
// reads "since clear". Protocols with no traffic since clear drop out; rate and
// workers are live values and pass through unchanged.
function applyBaseline(s: Stats | null, base: StatsBaseline | null): Stats | null {
  if (!s || !base) return s;
  const byProtocol: Record<string, number> = {};
  for (const [p, n] of Object.entries(s.byProtocol)) {
    const d = n - (base.byProto[p] ?? 0);
    if (d > 0) byProtocol[p] = d;
  }
  return { ...s, totalEntries: Math.max(0, s.totalEntries - base.total), byProtocol };
}
