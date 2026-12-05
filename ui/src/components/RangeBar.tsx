import { memo, useRef, useState } from "react";
import type { HistoricalRange } from "../query";

function localInput(iso: string) {
  const date = new Date(iso);
  return new Date(date.getTime() - date.getTimezoneOffset() * 60_000).toISOString().slice(0, 23);
}

function recentRange(minutes: number): HistoricalRange {
  const now = Date.now();
  return { since: new Date(now - minutes * 60_000).toISOString(), until: new Date(now).toISOString() };
}

function rangeLabel(range: HistoricalRange) {
  const format = (iso: string) => new Date(iso).toLocaleString();
  return `${format(range.since)} – ${format(range.until)} (end exclusive)`;
}

const PRESETS = [[5, "5m"], [15, "15m"], [60, "1h"]] as const;

export const RangeBar = memo(function RangeBar({ range, onChange }: {
  range: HistoricalRange | null;
  onChange: (range: HistoricalRange | null) => void;
}) {
  const [custom, setCustom] = useState(false);
  const [error, setError] = useState("");
  const customButton = useRef<HTMLButtonElement>(null);
  const { since, until } = range ?? (custom ? recentRange(15) : { since: "", until: "" });

  return (
    <div className="range-bar">
      <div className="view-switch" role="group" aria-label="Time range">
        <button type="button" className={range ? "" : "active"} aria-pressed={!range}
          onClick={() => { setCustom(false); onChange(null); }}>
          {range ? "Back to live" : "Live"}
        </button>
        {PRESETS.map(([minutes, label]) => (
          <button type="button" key={minutes} onClick={() => { setCustom(false); onChange(recentRange(minutes)); }}>
            {label}
          </button>
        ))}
        <button type="button" ref={customButton} aria-expanded={custom} aria-controls="custom-range"
          onClick={() => { setError(""); setCustom(!custom); }}>Custom</button>
      </div>
      <span className="label" aria-live="polite">{range ? rangeLabel(range) : "Live traffic"}</span>
      {custom && (
        <form id="custom-range" key={range ? since + until : "live"} onSubmit={(event) => {
          event.preventDefault();
          const fields = new FormData(event.currentTarget);
          const start = new Date(String(fields.get("start")));
          const end = new Date(String(fields.get("end")));
          if (!(start < end)) {
            setError("Enter an end time after the start.");
            return;
          }
          onChange({ since: start.toISOString(), until: end.toISOString() });
          setCustom(false);
          customButton.current?.focus();
        }}>
          <label>Start <input name="start" type="datetime-local" step="0.001" required defaultValue={localInput(since)} /></label>
          <label>End <input name="end" type="datetime-local" step="0.001" required defaultValue={localInput(until)} /></label>
          <button type="submit" className="toggle">Apply range</button>
          {error && <span role="alert">{error}</span>}
        </form>
      )}
    </div>
  );
});
