import { useImperativeHandle, useLayoutEffect, useRef, type ComponentPropsWithRef } from "react";
import "./Input.css";

export type InputProps = ComponentPropsWithRef<"input"> & { unstyled?: boolean };

/** A technical value (a name, an ID, a branch, a URL, a token, a key or a
 * search) is kept as typed: no browser autocorrection, capitals or spelling.
 * Every Input has it; other fields and search boxes spread it themselves. */
export const technicalText = { autoCorrect: "off", autoCapitalize: "none", spellCheck: false } as const;

export function Input({ className, unstyled = false, ...props }: InputProps) {
  return <input {...technicalText} {...props} className={unstyled ? className : fieldClassName(className)} />;
}

export type TextAreaProps = ComponentPropsWithRef<"textarea"> & {
  // autoGrow starts at one line and follows the content up to the CSS
  // max-height; past it the field scrolls.
  autoGrow?: boolean;
};

export function TextArea({ className, autoGrow = false, ref, rows, onInput, ...props }: TextAreaProps) {
  const element = useRef<HTMLTextAreaElement | null>(null);
  useImperativeHandle(ref, () => element.current!, []);

  useLayoutEffect(() => {
    if (autoGrow && element.current) fitContent(element.current);
  }, [autoGrow, props.value, props.defaultValue, rows]);

  useLayoutEffect(() => {
    const node = element.current;
    if (!autoGrow || !node || typeof ResizeObserver === "undefined") return;
    let width = node.getBoundingClientRect().width;
    const observer = new ResizeObserver(() => {
      const nextWidth = node.getBoundingClientRect().width;
      if (nextWidth === width) return;
      width = nextWidth;
      fitContent(node);
    });
    observer.observe(node, { box: "border-box" });
    return () => observer.disconnect();
  }, [autoGrow]);

  return <textarea {...props} ref={element} rows={rows ?? (autoGrow ? 1 : undefined)}
    data-auto-grow={autoGrow || undefined}
    onInput={event => {
      if (autoGrow && props.value === undefined) fitContent(event.currentTarget);
      onInput?.(event);
    }}
    className={fieldClassName(className)} />;
}

function fitContent(node: HTMLTextAreaElement) {
  const scrollTop = node.scrollTop;
  node.setAttribute("data-measuring", "");
  const style = getComputedStyle(node);
  const adjustment = style.boxSizing === "border-box"
    ? parseFloat(style.borderTopWidth) + parseFloat(style.borderBottomWidth)
    : -parseFloat(style.paddingTop) - parseFloat(style.paddingBottom);
  node.style.setProperty("--textarea-content-height", `${node.scrollHeight + adjustment}px`);
  node.removeAttribute("data-measuring");
  node.scrollTop = scrollTop;
}

function fieldClassName(className?: string) {
  return ["form-field-control", className].filter(Boolean).join(" ");
}
