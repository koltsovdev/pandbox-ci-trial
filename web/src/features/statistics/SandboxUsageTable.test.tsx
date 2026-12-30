// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { useState } from "react";
import { afterEach, expect, it, vi } from "vitest";
import type { Session } from "../../api";
import { SandboxUsageTable, sandboxCountText, type SandboxNavigation } from "./SandboxUsageTable";

afterEach(cleanup);

// Seven sandboxes; the default CPU order keeps their numbers, so the
// preview shows Room 1 to Room 5.
const rows = Array.from({ length: 7 }, (_, index) => {
  const session = { id: `sandbox-${index + 1}`, launch_mode: "headless", title: `Room ${index + 1}` } as Session;
  return {
    id: session.id, session, title: `Room ${index + 1}`,
    compute: { vcpu: (7 - index) / 4, memory_bytes: 2 ** 30, uptime_seconds: 60 },
    disk: { bytes: 2 ** 30, unknown_objects: 0 },
  };
});

function Table({ navigation = { open: () => true } }: { navigation?: SandboxNavigation }) {
  const [id, select] = useState<string>();
  return <SandboxUsageTable rows={rows} counts={{ running: 7, total: 7 }} selection={{ id, select }} navigation={navigation}
    readings={{ hasReadings: true, hasCompute: true }} />;
}

const sandbox = (name: string) => screen.queryByRole("button", { name });

it("keeps focus on a visible row when the cleared selection leaves the preview", () => {
  render(<Table />);
  fireEvent.click(screen.getByRole("button", { name: "Show all 7 sandboxes" }));
  fireEvent.click(sandbox("Room 7")!);
  fireEvent.click(screen.getByRole("button", { name: "Show fewer" }));
  // The selection stays in the table past the preview.
  expect(sandbox("Room 7")).toHaveAttribute("aria-pressed", "true");
  fireEvent.click(screen.getByRole("button", { name: "Clear selection" }));
  expect(sandbox("Room 7")).toBeNull();
  expect(sandbox("Room 5")).toHaveFocus();
});

it("returns focus to a cleared row that stays in the preview", () => {
  render(<Table />);
  fireEvent.click(sandbox("Room 2")!);
  fireEvent.click(screen.getByRole("button", { name: "Clear selection" }));
  expect(sandbox("Room 2")).toHaveFocus();
  expect(sandbox("Room 2")).toHaveAttribute("aria-pressed", "false");
});

it("opens the selected sandbox through the navigation it is given", () => {
  const open = vi.fn(() => false);
  render(<Table navigation={{ open }} />);
  fireEvent.click(sandbox("Room 3")!);
  fireEvent.click(screen.getByRole("button", { name: "Open sandbox" }));
  expect(open).toHaveBeenCalledWith(rows[2].session);
});

it("shows CPU with the precision of the Resources summary", () => {
  render(<Table />);
  expect(screen.getByRole("row", { name: /Room 1/ })).toHaveTextContent("1.75 vCPU");
  expect(screen.getByRole("row", { name: /Room 4/ })).toHaveTextContent("1 vCPU");
});

it("names sandboxes in the singular and plural, also with an unknown running count", () => {
  expect(sandboxCountText({ running: 1, total: 1 })).toBe("1 of 1 sandbox running");
  expect(sandboxCountText({ running: 2, total: 5 })).toBe("2 of 5 sandboxes running");
  expect(sandboxCountText({ total: 1 })).toBe("1 sandbox");
  expect(sandboxCountText({ total: 0 })).toBe("0 sandboxes");
});
