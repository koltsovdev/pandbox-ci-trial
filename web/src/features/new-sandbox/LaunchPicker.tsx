import { Group, Radio, Stack, Text } from '@mantine/core'
import { AGENTS, LAUNCH_KINDS, isAgentKind, launchLabel, type AgentKind } from '../../agents'
import { AgentMark } from '../../AgentMark'
import type { LaunchMode } from './preferences'

export function LaunchPicker({ value, available, selectable, disabled = false, onChange }: { value: LaunchMode; available: Partial<Record<AgentKind, boolean>>; selectable: Partial<Record<AgentKind, boolean>>; disabled?: boolean; onChange: (value: LaunchMode) => void }) {
  return <Radio.Group label="Open with" value={value} onChange={value => onChange(value as LaunchMode)}>
    <Group mt="sm" grow align="stretch">
      {LAUNCH_KINDS.map(kind => <Radio.Card key={kind} className="launch-card" value={kind} disabled={disabled || (isAgentKind(kind) && !selectable[kind])} radius="md" p="md">
        <Group wrap="nowrap"><Radio.Indicator />{isAgentKind(kind) && <AgentMark kind={kind} size="launch" />}<Stack gap={2}><Text fw={700}>{launchLabel(kind)}</Text><Text size="sm" c="dimmed">{isAgentKind(kind) ? `Start an interactive ${AGENTS[kind].label} tab${!available[kind] ? ` — connect ${AGENTS[kind].label} first` : ''}` : 'Start a standard shell'}</Text></Stack></Group>
      </Radio.Card>)}
    </Group>
  </Radio.Group>
}
