import { memo, useEffect, useId, useState, type ReactNode } from "react";
import ReactMarkdown from "react-markdown";
import { IconCopy, IconCheck } from "@tabler/icons-react";
import { Button } from "./Button";
import { useCopyText } from "./useCopyText";
import remarkGfm from "remark-gfm";
import type { Root, RootContent } from "hast";
import type { PluggableList } from "unified";
import "./Markdown.css";

const remarkPlugins = [remarkGfm];
const noHighlight: PluggableList = [];
const fencedCode = /(?:`{3,}|~{3,})\s*[a-z][\w+-]*/i;

let highlighter: Promise<PluggableList> | undefined;
function loadHighlighter() {
  return highlighter ??= import("./markdownHighlight").then(module => [module.markdownHighlight]);
}

function safeURL(url: string, key: string) {
  if (key !== "href") return "";
  if (url.startsWith("#") || /^(https?:\/\/|mailto:)/i.test(url)) return url;
  return "";
}

// Markdown appends one newline to each code block. Remove it before highlighting
// so clipboard writes and manual selections both preserve the author's text.
function originalCode() {
  function visit(node: Root | RootContent) {
    if (node.type !== "root" && node.type !== "element") return;
    if (node.type === "element" && node.tagName === "pre") {
      const code = node.children[0];
      const text = code?.type === "element" && code.children[0];
      if (text && text.type === "text") text.value = text.value.replace(/\n$/, "");
    } else node.children.forEach(visit);
  }
  return visit;
}

function CodeBlock({ children }: { children?: ReactNode }) {
  const { copyTarget, copyStatus, copy } = useCopyText<HTMLPreElement>(undefined, 1800);
  const copied = copyStatus === "copied";
  const label = copied ? "Copied" : "Copy code";
  return <div className="ui-markdown-block">
    <div className="ui-markdown-copy" data-own-gestures>
      <span role="status">{copied ? label : copyStatus === "manual" && "Select the text to copy it."}</span>
      <Button appearance="icon" variant="secondary" aria-label={label} title={label} onClick={copy}>
        {copied ? <IconCheck size={18} /> : <IconCopy size={18} />}
      </Button>
    </div>
    <pre ref={copyTarget} tabIndex={-1}>{children}</pre>
  </div>;
}

export const Markdown = memo(function Markdown({ text, copyCode }: { text: string; copyCode?: boolean }) {
  const [plugins, setPlugins] = useState<PluggableList>(noHighlight);
  const containsCode = fencedCode.test(text);
  const id = useId();
  useEffect(() => {
    if (!containsCode) return;
    let active = true;
    void loadHighlighter().then(plugins => {
      if (active) setPlugins(plugins);
    }, () => {
      // Plain code remains readable if the optional chunk is unavailable.
    });
    return () => { active = false; };
  }, [containsCode]);

  const highlight = containsCode ? plugins : noHighlight;
  return <div className="ui-markdown" dir="auto">
    <ReactMarkdown skipHtml remarkPlugins={remarkPlugins} rehypePlugins={copyCode ? [originalCode, ...highlight] : highlight}
      remarkRehypeOptions={{ clobberPrefix: `markdown-${id}-` }}
      urlTransform={safeURL} components={{
        ...(copyCode && { pre: CodeBlock }),
        a: ({ href, children }) => href
          ? <a href={href} target={href.startsWith("#") ? undefined : "_blank"} rel="noopener noreferrer">{children}</a>
          : <>{children}</>,
        img: ({ alt }) => alt ? <span>{alt}</span> : null,
      }}>
      {text}
    </ReactMarkdown>
  </div>;
});
