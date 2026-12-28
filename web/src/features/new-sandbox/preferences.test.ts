// @vitest-environment jsdom
import { beforeEach, describe, expect, it } from 'vitest'
import { loadDraft, loadPending, saveAccepted, savePending, type PendingCreation, type SandboxDraft } from './preferences'

const terminalDraft = (repository: string): SandboxDraft => ({ repository, launch: 'terminal', profile: { id: 'default', revision: 1 }, agentFullAccess: false })

describe('new sandbox browser preferences', () => {
  beforeEach(() => localStorage.clear())

  it('preserves Claude permission choices across pending request recovery', () => {
    const draft: SandboxDraft = {...terminalDraft(''),launch:'claude',agentFullAccess:true};
    saveAccepted('owner',draft);
    expect(loadDraft('owner')).toEqual(draft);
    const pending: PendingCreation={owner:'owner',key:'key',initialOperation:'initial',state:'checking',draft,requestDispatched:true};
    savePending('owner',pending);
    expect(loadPending('owner')).toEqual(pending);
  });

  it('keeps the messenger and the questions of a pending conversation create for its retry', () => {
    const draft: SandboxDraft = {...terminalDraft('42'), launch: 'codex'};
    const pending: PendingCreation = {owner: 'owner', key: 'key', initialOperation: 'initial', state: 'checking', draft,
      headless: {kind: 'codex', model: 'model', effort: 'low'}, messenger: 'project', askQuestions: false, requestDispatched: true};
    savePending('owner', pending);
    expect(loadPending('owner')).toEqual(pending);
    savePending('owner', {...pending, messenger: 'everyone' as PendingCreation['messenger']});
    expect(loadPending('owner')).toBeNull();
    savePending('owner', {...pending, askQuestions: 'on' as unknown as boolean});
    expect(loadPending('owner')).toBeNull();
  });

  it('keeps the peer of a pending pair, whose agent may differ from the draft', () => {
    const draft: SandboxDraft = {...terminalDraft('42'), launch: 'claude'};
    const pending: PendingCreation = {owner: 'owner', key: 'key', initialOperation: 'initial', state: 'checking', draft,
      headless: {kind: 'claude', model: 'opus', effort: 'high'}, peer: {kind: 'codex', model: 'sol', effort: 'medium'}, requestDispatched: true};
    savePending('owner', pending);
    expect(loadPending('owner')).toEqual(pending);
    // A solo retry of the same key would be another request.
    savePending('owner', {...pending, peer: {kind: 'codex', model: '', effort: 'medium'}});
    expect(loadPending('owner')).toBeNull();
    savePending('owner', {...pending, headless: undefined});
    expect(loadPending('owner')).toBeNull();
  });

  it('keeps drafts owner scoped without inventing a successful repository history', () => {
    for (let index = 0; index < 7; index++) saveAccepted('owner-a', terminalDraft(String(index)))
    saveAccepted('owner-a', terminalDraft('4'))
    expect(loadDraft('owner-a')).toEqual(terminalDraft('4'))
    expect(localStorage.getItem(`pandbox.new-sandbox.${location.origin}.owner-a.repositories`)).toBeNull()
    expect(loadDraft('owner-b')).toBeNull()
  })

  it('ignores corrupt storage and preserves a frozen pending operation', () => {
    localStorage.setItem(`pandbox.new-sandbox.${location.origin}.owner-a.draft`, '{broken')
    expect(loadDraft('owner-a')).toBeNull()
    const pending: PendingCreation = { owner: 'owner-a', key: 'request-key', initialOperation: 'initial-request-key', draft: { repository: '', launch: 'codex', profile: { id: 'default', revision: 1 }, agentFullAccess: false }, state: 'submitting' }
    savePending('owner-a', pending)
    expect(loadPending('owner-a')).toEqual(pending)
    savePending('owner-a', null)
    expect(loadPending('owner-a')).toBeNull()
  })

  it('drops obsolete setup fields and keeps unknown creation cancellation across reload', () => {
    const draft = {...terminalDraft('42'), projectSetup: {spec: {mode:'command', working_directory:'sub', command:'false'}}};
    localStorage.setItem(`pandbox.new-sandbox.${location.origin}.owner-a.draft`, JSON.stringify({revision:3,value:draft}));
    expect(loadDraft('owner-a')).toEqual(terminalDraft('42'));
    const pending = {owner:'owner-a',key:'accepted-key',initialOperation:'initial-key',state:'checking' as const,draft,requestDispatched:true,cancelRequested:true};
    savePending('owner-a',pending);
    expect(loadPending('owner-a')).toEqual({...pending,draft:terminalDraft('42')});
  })

	it('rejects prior draft and pending formats without transferring them', () => {
		const prior = { repository: '', launch: 'terminal', tools: [{ name: 'codex', version: '0.154.0', full_access: false }] }
		localStorage.setItem(`pandbox.new-sandbox.${location.origin}.owner-a.draft`, JSON.stringify({ revision: 1, value: prior }))
		localStorage.setItem(`pandbox.new-sandbox.${location.origin}.owner-a.pending`, JSON.stringify({ revision: 2, value: { owner: 'owner-a', key: 'key', initialOperation: 'operation', state: 'checking', draft: prior } }))
		expect(loadDraft('owner-a')).toBeNull()
		expect(loadPending('owner-a')).toBeNull()
	})
})
