import { AGENTS } from "../../agents";
import { useAccess } from '../auth/useProtectedRead'
import { Button, Checkbox, Group, Stack, Text } from '@mantine/core'
import { useLayoutEffect, useRef } from 'react';
import { Dialog } from "../../ui/Dialog";

export function FullAccessConfirmation({ provider = "Codex", selection, opened, remember, onRemember, onCancel, onConfirm }: { provider?: string; selection?: string; opened: boolean; remember: boolean; onRemember: (value: boolean) => void; onCancel: () => void; onConfirm: () => void }) {
  const suspended = useAccess().phase !== 'ready'
  const lastVisible = useRef({ provider, selection });
  useLayoutEffect(() => { if (opened) lastVisible.current = { provider, selection }; }, [opened, provider, selection]);
  const visible = opened ? { provider, selection } : lastVisible.current;
  // The confirmation must sit above the full-screen sandbox dialog (z-index 200).
  return <Dialog zIndex={220} opened={opened && !suspended} hidden={suspended && opened} inert={(suspended && opened) || undefined} onCancel={onCancel} cancelOnEscape title={`Enable ${visible.provider} Full access?`} centered
    styles={{ content: { background: "var(--color-raised)", outline: "1px solid var(--color-overlay-boundary)" }, header: { background: "inherit" } }}>
    <Stack>{visible.selection && <Text>{visible.selection}</Text>}<Text>{Object.values(AGENTS).find(agent => agent.label === visible.provider)?.fullAccess} It can access files, network and credentials available inside this sandbox.</Text><Checkbox label="Don’t show this warning again on this browser" checked={remember} onChange={event => onRemember(event.currentTarget.checked)} /><Group justify="flex-end"><Button variant="default" onClick={onCancel}>Cancel</Button><Button color="var(--color-danger)" style={{ color: "var(--color-on-accent)" }} onClick={onConfirm}>Enable full access</Button></Group></Stack>
  </Dialog>
}
