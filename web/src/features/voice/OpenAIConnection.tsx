import { api, type IntegrationStatus } from "../../api";
import { APIError, isRefusal } from "../../httpError";
import { TokenConnection } from "../../TokenConnection";
import { VOICE_PRIVACY_NOTE } from "./voiceSupport";

const CHECK_LIMITATION =
  "The check does not prove billing or transcription access; the first transcription does.";

function connectFailure(reason: unknown) {
  if (reason instanceof APIError) {
    if (reason.code === "openai_key_rejected") return "OpenAI rejected this key.";
    if (reason.code === "openai_check_unavailable")
      return "Could not check the key with OpenAI. The key was not saved; try again.";
    if (isRefusal(reason) && reason.message) return reason.message;
  }
  return "Could not confirm that the OpenAI key was saved. Check the status and try again.";
}

function checkNote(result: unknown) {
  return (result as { check?: string } | undefined)?.check === "restricted"
    ? `Saved. This key may not list models, so the first transcription will confirm it. ${CHECK_LIMITATION}`
    : `Connected. ${CHECK_LIMITATION}`;
}

/** "OpenAI API — voice transcription": the user's key, never a Sandbox credential. */
export function OpenAIConnection({
  status,
  onChanged,
}: {
  status: IntegrationStatus;
  onChanged: () => Promise<void>;
}) {
  return (
    <TokenConnection
      source="openai"
      name="OpenAI"
      fieldLabel="API key"
      connected={Boolean(status.openai)}
      connect={(key) => api.connectOpenAI(key.trim())}
      onChanged={onChanged}
      description={<p>Dictate into agent terminals with your own OpenAI API key. {VOICE_PRIVACY_NOTE}</p>}
      connectedNote={checkNote}
      connectFailure={connectFailure}
    />
  );
}
