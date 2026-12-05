import { useEffect, useState } from "react";

export function InvestigationStatus({ error, updatedAt, retry }: {
  error?: boolean;
  updatedAt?: number | null;
  retry: () => void;
}) {
  const [now, setNow] = useState(Date.now);
  useEffect(() => {
    if (updatedAt == null) return;
    const id = setInterval(() => setNow(Date.now()), 1_000);
    return () => clearInterval(id);
  }, [updatedAt]);

  return (
    <>
      {updatedAt != null && (
        <span className="top-total">
          Updated {Math.max(0, Math.floor((now - updatedAt) / 1_000))}s ago
        </span>
      )}
      {error && (
        <div className="traffic-empty">
          <span className="top-stale" role="alert">{updatedAt == null ? "Request failed." : "Stale results · refresh failed."}</span>
          <button type="button" className="toggle" onClick={retry}>Retry</button>
        </div>
      )}
    </>
  );
}
