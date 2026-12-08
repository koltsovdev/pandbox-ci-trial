import { api, type EnvironmentDefinition, type EnvironmentProfile } from "../../api";
import { components } from "./components";

export type ProfileDraft = {
  base: EnvironmentProfile | null;
  name: string;
  definition: EnvironmentDefinition;
  ids?: string[];
};

export function profileDefinitionChanged({base, name, definition}: ProfileDraft): boolean {
  if (!base) return true;
  const original = structuredClone(base.candidate?.definition ?? base.definition);
  original.componentOrder = components(original).map(item => item.key);
  return name.trim() !== base.name || JSON.stringify(definition) !== JSON.stringify(original);
}

export async function saveProfileDefinition(draft: ProfileDraft): Promise<EnvironmentProfile> {
  if (!profileDefinitionChanged(draft)) return draft.base!;
  const {base, name, definition} = draft;
  return (base ? await api.updateEnvironmentProfile(base, name.trim(), definition)
    : await api.createEnvironmentProfile(name.trim(), definition)).profile;
}

export async function saveProfileAssignments(draft: ProfileDraft, profile: EnvironmentProfile): Promise<EnvironmentProfile> {
  if (draft.ids === undefined || JSON.stringify(draft.ids) === JSON.stringify(draft.base?.api_connection_ids ?? [])) return profile;
  return (await api.assignAPIConnections(profile.id, draft.base?.api_connections_revision ?? 0, draft.ids)).profile;
}
