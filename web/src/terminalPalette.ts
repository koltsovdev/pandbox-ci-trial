// The first sixteen SGR colors follow the account palette. Extended indices and
// explicit OSC colors are owned by the terminal stream.
const ansi = [
  ["black", "muted"], ["red", "danger"], ["green", "success"], ["yellow", "warning"],
  ["blue", "accent"], ["magenta", "chart-selection"], ["cyan", "ansi-cyan"], ["white", "secondary"],
] as const;

export const terminalPalette = {
  background: "var(--color-terminal)",
  foreground: "var(--color-text)",
  cursor: "var(--color-text)",
  cursorAccent: "var(--color-terminal)",
  selectionBackground: "var(--color-selection)",
  ...Object.fromEntries(ansi.flatMap(([name, role]) => [
    [name, `var(--color-${role})`],
    [`bright${name[0].toUpperCase()}${name.slice(1)}`, `color-mix(in srgb, var(--color-${role}) var(--ansi-bright-strength), var(--color-text))`],
  ])),
};

export function readTerminalPresentation() {
  const sample = document.createElement("span");
  sample.hidden = true;
  document.body.append(sample);
  try {
    return Object.fromEntries(Object.entries(terminalPalette).map(([slot, expression]) => {
      sample.style.color = expression;
      return [slot, getComputedStyle(sample).color];
    }));
  } finally {
    sample.remove();
  }
}
