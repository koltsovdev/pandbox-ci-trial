import { walk, parse, lexer } from "css-tree";
import { readFileSync, readdirSync } from "node:fs";
import { fileURLToPath } from "node:url";
import ts from "typescript";
import { expect, test } from "vitest";

const root = new URL("../", import.meta.url);
const palette = "color-palette.css";
const serviceArtwork = new Set([
  "features/integrations/service-icons/gitlab.svg",
  "features/integrations/service-icons/github.svg",
  "features/integrations/service-icons/mattermost.svg",
]);
const hex = /#(?:[a-f\d]{8}|[a-f\d]{6}|[a-f\d]{4}|[a-f\d]{3})(?![\w-])/i;
const colorFunction = /\b(?:rgba?|hsla?|hwb|lab|lch|oklab|oklch|color)\s*\(/i;
const colorProperty = /^(?:c|bg|color|.*Color|background|border|outline|.*Shadow|fill|stroke|stop-color|stopColor)$/;
const paintAttribute = /\b(?:fill|stroke|stop-color|color|style)\s*=\s*(['"])(.*?)\1/gi;
const structural = new Set(["transparent", "currentcolor", "inherit", "initial", "revert", "unset", "none"]);

// css-tree's lexer match is the costly part of this check, and the sources
// repeat the same few hundred values thousands of times: match each once.
const namedColors = new Map();
function namedColor(value) {
  const color = value.trim().toLowerCase();
  if (!namedColors.has(color)) {
    namedColors.set(color, Boolean(color) && !structural.has(color) && Boolean(lexer.matchType("color", color).matched));
  }
  return namedColors.get(color);
}

function violations(path, source) {
  if (path === palette || serviceArtwork.has(path)) return [];
  const errors = [];
  const reject = (value) => errors.push(`${path}: ${value}`);
  if (path.endsWith(".css")) {
    const tree = parse(source, { parseCustomProperty: true });
    walk(tree, {
      visit: "Declaration",
      enter({ property, value }) {
        walk(value, node => {
          if (node.type === "Hash" && hex.test("#" + node.value)) reject("#" + node.value);
          if (node.type === "Function" && colorFunction.test(node.name + "(")) reject(node.name + "()");
          if (node.type !== "Identifier") return;
          if (path === "ui/Select.css" && property === "color" && node.name === "CanvasText") return;
          if (namedColor(node.name)) reject(node.name);
        });
      },
    });
  } else if (path.endsWith(".svg")) {
    for (const match of source.matchAll(paintAttribute)) {
      const value = match[2];
      if (hex.test(value) || colorFunction.test(value) || value.split(/[;:]/).some(namedColor)) reject(value);
    }
  } else {
    const file = ts.createSourceFile(path, source, ts.ScriptTarget.Latest, true);
    const visit = (node) => {
      if (ts.isStringLiteralLike(node) || ts.isTemplateLiteralToken(node)) {
        const value = node.text;
        let position = node.parent;
        while (ts.isJsxExpression(position) || ts.isConditionalExpression(position)
          || ts.isParenthesizedExpression(position) || ts.isTemplateExpression(position)) position = position.parent;
        const property = ts.isJsxAttribute(position) || ts.isPropertyAssignment(position) ? position.name.getText(file) : "";
        if (hex.test(value) || colorFunction.test(value)
          || (colorProperty.test(property.replace(/^['"]|['"]$/g, "")) && namedColor(value))) reject(value);
      }
      ts.forEachChild(node, visit);
    };
    visit(file);
  }
  return errors;
}

function sourceFiles(directory) {
  return readdirSync(directory, { withFileTypes: true }).flatMap(entry => {
    const target = new URL(entry.name + (entry.isDirectory() ? "/" : ""), directory);
    if (entry.isDirectory()) return sourceFiles(target);
    return /\.(?:css|svg|tsx?)$/.test(entry.name) && !/\.(?:test|fixtures?)\./.test(entry.name) ? [target] : [];
  });
}

const sourceRoot = fileURLToPath(root);
const sources = sourceFiles(root).map(url => [fileURLToPath(url).slice(sourceRoot.length), url]);

test.each(sources)("authored product colors in %s come from the shared palette", (path, url) => {
  expect(violations(path, readFileSync(url, "utf8"))).toEqual([]);
});

test("rejects new CSS and inline TSX colors throughout Integrations", () => {
  expect(violations("features/integrations/future-provider/dialog.css", ".dialog { color: #123456; }")).toEqual([
    "features/integrations/future-provider/dialog.css: #123456",
  ]);
  expect(violations("features/integrations/future-provider/View.tsx", "export const view = <div style={{ backgroundColor: 'tomato' }} />")).toEqual([
    "features/integrations/future-provider/View.tsx: tomato",
  ]);
  expect(violations("future.svg", '<path fill="rgb(0 0 0)" stroke="currentColor"/>')).toEqual([
    "future.svg: rgb(0 0 0)",
  ]);
});

// The syntax tree reads cooked values, and a color property matches the whole
// <color> grammar. A check that reads the raw text, or lists only some color
// functions, must not pass these.
test.each([
  ["Continuation.tsx", "export const a = <div style={{ color: \"tom\\\nato\" }} />", "tomato"],
  ["Escape.tsx", "export const b = <div style={{ fill: 'rgb\\(0 0 0)' }} />", "rgb(0 0 0)"],
  ["Template.ts", "export const c = `${a}#ff\\\n0000${b}`;", "#ff0000"],
  ["Mix.tsx", "export const d = <div style={{ color: 'color-mix(in srgb, red, blue)' }} />", "color-mix(in srgb, red, blue)"],
  ["LightDark.tsx", "export const e = <div style={{ backgroundColor: 'light-dark(red, blue)' }} />", "light-dark(red, blue)"],
  ["Case.tsx", "export const f = <div style={{ color: 'blacK' }} />", "blacK"],
  ["Comment.tsx", "export const g = <div style={{ color: 'tomato/**/' }} />", "tomato/**/"],
])("rejects the escaped, split or grammar-only color in %s", (path, source, value) => {
  expect(violations(`features/future/${path}`, source)).toEqual([`features/future/${path}: ${value}`]);
});
