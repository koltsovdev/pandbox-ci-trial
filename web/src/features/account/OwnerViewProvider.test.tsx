// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { api, APIError, type OwnerView, type OwnerViewSettings } from "../../api";
import { OwnerViewProvider, useOwnerView } from "./OwnerViewProvider";
import { SessionGroupsContext, useSessionGroups } from "../sessionGroups";

const defaults: OwnerView = { hidden_feed_sources: [], session_show: "all", session_sort: "activity", group_by_repository: true };
const cacheKey = (owner: string) => `pandbox-owner-view:${window.location.origin}:${owner}`;

beforeEach(() => window.localStorage.clear());
afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function Controls() {
  const { view, available, busy, error, save, setFeedSourcesHidden } = useOwnerView();
  return <>
    <output aria-label="View">{JSON.stringify(view)}</output>
    <button disabled={!available} onClick={() => save({ session_group: "none" })}>Ungroup</button>
    <button disabled={!available} onClick={() => save({ session_group: "repository" })}>Group by repository</button>
    <button onClick={() => setFeedSourcesHidden(["primary"], true)}>Hide Primary</button>
    <button onClick={() => setFeedSourcesHidden(["primary"], false)}>Show Primary</button>
    <output aria-label="Saving">{busy ? "Saving" : "Idle"}</output>
    {error && <p role="alert">{error}</p>}
  </>;
}

function account(owner: string) {
  return <OwnerViewProvider key={owner} ownerID={owner}><Controls /></OwnerViewProvider>;
}

it("serializes local changes and rebases explicit values onto a conflicting remote view", async () => {
  let rejectFirst!: (reason: Error) => void;
  const remote = { ...defaults, hidden_feed_sources: ["primary", "peers"] as OwnerView["hidden_feed_sources"], session_sort: "name" as const };
  const read = vi.spyOn(api, "ownerViewSettings")
    .mockResolvedValueOnce({ revision: 0 }).mockResolvedValueOnce({ revision: 2, view: remote });
  const write = vi.spyOn(api, "saveOwnerViewSettings")
    .mockImplementationOnce(() => new Promise((_, reject) => { rejectFirst = reject; }))
    .mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  render(account("owner"));
  await waitFor(() => expect(screen.getByRole("button", { name: "Ungroup" })).toBeEnabled());

  fireEvent.click(screen.getByRole("button", { name: "Hide Primary" }));
  fireEvent.click(screen.getByRole("button", { name: "Ungroup" }));
  fireEvent.click(screen.getByRole("button", { name: "Show Primary" }));
  expect(write).toHaveBeenCalledTimes(1);
  expect(write).toHaveBeenCalledWith(0, { ...defaults, hidden_feed_sources: ["primary"] }, expect.any(AbortSignal));

  await act(async () => rejectFirst(new APIError({ status: 409, code: "revision_conflict", body: {}, message: "Stale" })));
  const saved = { ...remote, hidden_feed_sources: ["peers"], group_by_repository: false };
  expect(read).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(2, saved, expect.any(AbortSignal));
  expect(JSON.parse(screen.getByLabelText("View").textContent ?? "")).toEqual(saved);
  expect(JSON.parse(window.localStorage.getItem(cacheKey("owner")) ?? "")).toEqual(saved);
  expect(screen.getByLabelText("Saving")).toHaveTextContent("Idle");
});

