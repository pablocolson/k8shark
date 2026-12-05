import { useState } from "react";

export function ClipboardButton({ text, label }: { text: string; label: string }) {
  const [result, setResult] = useState<{ text: string; ok: boolean }>();
  const current = result?.text === text ? result : undefined;
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text);
      setResult({ text, ok: true });
    } catch {
      setResult({ text, ok: false });
    }
  };

  return (
    <>
      <button type="button" className="toggle" onClick={() => void copy()}>{label}</button>
      <span role="status">{current ? current.ok ? "Copied" : "Clipboard unavailable" : ""}</span>
    </>
  );
}
