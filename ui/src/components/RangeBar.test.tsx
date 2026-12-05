import { fireEvent, render, screen } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { RangeBar } from "./RangeBar";

it("applies a keyboard-editable custom range and offers a return to live", () => {
  const onChange = vi.fn();
  const { rerender } = render(<RangeBar range={null} onChange={onChange} />);
  fireEvent.click(screen.getByRole("button", { name: "Custom" }));
  fireEvent.change(screen.getByLabelText("Start"), { target: { value: "2026-01-01T10:00" } });
  fireEvent.change(screen.getByLabelText("End"), { target: { value: "2026-01-01T10:05" } });
  fireEvent.click(screen.getByRole("button", { name: "Apply range" }));
  const range = {
    since: new Date("2026-01-01T10:00").toISOString(),
    until: new Date("2026-01-01T10:05").toISOString(),
  };
  expect(onChange).toHaveBeenLastCalledWith(range);
  expect(screen.getByRole("button", { name: "Custom" })).toHaveFocus();
  rerender(<RangeBar range={range} onChange={onChange} />);
  expect(screen.getByText(/end exclusive/)).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Back to live" }));
  expect(onChange).toHaveBeenLastCalledWith(null);
});
