import { Button } from "./Button";
import "./JumpToLatest.css";

export function JumpToLatest({ hasNewMessages, onJump }: { hasNewMessages: boolean; onJump: () => void }) {
  return <Button appearance="compact" variant="secondary" className="ui-jump-to-latest" onClick={onJump}>
    {hasNewMessages ? "New messages" : "Jump to latest"}
  </Button>;
}
