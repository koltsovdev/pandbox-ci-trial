export function cardSelection(card: Element | null) {
  const selection = window.getSelection();
  return card && selection && !selection.isCollapsed && selection.rangeCount && selection.getRangeAt(0).intersectsNode(card)
    ? selection : undefined;
}

// Check line boxes rather than the whole paragraph, including the small gap between lines.
export function overText(target: Element, x: number, y: number) {
  if (target.closest("button, label, [data-own-gestures]")) return false;
  if (target.closest("pre")) return true;
  const range = document.createRange();
  for (const node of target.childNodes) {
    if (node.nodeType !== Node.TEXT_NODE || !node.textContent?.trim()) continue;
    range.selectNodeContents(node);
    for (const rect of range.getClientRects()) {
      if (x >= rect.left && x <= rect.right && y >= rect.top - 3 && y <= rect.bottom + 3) return true;
    }
  }
  return false;
}