it("confirms a committed save after a lost response while preserving the queued edit", async () => {
  let loseResponse!: () => void;
  const committed: OwnerView = { ...defaults, hidden_feed_sources: ["primary"] };
  const read = vi.spyOn(api, "ownerViewSettings")
    .mockResolvedValueOnce({ revision: 0 }).mockResolvedValueOnce({ revision: 1, view: committed });
  const write = vi.spyOn(api, "saveOwnerViewSettings")
    .mockImplementationOnce(() => new Promise((_, reject) => { loseResponse = () => reject(new TypeError("Response lost")); }))
    .mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  render(account("owner"));
  await waitFor(() => expect(screen.getByRole("button", { name: "Ungroup" })).toBeEnabled());
  fireEvent.click(screen.getByRole("button", { name: "Hide Primary" }));
  fireEvent.click(screen.getByRole("button", { name: "Ungroup" }));
  expect(write).toHaveBeenCalledTimes(1);
  await act(async () => loseResponse());

  const saved = { ...committed, group_by_repository: false };
  expect(read).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(1, saved, expect.any(AbortSignal));
  expect(JSON.parse(screen.getByLabelText("View").textContent ?? "")).toEqual(saved);
  expect(JSON.parse(window.localStorage.getItem(cacheKey("owner")) ?? "")).toEqual(saved);
});

it.each(["delayed PUT", "corrective CAS"])("keeps a queued undo when the %s commits first", async first => {
  let stored: OwnerViewSettings = { revision: 7, view: defaults };
  let delayedPUT!: () => boolean;
  let loseResponse!: () => void;
  let releaseCorrection!: () => void;
  function commit(expectedRevision: number, view: OwnerView) {
    if (expectedRevision !== stored.revision) return false;
    stored = { revision: expectedRevision + 1, view };
    return true;
  }
  const read = vi.spyOn(api, "ownerViewSettings").mockImplementation(async () => stored);
  const write = vi.spyOn(api, "saveOwnerViewSettings")
    .mockImplementationOnce((revision, view) => new Promise((_, reject) => {
      delayedPUT = () => commit(revision, view);
      loseResponse = () => reject(new TypeError("Response lost"));
    }))
    .mockImplementationOnce(async (revision, view) => {
      await new Promise<void>(resolve => { releaseCorrection = resolve; });
      if (!commit(revision, view)) {
        throw new APIError({ status: 409, code: "revision_conflict", body: {}, message: "Stale" });
      }
      return stored;
    })
    .mockImplementation(async (revision, view) => {
      expect(commit(revision, view)).toBe(true);
      return stored;
    });
  render(account("owner"));
  await waitFor(() => expect(screen.getByRole("button", { name: "Ungroup" })).toBeEnabled());
  fireEvent.click(screen.getByRole("button", { name: "Hide Primary" }));
  fireEvent.click(screen.getByRole("button", { name: "Show Primary" }));
  await act(async () => loseResponse());

  expect(read).toHaveBeenCalledTimes(2);
  expect(stored.revision).toBe(7);
  expect(write).toHaveBeenNthCalledWith(2, 7, defaults, expect.any(AbortSignal));
  if (first === "delayed PUT") {
    expect(delayedPUT()).toBe(true);
    await act(async () => releaseCorrection());
    expect(read).toHaveBeenCalledTimes(3);
    expect(write).toHaveBeenNthCalledWith(3, 8, defaults, expect.any(AbortSignal));
    expect(stored.revision).toBe(9);
  } else {
    await act(async () => releaseCorrection());
    expect(delayedPUT()).toBe(false);
    expect(write).toHaveBeenCalledTimes(2);
    expect(stored.revision).toBe(8);
  }
  expect(stored.view?.hidden_feed_sources).toEqual([]);
  expect(screen.getByLabelText("View")).toHaveTextContent('"hidden_feed_sources":[]');
  expect(screen.getByLabelText("Saving")).toHaveTextContent("Idle");
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
  cleanup();
  render(account("owner"));
  await waitFor(() => expect(screen.getByRole("button", { name: "Ungroup" })).toBeEnabled());
  expect(screen.getByLabelText("View")).toHaveTextContent('"hidden_feed_sources":[]');
});

