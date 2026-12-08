// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { api, type IntegrationIcon } from "../../api";
import { OwnerAvatarProvider, useOwnerAvatar, useOwnerAvatarSettings } from "./OwnerAvatarProvider";

const fallback: IntegrationIcon<"owner"> = { service: "owner", custom: false, url: "", version: "" };
const saved: IntegrationIcon<"owner"> = { service: "owner", custom: true, url: "/v1/settings/integration-icons/owner/image?v=test", version: "test" };

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

function AccountControls() {
  const settings = useOwnerAvatarSettings();
  return <>
    <output aria-label="Account avatar">{settings?.avatar?.url || "Initial"}</output>
    <button onClick={() => settings?.update(saved)}>Save avatar</button>
    <button onClick={() => settings?.update(fallback)}>Reset avatar</button>
  </>;
}

function FeedAvatar() {
  const url = useOwnerAvatar();
  return <output aria-label="Feed avatar">{url || "Initial"}</output>;
}

it("loads avatar metadata once for Account and the feed and shares confirmed changes", async () => {
  const read = vi.spyOn(api, "ownerAvatar").mockResolvedValue(fallback);
  const view = render(<OwnerAvatarProvider><div /></OwnerAvatarProvider>);
  expect(read).not.toHaveBeenCalled();
  view.rerender(<OwnerAvatarProvider><AccountControls /><FeedAvatar /></OwnerAvatarProvider>);
  expect(screen.getByLabelText("Feed avatar")).toHaveTextContent("Initial");
  await vi.waitFor(() => expect(read).toHaveBeenCalledTimes(1));
  fireEvent.click(screen.getByRole("button", { name: "Save avatar" }));
  expect(screen.getByLabelText("Account avatar")).toHaveTextContent(saved.url);
  expect(screen.getByLabelText("Feed avatar")).toHaveTextContent(saved.url);
  view.rerender(<OwnerAvatarProvider><AccountControls /></OwnerAvatarProvider>);
  view.rerender(<OwnerAvatarProvider><AccountControls /><FeedAvatar /></OwnerAvatarProvider>);
  expect(screen.getByLabelText("Feed avatar")).toHaveTextContent(saved.url);
  fireEvent.click(screen.getByRole("button", { name: "Reset avatar" }));
  expect(screen.getByLabelText("Feed avatar")).toHaveTextContent("Initial");
  expect(read).toHaveBeenCalledTimes(1);
});
