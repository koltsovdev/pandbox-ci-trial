import { memo, useEffect, useId, useState } from "react";
import ReactMarkdown, { type ExtraProps } from "react-markdown";
import remarkGfm from "remark-gfm";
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

export const Markdown = memo(function Markdown({ text }: { text: string }) {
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

  return <div className="ui-markdown" dir="auto">
    <ReactMarkdown skipHtml remarkPlugins={remarkPlugins} rehypePlugins={containsCode ? plugins : noHighlight}
      remarkRehypeOptions={{ clobberPrefix: `markdown-${id}-` }}
      urlTransform={safeURL} components={{
        a: ({ href, children }) => href
          ? <a href={href} target={href.startsWith("#") ? undefined : "_blank"} rel="noopener noreferrer">{children}</a>
          : <>{children}</>,
        img: ({ alt }) => alt ? <span>{alt}</span> : null,
      }}>
      {text}
    </ReactMarkdown>
  </div>;
});