it("keeps both local edits while a conflict read fails transiently", async () => {
  let conflict!: () => void;
  const remote: OwnerView = { ...defaults, session_sort: "activity", hidden_feed_sources: ["peers"] };
  const read = vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 0 })
    .mockRejectedValueOnce(new APIError({ status: 503, code: "unavailable", body: {}, message: "Unavailable" }))
    .mockResolvedValueOnce({ revision: 2, view: remote });
  const write = vi.spyOn(api, "saveOwnerViewSettings")
    .mockImplementationOnce(() => new Promise((_, reject) => {
      conflict = () => reject(new APIError({ status: 409, code: "revision_conflict", body: {}, message: "Stale" }));
    }))
    .mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  render(account("owner"));
  await waitFor(() => expect(screen.getByRole("button", { name: "Ungroup" })).toBeEnabled());
  fireEvent.click(screen.getByRole("button", { name: "Hide Primary" }));
  fireEvent.click(screen.getByRole("button", { name: "Ungroup" }));
  await act(async () => conflict());
  expect(screen.getByLabelText("View")).toHaveTextContent('"group_by_repository":false');
  expect(screen.getByLabelText("View")).toHaveTextContent('"hidden_feed_sources":["primary"]');
  await waitFor(() => expect(screen.getByLabelText("Saving")).toHaveTextContent("Idle"));

  const saved = { ...remote, group_by_repository: false, hidden_feed_sources: ["primary", "peers"] };
  expect(read).toHaveBeenCalledTimes(3);
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(2, saved, expect.any(AbortSignal));
  expect(JSON.parse(screen.getByLabelText("View").textContent ?? "")).toEqual(saved);
});

it("applies feed filters while settings are unavailable and saves them after recovery", async () => {
  const unavailable = new APIError({ status: 503, code: "unavailable", body: {}, message: "Unavailable" });
  const remote: OwnerView = { ...defaults, hidden_feed_sources: ["peers"], session_sort: "name" };
  const read = vi.spyOn(api, "ownerViewSettings")
    .mockRejectedValueOnce(unavailable).mockRejectedValueOnce(unavailable)
    .mockResolvedValueOnce({ revision: 3, view: remote });
  const write = vi.spyOn(api, "saveOwnerViewSettings").mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));

  render(account("owner"));
  fireEvent.click(screen.getByRole("button", { name: "Hide Primary" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("View settings could not be loaded.");
  expect(screen.getByLabelText("View")).toHaveTextContent('"hidden_feed_sources":["primary"]');
  expect(write).not.toHaveBeenCalled();
  expect(window.localStorage.getItem(cacheKey("owner"))).toBeNull();

  fireEvent.focus(window);
  const saved = { ...remote, hidden_feed_sources: ["primary", "peers"] };
  await waitFor(() => expect(write).toHaveBeenCalledWith(3, saved, expect.any(AbortSignal)));
  expect(read).toHaveBeenCalledTimes(3);
  expect(JSON.parse(screen.getByLabelText("View").textContent ?? "")).toEqual(saved);
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("scopes the confirmed device cache to the authenticated owner", async () => {
  window.localStorage.setItem(cacheKey("first"), JSON.stringify({ ...defaults, session_sort: undefined, session_show: "pairs" }));
  let finish!: (settings: OwnerViewSettings) => void;
  const read = vi.spyOn(api, "ownerViewSettings")
    .mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }))
    .mockResolvedValueOnce({ revision: 0 });
  const view = render(account("first"));
  expect(screen.getByLabelText("View")).toHaveTextContent('"session_show":"pairs"');
  expect(screen.getByLabelText("View")).toHaveTextContent('"session_sort":"activity"');
  view.rerender(account("second"));
  await waitFor(() => expect(screen.getByRole("button", { name: "Ungroup" })).toBeEnabled());
  expect(read.mock.calls[0][0]?.aborted).toBe(true);
  await act(async () => finish({ revision: 1, view: { ...defaults, session_show: "pairs" } }));
  expect(screen.getByLabelText("View")).toHaveTextContent('"session_show":"all"');
});

const unavailable = () => new APIError({ status: 503, code: "unavailable", body: {}, message: "Unavailable" });
const viewOnScreen = () => JSON.parse(screen.getByLabelText("View").textContent ?? "");
const savedInCache = (owner: string) => JSON.parse(window.localStorage.getItem(cacheKey(owner)) ?? "null");

