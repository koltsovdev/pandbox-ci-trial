import rehypeHighlight from "rehype-highlight";
import bash from "highlight.js/lib/languages/bash";
import diff from "highlight.js/lib/languages/diff";
import go from "highlight.js/lib/languages/go";
import javascript from "highlight.js/lib/languages/javascript";
import json from "highlight.js/lib/languages/json";
import python from "highlight.js/lib/languages/python";
import typescript from "highlight.js/lib/languages/typescript";
import yaml from "highlight.js/lib/languages/yaml";
import type { Element, Root, RootContent } from "hast";
import type { VFile } from "vfile";

const maxHighlightedCharacters = 8_000;
const languages = { bash, diff, go, javascript, json, python, typescript, yaml };
const aliases = { bash: ["sh", "shell"], javascript: ["js", "jsx"], typescript: ["ts", "tsx"], python: ["py"], yaml: ["yml"] };
const languageClasses = new Set([...Object.keys(languages), ...Object.values(aliases).flat()].map(language => `language-${language}`));

function boundHighlighting(node: Root | RootContent, parent?: Element) {
  if (node.type === "element" && node.tagName === "code" && parent?.tagName === "pre") {
    const length = node.children.reduce((count, child) => count + (child.type === "text" ? child.value.length : 0), 0);
    const classes = Array.isArray(node.properties.className) ? node.properties.className : [];
    if (length > maxHighlightedCharacters || !classes.some(name => languageClasses.has(String(name)))) {
      node.properties.className = [...classes, "no-highlight"];
    }
  }
  if (node.type === "root" || node.type === "element") {
    for (const child of node.children) boundHighlighting(child, node.type === "element" ? node : undefined);
  }
}

export function markdownHighlight() {
  const highlight = rehypeHighlight({ languages, detect: false, aliases });
  return (tree: Root, file: VFile) => {
    boundHighlighting(tree);
    highlight(tree, file);
  };
}
