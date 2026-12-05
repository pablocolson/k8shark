import { useState } from "react";
import { localInput, rangeLabel, type HistoricalRange } from "../query";

export type Baseline = "previous" | HistoricalRange | null;

export function BaselineControl({ value, previous, onChange, allowNone = false }: {
  value: Baseline;
  previous: () => HistoricalRange;
  onChange: (value: Baseline) => void;
  allowNone?: boolean;
}) {
  const [error, setError] = useState("");
  const custom = value !== null && value !== "previous" ? value : null;

  return (
    <>
      <label>
        Baseline{" "}
        <select value={value === null ? "none" : value === "previous" ? value : "custom"} onChange={(event) => {
          setError("");
          const mode = event.target.value;
          onChange(mode === "none" ? null : mode === "previous" ? "previous" : previous());
        }}>
          {allowNone && <option value="none">None</option>}
          <option value="previous">Previous window of equal length</option>
          <option value="custom">Custom</option>
        </select>
      </label>
      {custom && (
        <form className="baseline-form" key={custom.since + custom.until} onSubmit={(event) => {
          event.preventDefault();
          const fields = new FormData(event.currentTarget);
          const start = new Date(String(fields.get("start")));
          const end = new Date(String(fields.get("end")));
          if (!(start < end)) {
            setError("Enter a baseline end time after the start.");
            return;
          }
          setError("");
          onChange({ since: start.toISOString(), until: end.toISOString() });
        }}>
          <label>Baseline start <input name="start" type="datetime-local" step="0.001" required defaultValue={localInput(custom.since)} /></label>
          <label>Baseline end <input name="end" type="datetime-local" step="0.001" required defaultValue={localInput(custom.until)} /></label>
          <button type="submit" className="toggle">Apply baseline</button>
          {error && <span role="alert">{error}</span>}
        </form>
      )}
      {custom && <span className="top-total">Baseline used · {rangeLabel(custom)}</span>}
    </>
  );
}