async function ready() {
  await waitFor(() => expect(screen.getByRole("button", { name: "Ungroup" })).toBeEnabled());
}

it("lets a newer choice supersede the pending retry of an uncertain save", async () => {
  let finishRetryRead!: (settings: OwnerViewSettings) => void;
  const read = vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 0 })
    .mockImplementationOnce(() => new Promise(resolve => { finishRetryRead = resolve; }));
  const write = vi.spyOn(api, "saveOwnerViewSettings").mockRejectedValueOnce(unavailable())
    .mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  render(account("owner"));
  await ready();

  fireEvent.click(screen.getByRole("button", { name: "Ungroup" }));
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
  fireEvent.click(screen.getByRole("button", { name: "Group by repository" }));
  expect(write).toHaveBeenCalledTimes(1);
  expect(viewOnScreen()).toEqual(defaults);
  await act(async () => finishRetryRead({ revision: 0 }));

  const saved = defaults;
  await waitFor(() => expect(screen.getByLabelText("Saving")).toHaveTextContent("Idle"));
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(0, saved, expect.any(AbortSignal));
  expect(viewOnScreen()).toEqual(saved);
  expect(savedInCache("owner")).toEqual(saved);
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("stops retrying an unconfirmable save, keeps the choice, and resumes it on focus", async () => {
  const read = vi.spyOn(api, "ownerViewSettings").mockResolvedValue({ revision: 0 });
  const write = vi.spyOn(api, "saveOwnerViewSettings").mockRejectedValue(new TypeError("Response lost"));
  render(account("owner"));
  await ready();

  fireEvent.click(screen.getByRole("button", { name: "Ungroup" }));
  expect(await screen.findByRole("alert")).toHaveTextContent("View changes could not be confirmed.");
  const choice = { ...defaults, group_by_repository: false };
  expect(write).toHaveBeenCalledTimes(3);
  expect(read).toHaveBeenCalledTimes(4);
  expect(screen.getByLabelText("Saving")).toHaveTextContent("Idle");
  expect(viewOnScreen()).toEqual(choice);
  expect(savedInCache("owner")).toEqual(defaults);

  write.mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  fireEvent.focus(window);
  await waitFor(() => expect(savedInCache("owner")).toEqual(choice));
  expect(write).toHaveBeenCalledTimes(4);
  expect(write).toHaveBeenLastCalledWith(0, choice, expect.any(AbortSignal));
  expect(viewOnScreen()).toEqual(choice);
  expect(screen.queryByRole("alert")).not.toBeInTheDocument();
});

it("reverts a definitely rejected choice, reports it, and still saves the queued edit", async () => {
  let rejectSave!: () => void;
  const message = "Provide a valid view and its expected revision.";
  vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 0 });
  const write = vi.spyOn(api, "saveOwnerViewSettings")
    .mockImplementationOnce(() => new Promise((_, reject) => {
      rejectSave = () => reject(new APIError({ status: 400, code: "invalid_view", body: {}, message }));
    }))
    .mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  render(account("owner"));
  await ready();

  fireEvent.click(screen.getByRole("button", { name: "Ungroup" }));
  fireEvent.click(screen.getByRole("button", { name: "Hide Primary" }));
  expect(viewOnScreen()).toEqual({ ...defaults, group_by_repository: false, hidden_feed_sources: ["primary"] });
  await act(async () => rejectSave());

  const saved = { ...defaults, hidden_feed_sources: ["primary"] };
  await waitFor(() => expect(screen.getByLabelText("Saving")).toHaveTextContent("Idle"));
  expect(screen.getByRole("alert")).toHaveTextContent(message);
  expect(write).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(0, saved, expect.any(AbortSignal));
  expect(viewOnScreen()).toEqual(saved);
  expect(savedInCache("owner")).toEqual(saved);
});

