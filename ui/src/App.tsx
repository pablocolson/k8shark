import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { effectiveFilter, incidentParams, readIncidentQuery, type HistoricalRange, type IncidentQuery } from "./query";
import { RangeBar } from "./components/RangeBar";
import { useHub } from "./useHub";
import { useCaptureSession } from "./useCaptureSession";
import { StatsHeader } from "./components/StatsHeader";
import { FilterBar } from "./components/FilterBar";
import { Timeline } from "./components/Timeline";
import { TrafficTable } from "./components/TrafficTable";
import { TrafficEmptyState } from "./components/TrafficEmptyState";
import { EntryDetail } from "./components/EntryDetail";
import { ServiceMap } from "./components/ServiceMap";
import { FailuresView } from "./components/FailuresView";
import { TrafficDiffView } from "./components/TrafficDiffView";
import { TopView } from "./components/TopView";
import { CompareView } from "./components/CompareView";
import { PoliciesView } from "./components/PoliciesView";
import { NamespacesView } from "./components/NamespacesView";
import { KonamiShark } from "./components/KonamiShark";
import { isTypingTarget } from "./dom";
import type { Entry, TrafficDiffWindows } from "./types";

type View = "list" | "map" | "top" | "policies" | "namespaces" | "failures" | "compare";

// parseView maps the ?view= query param to a View, defaulting to the list.
function parseView(search: string): View {
  const v = new URLSearchParams(search).get("view");
  return v === "map" || v === "top" || v === "policies" || v === "namespaces" || v === "failures" || v === "compare" ? v : "list";
}

function focusFilter() {
  document.getElementById("filter-input")?.focus();
}

