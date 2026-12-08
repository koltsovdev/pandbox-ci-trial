export function ErrorText({ text }: { text: string }) {
  return <p className="error" role="alert">{text}</p>;
}
