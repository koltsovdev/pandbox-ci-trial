// A transcript is pasted as ordinary terminal input and must never submit
// or control anything: CR, LF and TAB become spaces, every other control
// character (C0, escape sequences, DEL, C1) is removed. Copy keeps the
// original text.
const LINE_BREAKS = /\r\n|[\r\n\t\u2028\u2029]/g;
const ESCAPE_SEQUENCES =
  /\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b[PX^_][^\x1b]*(?:\x1b\\)?|\x1b[\s\S]?/g;
const CONTROL_CHARACTERS = /[\x00-\x1f\x7f-\x9f]/g;

export function terminalSafeTranscript(text: string): string {
  return text
    .replace(LINE_BREAKS, " ")
    .replace(ESCAPE_SEQUENCES, "")
    .replace(CONTROL_CHARACTERS, "")
    .trim();
}
