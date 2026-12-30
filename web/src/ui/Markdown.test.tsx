// @vitest-environment jsdom
import "@testing-library/jest-dom/vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it } from "vitest";
import { Markdown } from "./Markdown";

afterEach(cleanup);

it("renders links and GFM while dropping raw HTML, unsafe URLs and remote images", () => {
  const unsafe = [
    "[valid](https://example.com/path) [invalid](javascript:alert%281%29)",
    "![image description](https://example.com/pixel.gif)",
    "<iframe src='https://example.com/frame'></iframe>", "",
    "| Tool | State |", "| --- | --- |", "| Search | Done |",
  ].join("\n");
  const { container } = render(<Markdown text={unsafe} />);
  expect(screen.getByRole("link", { name: "valid" })).toHaveAttribute("rel", "noopener noreferrer");
  expect(screen.queryByRole("link", { name: "invalid" })).toBeNull();
  expect(screen.getByText("image description")).toBeVisible();
  expect(container.querySelector("img,iframe")).toBeNull();
  expect(screen.getByRole("table")).toHaveTextContent("Search");
});

it("highlights supported short code and keeps long or unknown code intact", async () => {
  const long = "let value = 0\n".repeat(700);
  const text = [
    "```js", "const value = 1", "```", "",
    "```js", long.trimEnd(), "```", "",
    "```custom", "raw tokens", "```",
  ].join("\n");
  // Keep module loading outside the deadline for applying the highlight.
  await import("./markdownHighlight");
  const { container } = render(<Markdown text={text} />);
  await waitFor(() => expect(container.querySelector(".hljs-keyword")).toHaveTextContent("const"));
  const code = container.querySelectorAll("pre code");
  expect(code).toHaveLength(3);
  expect(screen.queryByRole("button", { name: "Copy code" })).toBeNull();
  expect(code[1].textContent).toBe(long);
  expect(code[1]).not.toHaveClass("hljs");
  expect(code[2].textContent).toBe("raw tokens\n");
  expect(code[2]).not.toHaveClass("hljs");
});