function liveView() {
  return renderHook(useOwnerView, {
    wrapper: ({ children }) => <OwnerViewProvider ownerID="owner">{children}</OwnerViewProvider>,
  }).result;
}

it("refreshes remote filters without remounting or writing them back", async () => {
  const read = vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 0 })
    .mockResolvedValueOnce({ revision: 3, view: { ...defaults, hidden_feed_sources: ["tools"] } });
  const write = vi.spyOn(api, "saveOwnerViewSettings");
  const result = liveView();
  await waitFor(() => expect(result.current.available).toBe(true));
  const refresh = result.current.refresh;
  await act(async () => refresh(3));
  expect(result.current.view.hidden_feed_sources).toEqual(["tools"]);
  expect(result.current.refresh).toBe(refresh);
  act(() => { refresh(2); refresh(3); });
  expect(read).toHaveBeenCalledTimes(2);
  expect(write).not.toHaveBeenCalled();
});

it.each([2, undefined])("recovers from a failed initial read on refresh(%s) without focus", async revision => {
  const read = vi.spyOn(api, "ownerViewSettings")
    .mockRejectedValueOnce(unavailable()).mockRejectedValueOnce(unavailable())
    .mockResolvedValueOnce({ revision: 2, view: { ...defaults, hidden_feed_sources: ["tools"] } });
  const result = liveView();
  const refresh = result.current.refresh;
  await waitFor(() => expect(result.current.error).toBe("View settings could not be loaded."));
  expect(read).toHaveBeenCalledTimes(2);
  await act(async () => refresh(revision));
  expect(result.current.view.hidden_feed_sources).toEqual(["tools"]);
  expect(result.current.available).toBe(true);
  expect(result.current.refresh).toBe(refresh);
  expect(read).toHaveBeenCalledTimes(3);
});

it("does not retry an unsupported view on refresh or focus", async () => {
  const read = vi.spyOn(api, "ownerViewSettings")
    .mockRejectedValue(new APIError({ status: 404, code: "not_found", body: {}, message: "Not found" }));
  const result = liveView();
  await waitFor(() => expect(result.current.error).toBe("View settings could not be loaded."));
  act(() => result.current.refresh(2));
  act(() => result.current.refresh());
  fireEvent.focus(window);
  expect(read).toHaveBeenCalledTimes(1);
});

it("picks up a save before subscription even when the initial read is still in flight", async () => {
  let finish!: (settings: OwnerViewSettings) => void;
  const read = vi.spyOn(api, "ownerViewSettings")
    .mockImplementationOnce(() => new Promise(resolve => { finish = resolve; }))
    .mockResolvedValueOnce({ revision: 2, view: { ...defaults, hidden_feed_sources: ["input"] } });
  const result = liveView();
  act(() => result.current.refresh());
  expect(read).toHaveBeenCalledTimes(1);
  await act(async () => finish({ revision: 1, view: defaults }));
  expect(result.current.view.hidden_feed_sources).toEqual(["input"]);
  expect(read).toHaveBeenCalledTimes(2);
});

it("keeps rapid toggles through their own signals and acknowledgements without a GET", async () => {
  const read = vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 0 });
  let finish!: () => void;
  const write = vi.spyOn(api, "saveOwnerViewSettings").mockImplementation((revision, view) =>
    new Promise(resolve => { finish = () => resolve({ revision: revision + 1, view }); }));
  const result = liveView();
  await waitFor(() => expect(result.current.available).toBe(true));
  act(() => {
    result.current.setFeedSourcesHidden(["primary"], true);
    result.current.refresh(1);
    result.current.setFeedSourcesHidden(["primary"], false);
  });
  expect(result.current.view.hidden_feed_sources).toEqual([]);
  await act(async () => finish());
  expect(write).toHaveBeenCalledTimes(2);
  expect(result.current.view.hidden_feed_sources).toEqual([]);
  act(() => result.current.refresh(2));
  await act(async () => finish());
  expect(result.current.view.hidden_feed_sources).toEqual([]);
  expect(result.current.busy).toBe(false);
  expect(read).toHaveBeenCalledTimes(1);
});

