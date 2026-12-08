// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, type TimeZoneSettings } from "../../api";
import { DateTime } from "../../ui/DateTime";
import { OwnerTimeZoneProvider, useOwnerTimeZone } from "./OwnerTimeZoneProvider";

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function Controls() {
  const { status, confirmed, save, reload } = useOwnerTimeZone();
  return <>
    <p role="status">{status} {confirmed?.revision}</p>
    <DateTime value="2026-11-20T23:10:23Z" />
    <button onClick={reload}>Reload time zone</button>
    <button onClick={() => void save("Europe/Berlin", confirmed!.revision)}>Save time zone</button>
  </>;
}

it("loads once, applies a confirmed save to its consumers, and preserves it on a failed retry", async () => {
  let load!: (settings: TimeZoneSettings) => void;
  const get = vi.spyOn(api, "timeZoneSettings")
    .mockImplementationOnce(() => new Promise(resolve => { load = resolve; }))
    .mockRejectedValueOnce(new Error("backend unavailable"));
  let finishSave!: (settings: TimeZoneSettings) => void;
  const save = vi.spyOn(api, "saveTimeZoneSettings")
    .mockImplementationOnce(() => new Promise(resolve => { finishSave = resolve; }));
  const view = render(<OwnerTimeZoneProvider><Controls /></OwnerTimeZoneProvider>);
  expect(screen.getByRole("status")).toHaveTextContent("loading");
  expect(screen.getByText("—")).toBeVisible();
  await act(async () => load({ time_zone: "UTC", revision: 0 }));
  expect(screen.getByRole("status")).toHaveTextContent("ready 0");
  expect(screen.getByText("2026-11-20 23:10:23 UTC")).toBeVisible();
  view.rerender(<OwnerTimeZoneProvider><Controls /></OwnerTimeZoneProvider>);
  expect(get).toHaveBeenCalledTimes(1);

  fireEvent.click(screen.getByRole("button", { name: "Save time zone" }));
  expect(save).toHaveBeenCalledWith(0, "Europe/Berlin");
  expect(screen.getByText("2026-11-20 23:10:23 UTC")).toBeVisible();
  await act(async () => finishSave({ time_zone: "Europe/Berlin", revision: 1 }));
  const converted = "2026-11-21 00:10:23 Europe/Berlin (UTC+01:00)";
  expect(screen.getByText(converted)).toBeVisible();
  expect(get).toHaveBeenCalledTimes(1);
  fireEvent.click(screen.getByRole("button", { name: "Reload time zone" }));
  expect(screen.getByText(converted)).toBeVisible();
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("unavailable 1"));
  expect(screen.getByText(converted)).toBeVisible();
});

it("discards a previous owner's outstanding response", async () => {
  let finishOld!: (settings: TimeZoneSettings) => void;
  const get = vi.spyOn(api, "timeZoneSettings")
    .mockImplementationOnce(() => new Promise(resolve => { finishOld = resolve; }))
    .mockResolvedValueOnce({ time_zone: "UTC", revision: 0 });
  const view = render(<OwnerTimeZoneProvider key="first"><Controls /></OwnerTimeZoneProvider>);
  view.rerender(<OwnerTimeZoneProvider key="second"><Controls /></OwnerTimeZoneProvider>);
  expect(get.mock.calls[0][0]?.aborted).toBe(true);
  expect(await screen.findByText("2026-11-20 23:10:23 UTC")).toBeVisible();
  await act(async () => finishOld({ time_zone: "Europe/Berlin", revision: 1 }));
  expect(screen.getByText("2026-11-20 23:10:23 UTC")).toBeVisible();
});

it("keeps a failed first read distinct from UTC and recovers when the workspace regains focus", async () => {
  const get = vi.spyOn(api, "timeZoneSettings")
    .mockRejectedValueOnce(new Error("backend unavailable"))
    .mockResolvedValueOnce({ time_zone: "Europe/Berlin", revision: 1 });
  render(<OwnerTimeZoneProvider><Controls /></OwnerTimeZoneProvider>);
  await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("unavailable"));
  expect(screen.getByText("—")).toBeVisible();
  fireEvent.focus(window);
  expect(await screen.findByText("2026-11-21 00:10:23 Europe/Berlin (UTC+01:00)")).toBeVisible();
  expect(screen.getByRole("status")).toHaveTextContent("ready 1");
  expect(get).toHaveBeenCalledTimes(2);
});

it("updates dates on window focus after the owner changes the zone in another tab", async () => {
  let confirmed = { time_zone: "UTC", revision: 0 };
  const get = vi.spyOn(api, "timeZoneSettings").mockImplementation(async () => confirmed);
  render(<OwnerTimeZoneProvider><Controls /></OwnerTimeZoneProvider>);
  expect(await screen.findByText("2026-11-20 23:10:23 UTC")).toBeVisible();
  expect(screen.getByRole("status")).toHaveTextContent("ready 0");

  confirmed = { time_zone: "Europe/Berlin", revision: 1 };
  fireEvent.focus(window);
  expect(await screen.findByText("2026-11-21 00:10:23 Europe/Berlin (UTC+01:00)")).toBeVisible();
  expect(screen.getByRole("status")).toHaveTextContent("ready 1");
  expect(get).toHaveBeenCalledTimes(2);
});

it("retries when focus arrives as the initial read fails", async () => {
  let failInitial!: (error: Error) => void;
  const get = vi.spyOn(api, "timeZoneSettings")
    .mockImplementationOnce(() => new Promise((_, reject) => { failInitial = reject; }))
    .mockResolvedValueOnce({ time_zone: "Europe/Berlin", revision: 1 });
  render(<OwnerTimeZoneProvider><Controls /></OwnerTimeZoneProvider>);
  expect(get).toHaveBeenCalledTimes(1);
  expect(screen.getByRole("status")).toHaveTextContent("loading");

  await act(async () => {
    failInitial(new Error("backend unavailable"));
    fireEvent.focus(window);
  });

  expect(get).toHaveBeenCalledTimes(2);
  expect(get.mock.calls[0][0]?.aborted).toBe(true);
  expect(screen.getByRole("status")).toHaveTextContent("ready 1");
  expect(screen.getByText("2026-11-21 00:10:23 Europe/Berlin (UTC+01:00)")).toBeVisible();
});
