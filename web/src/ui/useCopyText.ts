import { useRef, useState } from "react";

export function useCopyText<T extends HTMLElement>(value: string) {
  const copyTarget = useRef<T>(null);
  const [copyStatus, setCopyStatus] = useState<"copied" | "manual">();

  async function copy() {
    try {
      await navigator.clipboard.writeText(value);
      setCopyStatus("copied");
    } catch {
      const target = copyTarget.current;
      if (target) {
        target.focus();
        if (target instanceof HTMLTextAreaElement) {
          target.select();
        } else {
          const range = target.ownerDocument.createRange();
          range.selectNodeContents(target);
          const selection = target.ownerDocument.getSelection();
          selection?.removeAllRanges();
          selection?.addRange(range);
        }
      }
      setCopyStatus("manual");
    }
  }

  return { copyTarget, copyStatus, copy };
}