export function App() {
  const [query, setQuery] = useState(() => readIncidentQuery(new URLSearchParams(location.search)));
  const { base, chips, range } = query;
  const [previousQuery, setPreviousQuery] = useState<IncidentQuery | null>(null);
  const filter = useMemo(() => effectiveFilter(base, chips), [base, chips]);
  const [view, setView] = useState<View>(() => parseView(location.search));
  const [slowest, setSlowest] = useState(() => new URLSearchParams(location.search).get("sort") === "elapsedMs");
  const ranked = view === "list" && slowest;
  const hub = useHub(filter, range, ranked);
  const capture = useCaptureSession();
  const { paused, setPaused } = hub;
  const [pendingEntry, setPendingEntry] = useState(() => new URLSearchParams(location.search).get("entry"));
  const [selected, setSelected] = useState<Entry | null>(null);
  const [pinned, setPinned] = useState<Entry[]>([]);
  const [showCompare, setShowCompare] = useState(false);

  // Selecting a row to read its detail auto-pauses the live stream (unless
  // already paused), so the table doesn't keep scrolling out from under
  // whatever you're analyzing; closing the panel resumes it. autoPausedRef
  // tracks whether the *current* pause came from that auto-pause rather than
  // an explicit user choice, so closing the panel only resumes what selecting
  // it paused — a pause the user set manually (button, spacebar) before or
  // during selection is left alone.
  const autoPausedRef = useRef(false);
  const detailTriggerRef = useRef<HTMLElement | null>(null);

  const selectEntry = useCallback(
    (e: Entry) => {
      if (document.activeElement instanceof HTMLElement) detailTriggerRef.current = document.activeElement;
      if (!range && !ranked && !paused) {
        autoPausedRef.current = true;
        setPaused(true);
      }
      setPendingEntry(null);
      setSelected(e);
    },
    [paused, range, ranked, setPaused]
  );

  const closeSelection = useCallback(() => {
    setPendingEntry(null);
    setSelected(null);
    if (autoPausedRef.current) {
      autoPausedRef.current = false;
      setPaused(false);
    }
  }, [setPaused]);

  const closeDetail = useCallback(() => {
    closeSelection();
    const trigger = detailTriggerRef.current;
    if (trigger?.isConnected && trigger !== document.body) trigger.focus();
    else focusFilter();
  }, [closeSelection]);

  // Any explicit pause/resume (button or spacebar) takes ownership away from
  // the auto-pause bookkeeping above, so closing the detail panel afterward
  // won't override what the user just chose.
  const togglePauseManual = useCallback(() => {
    autoPausedRef.current = false;
    setPaused(!paused);
  }, [paused, setPaused]);

  // Pin up to two entries for the compare view; pinning a third drops the
  // oldest pin. Pinning holds a snapshot of the entry, not just its id, so a
  // pin survives the entry aging out of the live buffer.
  //
  // Every callback handed down from here is a useCallback with no (or only
  // rarely-changing) dependencies. App re-renders on every rAF flush of the
  // live stream, so a fresh closure per render would change a prop identity
  // 60x/s and defeat the memo() on TrafficTable — and, through onTogglePin,
  // the memo() on every single Row inside it.
  const togglePin = useCallback((e: Entry) => {
    setPinned((prev) => {
      if (prev.some((p) => p.id === e.id)) return prev.filter((p) => p.id !== e.id);
      if (prev.length >= 2) return [prev[1], e];
      return [...prev, e];
    });
  }, []);

  const openCompare = useCallback(() => setShowCompare(true), []);
  const closeCompare = useCallback(() => setShowCompare(false), []);

  const onApply = useCallback(
    (f: string) => {
      setQuery((current) => ({ ...current, base: f }));
      closeSelection();
    },
    [closeSelection]
  );

  const resetSelectionAndPause = useCallback(() => {
    closeSelection();
    setPaused(false);
  }, [closeSelection, setPaused]);

  const changeRange = useCallback((next: HistoricalRange | null) => {
    resetSelectionAndPause();
    setQuery((current) => ({ ...current, range: next }));
    if (!next) setSlowest(false);
  }, [resetSelectionAndPause]);
  const selectRange = useCallback((since: string, until: string) => changeRange({ since, until }), [changeRange]);

  // Resolve a ?entry=<id> permalink on first load. Not necessarily in the
  // live/replayed buffer yet (or ever, if it aged out) — fetch it directly.
  useEffect(() => {
    if (!pendingEntry) return;
    const controller = new AbortController();
    fetch(`/api/entry/${encodeURIComponent(pendingEntry)}`, { signal: controller.signal })
      .then((r) => (r.ok ? r.json() : null))
      .then((e) => {
        if (!controller.signal.aborted && e) selectEntry(e);
      })
      .catch(() => {})
      .finally(() => {
        if (!controller.signal.aborted) setPendingEntry(null);
      });
    return () => controller.abort();
    // Only fetch when resolving the permalink; selecting can change pause state.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [pendingEntry]);

  // Keep the URL in sync with filter/view/selection so the current view is
  // bookmarkable and shareable, without piling up history entries.
  useEffect(() => {
    const params = incidentParams(query);
    if (view !== "list") params.set("view", view);
    if (ranked) {
      params.set("sort", "elapsedMs");
      params.set("order", "desc");
    }
    const id = selected?.id ?? pendingEntry;
    if (id) params.set("entry", id);
    const qs = params.toString();
    history.replaceState(null, "", qs ? `${location.pathname}?${qs}` : location.pathname);
  }, [query, view, ranked, selected, pendingEntry]);

  const activeProto = chips.find((chip) => chip.kind === "protocol")?.value;
  const activeStatus = chips.find((chip) => chip.kind === "status")?.value;

  const toggleHeaderChip = useCallback((kind: "protocol" | "status", value: string) => {
    setQuery((current) => {
      const active = current.chips.find((chip) => chip.kind === kind);
      const rest = current.chips.filter((chip) => chip.kind !== kind);
      return { ...current, chips: active?.value === value ? rest : [...rest, { kind, value }] };
    });
    closeSelection();
  }, [closeSelection]);
  const onProtoClick = useCallback((value: string) => toggleHeaderChip("protocol", value), [toggleHeaderChip]);
  const onStatusClick = useCallback((value: string) => toggleHeaderChip("status", value), [toggleHeaderChip]);

  const removeChip = useCallback((index: number) => {
    setQuery((current) => ({ ...current, chips: current.chips.filter((_, i) => i !== index) }));
    closeSelection();
    focusFilter();
  }, [closeSelection]);

  const clearFilter = useCallback(() => {
    setQuery((current) => ({ ...current, base: "", chips: [] }));
    closeSelection();
    focusFilter();
  }, [closeSelection]);

  const openTrace = useCallback((clause: string) => {
    setPreviousQuery((previous) => previous ?? query);
    resetSelectionAndPause();
    setQuery({ base: clause, chips: [], range: null });
    setSlowest(false);
    focusFilter();
  }, [resetSelectionAndPause, query]);

  const restoreQuery = useCallback(() => {
    if (!previousQuery) return;
    resetSelectionAndPause();
    setQuery(previousQuery);
    setPreviousQuery(null);
    focusFilter();
  }, [resetSelectionAndPause, previousQuery]);

  // Global shortcuts: "/" focuses the filter (unless already typing
  // somewhere), space toggles pause (only when nothing specific has focus,
  // so it doesn't fight a focused row/button's own Space handling), Escape
  // closes the detail panel.
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "/" && !isTypingTarget(e.target)) {
        e.preventDefault();
        focusFilter();
      } else if (e.key === " " && !range && !ranked && document.activeElement === document.body) {
        e.preventDefault();
        autoPausedRef.current = false;
        setPaused(!paused);
      } else if (e.key === "Escape" && selected && !e.defaultPrevented) {
        closeDetail();
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [paused, range, ranked, setPaused, selected, closeDetail]);

  // Keep the selected entry object in sync with the freshest list reference.
  //
  // Deliberately a plain find(), gated on there being a selection at all: this
  // used to build an id→entry Map over the whole buffer (UI-8), which re-indexed
  // 2k–10k entries on every rAF flush — hub.entries gets a fresh identity each
  // frame — purely to resolve the single id we already hold. Don't re-add the
  // Map: one linear scan of a fresh array is strictly cheaper than building an
  // index over it, and with nothing selected we do no work at all. The
  // `?? selected` fallback is load-bearing: a ?entry= permalink resolves an
  // entry that may never be in the live buffer (see the fetch effect above).
  const selectedLive = useMemo(
    () => (selected ? hub.entries.find((e) => e.id === selected.id) ?? selected : null),
    [selected, hub.entries]
  );

  const pinnedIds = useMemo(() => new Set(pinned.map((p) => p.id)), [pinned]);

  // Applying a clause from the map/top views also switches back to the list.
  // Memoised for the same reason as the callbacks above: ServiceMap memoises
  // its node subcomponents on this identity.
  const applyClauseAndShowList = useCallback(
    (clause: string) => {
      setQuery((current) => current.chips.some((chip) => chip.kind === "clause" && chip.value === clause)
        ? current : { ...current, chips: [...current.chips, { kind: "clause", value: clause }] });
      closeSelection();
      setView("list");
      focusFilter();
    },
    [closeSelection]
  );

  const openFailureExamples = useCallback((clause: string, id?: string) => {
    setSlowest(false);
    applyClauseAndShowList(clause);
    if (id) setPendingEntry(id);
  }, [applyClauseAndShowList]);

  const [comparison, setComparison] = useState<(TrafficDiffWindows & { clause: string }) | null>(null);
  const openComparisonEntries = useCallback((clause: string, windows: TrafficDiffWindows) => {
    // Capture the bounds used by the hub when pivoting out of a rolling window.
    const current = range ?? windows.current;
    setComparison({ ...windows, current, clause });
    setSlowest(false);
    changeRange(current);
    applyClauseAndShowList(clause);
  }, [range, changeRange, applyClauseAndShowList]);

  const otherComparisonRange = comparison && view === "list" &&
    chips.some((chip) => chip.kind === "clause" && chip.value === comparison.clause)
    ? range === comparison.current ? comparison.baseline : range === comparison.baseline ? comparison.current : null
    : null;

  const openSlowest = useCallback(() => {
    resetSelectionAndPause();
    setSlowest(true);
    setView("list");
    focusFilter();
  }, [resetSelectionAndPause]);

  const returnToRecent = useCallback(() => {
    closeSelection();
    setSlowest(false);
    focusFilter();
  }, [closeSelection]);

  const emptyState = hub.entries.length === 0 && (
    <TrafficEmptyState
      requestError={hub.requestError}
      retry={hub.refreshSnapshot}
      loading={hub.loadingRange}
      session={capture.session}
      startCapture={() => { if (capture.session) void capture.start(capture.session.defaultDuration); }}
      filter={filter}
      filterError={hub.filterError}
      clearFilter={clearFilter}
      fixedRange={!!range}
      connected={hub.connected}
      paused={hub.paused}
    />
  );
  const showNamespaceEntries = useCallback(
    (clause: string, bounds: HistoricalRange) => {
      changeRange(bounds);
      setSlowest(false);
      applyClauseAndShowList(clause);
    },
    [applyClauseAndShowList, changeRange]
  );

  return (
    <div className="app">
      <KonamiShark />
      <StatsHeader
        stats={hub.stats}
        statsHistory={hub.statsHistory}
        connected={hub.connected}
        capture={capture}
        onProtoClick={onProtoClick}
        activeProto={activeProto}
        onStatusClick={onStatusClick}
        activeStatus={activeStatus}
      />
      <FilterBar
        value={base}
        effectiveFilter={filter}
        chips={chips}
        onRemoveChip={removeChip}
        onClearFilter={clearFilter}
        onRestoreQuery={previousQuery ? restoreQuery : undefined}
        onApply={onApply}
        paused={hub.paused}
        pausedCount={hub.pausedCount}
        onTogglePause={togglePauseManual}
        onClear={hub.clear}
        view={view}
        onViewChange={setView}
        count={hub.entries.length}
        truncated={hub.truncated}
        filterError={hub.filterError}
        entries={hub.entries}
        historicalRange={range}
        ranked={ranked}
      />
      <RangeBar range={range} onChange={changeRange}
        comparisonSwitch={otherComparisonRange ? {
          label: range === comparison?.current ? "Switch to baseline window" : "Switch to current window",
          onClick: () => changeRange(otherComparisonRange),
        } : undefined} />
      <Timeline filter={filter} onRangeSelect={selectRange} />
      {view === "list" ? (
        <div className="main split">
          <TrafficTable
            entries={hub.entries}
            selectedId={selectedLive?.id ?? null}
            onSelect={selectEntry}
            onLoadOlder={hub.loadOlder}
            loadingOlder={hub.loadingOlder}
            noMoreHistory={hub.noMoreHistory}
            pinnedIds={pinnedIds}
            onTogglePin={togglePin}
            onCompare={openCompare}
            onReturnToRecent={ranked ? returnToRecent : undefined}
            onRefreshRanking={ranked ? hub.refreshSnapshot : undefined}
            emptyState={emptyState}
            olderError={hub.olderError}
          />
          {selectedLive && (
            <EntryDetail entry={selectedLive} onClose={closeDetail} onApply={applyClauseAndShowList} onOpenTrace={openTrace} />
          )}
          {showCompare && pinned.length === 2 && (
            <CompareView a={pinned[0]} b={pinned[1]} onClose={closeCompare} />
          )}
        </div>
      ) : view === "map" ? (
        <div className="main">
          {range && (hub.loadingRange || hub.requestError)
            ? <div className="map-empty">{emptyState}</div>
            : <ServiceMap entries={hub.entries} fixedRange={!!range} onNodeClick={applyClauseAndShowList} />}
        </div>
      ) : view === "policies" ? (
        <div className="main">
          <PoliciesView onApply={applyClauseAndShowList} />
        </div>
      ) : view === "compare" ? (
        <div className="main">
          <TrafficDiffView filter={filter} range={range} onPivot={openComparisonEntries} />
        </div>
      ) : view === "failures" ? (
        <div className="main">
          <FailuresView filter={filter} range={range} onExamples={openFailureExamples} />
        </div>
      ) : view === "namespaces" ? (
        <div className="main">
          <NamespacesView filter={filter} range={range} onApply={showNamespaceEntries} />
        </div>
      ) : (
        <div className="main">
          <TopView filter={filter} range={range} onApply={applyClauseAndShowList} onSlowestRequests={openSlowest} />
        </div>
      )}
    </div>
  );
}
