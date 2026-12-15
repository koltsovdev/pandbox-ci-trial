import { useId } from "react";
import type { ChatMessageSource } from "../../api";
import { messageFilterCategories } from "../conversationHistory/messageFilterCategories";
import { Checkbox } from "../../ui/Checkbox";

type Props = {
  disabledSources?: ChatMessageSource[];
  busy: boolean;
  saving: boolean;
  error?: string;
  onChange: (sources: ChatMessageSource[]) => void;
};

export function ChatMessageFilter({ disabledSources = [], busy, saving, error, onChange }: Props) {
  const headingID = useId();
  return (
    <section className="integration-agent-output" aria-labelledby={headingID}>
      <h3 id={headingID} className="form-field-label">Messages in chats</h3>
      <small>Your messages and the main agent&apos;s replies are always shown.</small>
      <div className="integration-message-sources" role="group" aria-label="Show additional messages">
        {messageFilterCategories.filter(category => category.messengerOptional).map(({ id, label }) => (
          <Checkbox key={id} label={label} checked={!disabledSources.includes(id)} disabled={busy}
            onChange={event => onChange(event.target.checked
              ? disabledSources.filter(disabled => disabled !== id)
              : [...disabledSources, id])} />
        ))}
      </div>
      {saving && <p role="status">Saving chat message settings…</p>}
      {error && <p role="alert">{error}</p>}
    </section>
  );
}
