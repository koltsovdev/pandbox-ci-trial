import { expect, it } from "vitest";
import config, { checkStartup } from "../vite.config.ts";

function bundle() {
  const chunk = name => ({ type: "chunk", name, fileName: name + ".js", imports: [], exports: [], moduleIds: [] });
  return {
    "index.js": { ...chunk("index"), isEntry: true, imports: ["lib.js"] },
    "lib.js": { ...chunk("lib"), exports: ["MantineProvider"] },
    "graphs.js": { ...chunk("graphs"), imports: ["lib.js"], moduleIds: ["/node_modules/recharts/chart.js"] },
  };
}

function check(files) {
  const context = { error(message) { throw new Error(message); } };
  checkStartup.generateBundle.call(context, {}, files);
}

it("allows a separate startup library and deferred charts", () => {
  expect(config().plugins).toContain(checkStartup);
  expect(() => check(bundle())).not.toThrow();
});

it.each([
  ["entry without imports", files => { files["index.js"].imports = []; }, "index.js must import lib"],
  ["extra entry import", files => files["index.js"].imports.push("graphs.js"), "index.js -> graphs.js"],
  ["library importing the app", files => files["lib.js"].imports.push("index.js"), "lib.js -> index.js"],
  ["short export name", files => { files["lib.js"].exports = ["M"]; }, "must export MantineProvider by its full name"],
  ["missing library", files => { delete files["lib.js"]; }, "Missing startup library: lib"],
])("rejects %s", (_, change, message) => {
  const files = bundle();
  change(files);
  expect(() => check(files)).toThrow(message);
});

it.each([
  ["index.js", "recharts"],
  ["lib.js", "@xterm/xterm"],
  ["lib.js", "highlight.js"],
])("rejects deferred code in %s from %s", (file, pkg) => {
  const files = bundle();
  const id = `/node_modules/${pkg}/index.js`;
  files[file].moduleIds.push(id);
  expect(() => check(files)).toThrow(`Deferred module included in ${file}: ${id}`);
});