it("waits for the PUT and rebases queued edits on the newest remote revision", async () => {
  const remote = { ...defaults, hidden_feed_sources: ["tools"] } satisfies OwnerView;
  const read = vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 0 })
    .mockResolvedValueOnce({ revision: 4, view: remote });
  let finish!: () => void;
  const write = vi.spyOn(api, "saveOwnerViewSettings")
    .mockImplementationOnce((_, view) => new Promise(resolve => { finish = () => resolve({ revision: 1, view }); }))
    .mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  const result = liveView();
  await waitFor(() => expect(result.current.available).toBe(true));
  act(() => {
    result.current.save({ session_group: "none" });
    result.current.refresh(4);
    result.current.refresh(1);
    result.current.setFeedSourcesHidden(["primary"], true);
  });
  expect(read).toHaveBeenCalledTimes(1);
  await act(async () => finish());
  expect(read).toHaveBeenCalledTimes(2);
  expect(write).toHaveBeenLastCalledWith(4, { ...remote, hidden_feed_sources: ["primary", "tools"] }, expect.any(AbortSignal));
  expect(result.current.view.hidden_feed_sources).toEqual(["primary", "tools"]);
});

it("retries a failed refresh on focus without a pending edit", async () => {
  const read = vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 0 })
    .mockRejectedValueOnce(unavailable()).mockRejectedValueOnce(unavailable())
    .mockResolvedValueOnce({ revision: 2, view: { ...defaults, hidden_feed_sources: ["system"] } });
  const result = liveView();
  await waitFor(() => expect(result.current.available).toBe(true));
  act(() => result.current.refresh(2));
  await waitFor(() => expect(result.current.error).toBe("View settings could not be loaded."));
  fireEvent.focus(window);
  await waitFor(() => expect(result.current.view.hidden_feed_sources).toEqual(["system"]));
  expect(read).toHaveBeenCalledTimes(4);
  expect(result.current.error).toBe("");
});

it("rebases individual section edits on another view and preserves unrelated preferences", async () => {
  const initial = { ...defaults, session_show: "solo", session_group: "groups", group_by_repository: false,
    session_order: "created", collapsed_sections: ["other"] } as OwnerView;
  const remote = { ...initial, show_automatic: true, collapsed_sections: ["other", "repository:team/new"] };
  vi.spyOn(api, "ownerViewSettings").mockResolvedValueOnce({ revision: 1, view: initial })
    .mockResolvedValueOnce({ revision: 2, view: remote });
  const write = vi.spyOn(api, "saveOwnerViewSettings")
    .mockRejectedValueOnce(new APIError({ status: 409, code: "revision_conflict", body: {}, message: "Stale" }))
    .mockImplementation(async (revision, view) => ({ revision: revision + 1, view }));
  const { result } = renderHook(useOwnerView, { wrapper: ({ children }) => {
    const data = useSessionGroups();
    return <SessionGroupsContext.Provider value={{ ...data, status: "ready" }}>
      <OwnerViewProvider ownerID="extended">{children}</OwnerViewProvider>
    </SessionGroupsContext.Provider>;
  } });
  await waitFor(() => expect(result.current.available).toBe(true));
  act(() => {
    result.current.setCollapsed("other", false);
    result.current.setCollapsed("no_repository", true);
  });
  await waitFor(() => expect(result.current.busy).toBe(false));
  const merged = { ...remote, collapsed_sections: ["repository:team/new", "no_repository"] };
  expect(write).toHaveBeenLastCalledWith(2, merged, expect.any(AbortSignal));
  act(() => result.current.save({ session_group: "none", session_order: "activity" }));
  await waitFor(() => expect(result.current.busy).toBe(false));
  expect(write).toHaveBeenLastCalledWith(3, { ...merged, session_group: "none", session_order: "activity" }, expect.any(AbortSignal));
});
