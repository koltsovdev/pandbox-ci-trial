#!/usr/bin/env python3
"""Public return policy and restart fences, without an Engine."""
from pathlib import Path
import io
import json
import subprocess
import tarfile
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, call, patch

from public_release import load_saved_release, MANIFEST_NAME, PUBLIC_IDENTITY_BIND, SIGNATURES_NAME
from public_release_test import SignedFixture, encoded
from public_update import (CODEX_HOME_PROBE, CODEX_HOME_RESTORE, Maintenance, pending_operation, record_release,
                           stage_codex_private_directory, updater)
from public_update_backup import VolumeIdentity
from update_diagnostics import DockerCallTimeout, Refusal


class PublicCutoverTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.state = Path(directory.name)
        self.engine = SimpleNamespace(deadline=time.monotonic()+400, call=Mock())
        self.installation = dict(installation_id='fixture')
        self.graph_a = dict(kind='public', version='v1.2.3', manifest_sha256='1'*64, root='verified-A',
                            images=dict(manager='image-a', tool_worker='worker-a'))
        self.graph_b = dict(kind='public', version='v1.2.4', manifest_sha256='2'*64, root='verified-B',
                            images=dict(manager='image-b', tool_worker='worker-b'))
        self.intent = dict(kind='public', phase='prepared', installation_id='fixture', started_at=1.0,
                           previous=self.graph_a, desired=self.graph_b, candidate_start_dispatched=False,
                           previous_containers={'pandbox':'a','tool-worker':'w'},
                           candidate_generation='generation', previous_worker={'running':False})
        self.maintenance = object.__new__(Maintenance)
        self.maintenance.__dict__.update(state=self.state, engine=self.engine, installation=self.installation,
            settings={}, intent=self.intent, receipt=dict(current=self.graph_a, update=self.intent),
            graph=Mock(side_effect=lambda record, **kwargs:(record, None)),
            verify_old=Mock(), prove_a_still_quiet=Mock(), start_original_mongo=Mock(), confirm_candidate=Mock(),
            restore_mongo=Mock(), restore_credentials=Mock(return_value=None), start_codex=Mock())
        self.saved = []
        self.maintenance.save = lambda: self.saved.append((self.intent['phase'],self.intent['candidate_start_dispatched']))
        self.maintenance.finish = Mock(return_value='rolled_back')

    def test_public_identity_mount_accepts_compose_omitting_false_but_refuses_auto_create(self):
        for graph in (self.graph_a, self.graph_b):
            graph['root'] = self.state / graph['root']
            deploy = graph['root'] / 'deploy'
            deploy.mkdir(parents=True)
            (deploy / 'compose.yaml').write_text('services:\n  pandbox:\n    volumes:\n' + PUBLIC_IDENTITY_BIND)
        mount = dict(type='bind', read_only=True, source=str(self.state / 'public/manager'),
                     target='/var/lib/pandbox/public-release', bind={})
        rendered = dict(services={'mongo': {'image': 'mongo'}, 'docker-proxy': {'image': 'proxy'},
                                  'pandbox': {'volumes': [mount]}}, networks={}, volumes={})
        with patch.object(updater, 'compose', side_effect=lambda *_: json.dumps(rendered)):
            self.maintenance.verify_infrastructure(self.graph_a, self.graph_b)
            mount['bind']['create_host_path'] = False
            self.maintenance.verify_infrastructure(self.graph_a, self.graph_b)
            mount['bind']['create_host_path'] = True
            with self.assertRaisesRegex(Refusal, 'public Manager identity mount changed'):
                self.maintenance.verify_infrastructure(self.graph_a, self.graph_b)
            mount['bind'].clear()
            path = self.graph_b['root'] / 'deploy/compose.yaml'
            path.write_text(path.read_text().replace('create_host_path: false', 'create_host_path: true'))
            with self.assertRaisesRegex(Refusal, 'public Manager identity mount changed'):
                self.maintenance.verify_infrastructure(self.graph_a, self.graph_b)

    def test_backup_resolves_the_docker_volume_name_and_refuses_unproven_mounts(self):
        mount = dict(Type='volume', Source='/var/lib/docker/volumes/data/_data', Destination='/data/db',
                     Name='pandbox-data', RW=True)
        mongo = dict(Id='mongo', Image='image', Mounts=[mount],
                     NetworkSettings={'Networks': {'pandbox-network': {'NetworkID': 'network'}}})
        self.maintenance.settings['baseline'] = {'infrastructure': {'mongo': 'mongo'}}
        self.engine.inspect = Mock(return_value={'CreatedAt': 'created'})
        rendered = dict(services={'mongo': {'image': 'mongo@sha256:fixture'}},
                        networks={'application': {'name': 'pandbox-network'}})
        with patch.object(updater, 'compose', return_value=json.dumps(rendered)):
            _, volume = self.maintenance.mongo(self.graph_a, {'mongo': mongo})
            self.assertEqual(volume, VolumeIdentity('pandbox-data', 'created'))
            self.engine.inspect.assert_called_once_with('volume', 'pandbox-data')
            for invalid in (dict(mount, Type='bind'), dict(mount, RW=False), dict(mount, Name=None)):
                self.engine.inspect.reset_mock()
                mongo['Mounts'] = [invalid]
                with self.assertRaisesRegex(Refusal, 'writable named volume'):
                    self.maintenance.mongo(self.graph_a, {'mongo': mongo})
                self.engine.inspect.assert_not_called()

    def test_restored_mongo_requires_the_exact_target_volume_name(self):
        target = VolumeIdentity('pandbox-restored', 'created')
        self.maintenance.restore_mongo_command = Mock(return_value=(['compose'], {}))
        mount = dict(Type='volume', Destination='/data/db', Name=target.name, RW=True)
        self.maintenance.inventory = Mock(return_value={'mongo': {'Id': 'restored', 'Mounts': [mount]}})
        with patch('public_update.wait_mongo') as wait:
            self.assertEqual(self.maintenance.create_mongo(self.graph_a, target), 'restored')
            wait.assert_called_once_with(self.engine, 'restored')
            mount['Name'] = 'other'
            with self.assertRaisesRegex(Refusal, 'does not bind the exact target'):
                self.maintenance.create_mongo(self.graph_a, target)

    def test_first_start_fence_precedes_the_lost_provider_reply(self):
        def start(*args, before_start, **kwargs):
            self.assertFalse(self.intent['candidate_start_dispatched'])
            before_start()
            self.assertEqual(self.saved[-1], ('submitted', True))
            raise DockerCallTimeout('the first start acknowledgement was lost')
        with patch.object(updater, 'replace_services', side_effect=start):
            with self.assertRaises(DockerCallTimeout):
                self.maintenance.start_candidate(self.graph_b,'volume')
        with self.assertRaisesRegex(Refusal,'ordinary rollback'):
            self.maintenance.rollback()
        self.assertFalse(self.maintenance.confirm_candidate.called)
        self.assertEqual(self.intent['candidate_probe_volume'],'volume')

    def test_stop_failure_leaves_no_start_dispatch_evidence(self):
        with patch.object(updater, 'replace_services', side_effect=Refusal('failed to stop A')):
            with self.assertRaises(Refusal):
                self.maintenance.start_candidate(self.graph_b,'volume')
        self.assertEqual(self.saved, [])
        self.assertFalse(self.intent['candidate_start_dispatched'])
        self.assertEqual(self.intent['phase'],'prepared')

    def test_candidate_does_not_start_after_a_resumes_writes(self):
        self.maintenance.prove_a_still_quiet.side_effect = Refusal('A resumed')
        with patch.object(updater,'replace_services') as replacement:
            with self.assertRaisesRegex(Refusal,'A resumed'):
                self.maintenance.start_candidate(self.graph_b,'volume')
        self.assertFalse(self.intent['candidate_start_dispatched'])
        self.maintenance.start_original_mongo.assert_not_called()
        replacement.assert_not_called()

    def test_return_is_marked_before_a_can_write_and_keeps_the_worker_stopped(self):
        self.maintenance.inventory = Mock(return_value={
            'pandbox':dict(Id='a',Image='image-a',State=dict(Running=False)),
            'tool-worker':dict(Id='w',Image='worker-a',State=dict(Running=False))})
        def mongo():
            self.assertEqual(self.saved[-1],('returning',False))
        self.maintenance.start_original_mongo.side_effect = mongo
        with patch('public_update.pinned_images'),patch.object(updater,'ensure_deploy_hold',return_value='hold'):
            self.assertEqual(self.maintenance.rollback(),'rolled_back')
        self.engine.call.assert_called_once_with(['start','a'])
        self.maintenance.finish.assert_called_once_with('rolled_back')

    def test_retry_after_a_return_has_started_cannot_reuse_the_old_copy(self):
        self.intent['phase']='returning'
        self.intent['backup']={'path':'original-receipt'}
        with self.assertRaisesRegex(Refusal,'finish the earlier no-write return'):
            self.maintenance.update('v1.2.4')
        self.engine.call.assert_not_called()
        self.assertEqual(self.intent['backup']['path'],'original-receipt')

    def test_submitted_retry_observes_and_refuses_missing_candidate_without_restarting(self):
        self.intent.update(phase='submitted',candidate_start_dispatched=True,backup={'path':'original-receipt'})
        self.maintenance.inventory=Mock(return_value={})
        with patch.object(updater,'pending_candidates',return_value={}),patch.object(updater,'replace_services') as replace:
            with self.assertRaisesRegex(Refusal,'outcome is unconfirmed'):
                self.maintenance.update('v1.2.4')
        replace.assert_not_called()
        self.assertEqual(self.saved,[])
        self.assertEqual(self.intent['backup']['path'],'original-receipt')

    def test_restore_requires_the_verified_exact_cutoff_before_mutating(self):
        self.intent.update(phase='committed',candidate_start_dispatched=True)
        self.maintenance.backup=Mock(return_value=({'cutoff':'2026-11-26T12:00:00+00:00'}, {}, self.graph_a,None,None))
        path=self.state/'receipt.json'
        with patch.object(updater,'ensure_deploy_hold') as hold:
            with self.assertRaisesRegex(Refusal,'restore loses records written after'):
                self.maintenance.restore(path,'2026-11-26T12:00:01+00:00')
        hold.assert_not_called()
        self.maintenance.restore_mongo.assert_not_called()
        self.engine.call.assert_not_called()

    def test_explicit_restore_applies_key_and_credentials_before_first_a_start(self):
        self.intent.update(phase='committed',candidate_start_dispatched=True)
        self.maintenance.settings={'baseline':{'key_mount':{'Source':'/key'}}}
        self.maintenance.backup=Mock(return_value=({'cutoff':'cutoff'}, {'key':b'fixture'},self.graph_a,None,None))
        calls=[]
        self.maintenance.restore_mongo.side_effect=lambda *a: calls.append('mongo')
        self.maintenance.restore_credentials.side_effect=lambda *a: calls.append('auth')
        self.maintenance.hide_identity=Mock()
        self.maintenance.finish.return_value='restored'

        def start(*args, before_start):
            self.assertTrue(self.intent['restore_auth_verified'])
            self.assertFalse(self.intent.get('restore_a_dispatched',False))
            before_start()
            self.assertTrue(self.intent['restore_a_dispatched'])
            self.assertEqual(calls,['mongo','key','auth'])
            self.assertTrue(args[-1]['keep_worker_stopped'])

        with patch('public_update.pinned_images'),patch.object(updater,'ensure_deploy_hold'), \
                patch('public_update.restore_key',side_effect=lambda *a:calls.append('key')), \
                patch.object(updater,'replace_services',side_effect=start) as replacement:
            self.assertEqual(self.maintenance.restore(self.state/'receipt.json','cutoff'),'restored')
        self.assertEqual(replacement.call_count,1)
        self.maintenance.finish.assert_called_once_with('restored')

    def test_codex_restart_requires_the_durable_auth_result_before_dispatch(self):
        self.intent.update(phase='committed', candidate_start_dispatched=True, restore_auth={'codex': {}})
        operation = self.maintenance
        operation.settings = {'baseline': {'key_mount': {'Source': '/key'}}}
        operation.backup = Mock(return_value=({'cutoff': 'cutoff'}, {'key': b'fixture'}, self.graph_a, None, None))
        operation.hide_identity = Mock()
        operation.restore_credentials.return_value = 'exact-codex-owner'
        operation.finish.return_value = 'restored'
        save = operation.save
        durable = []

        def record():
            durable.append(dict(self.intent))
            save()

        def start(evidence, *, expected):
            self.assertEqual(evidence, self.intent['restore_auth'])
            self.assertEqual(durable[-1]['restore_codex_restart'], expected)
            self.assertTrue(durable[-1]['restore_auth_verified'])
            if operation.start_codex.call_count == 1:
                raise DockerCallTimeout('lost owner start reply')

        operation.save = record
        operation.start_codex.side_effect = start
        with patch('public_update.pinned_images'), patch.object(updater, 'ensure_deploy_hold'), \
                patch('public_update.restore_key'), patch('public_update.read_key', return_value=b'fixture'), \
                patch.object(updater, 'replace_services') as replace:
            with self.assertRaises(DockerCallTimeout):
                operation.restore(self.state / 'receipt.json', 'cutoff')
            replace.assert_not_called()
            self.assertEqual(operation.restore(self.state / 'receipt.json', 'cutoff'), 'restored')
        self.assertEqual(operation.start_codex.call_count, 2)
        operation.restore_credentials.assert_called_once()

    def test_restore_a_lost_reply_rechecks_without_reapplying_credentials(self):
        self.intent.update(phase='restoring',candidate_start_dispatched=True,restore_auth_verified=True,restore_a_dispatched=True)
        self.maintenance.settings={'baseline':{'key_mount':{'Source':'/key'}}}
        self.maintenance.backup=Mock(return_value=({'cutoff':'cutoff'}, {'key':b'fixture'},self.graph_a,None,None))
        self.maintenance.hide_identity=Mock()
        with patch('public_update.pinned_images'),patch.object(updater,'ensure_deploy_hold'), \
                patch('public_update.read_key',return_value=b'fixture'),patch.object(updater,'replace_services') as replace:
            self.maintenance.restore(self.state/'receipt.json','cutoff')
        self.maintenance.restore_credentials.assert_not_called()
        replace.assert_not_called()
        self.maintenance.verify_old.assert_called_once()
        self.maintenance.finish.assert_called_once_with('restored')

    def test_interrupted_unpack_requires_previous_writer_readback_and_fresh_volume(self):
        old = VolumeIdentity('old-target','then')
        fresh = VolumeIdentity('fresh-target','now')
        self.intent.update(phase='restoring',restore_stop={},restore_transfer_dispatched=True,
                           restore_target=dict(name=old.name,created_at=old.created_at))
        driver = Mock()
        driver.prove_retired_target_unattached.side_effect = Refusal('still active')
        self.maintenance.make_restore_volume = Mock(return_value=fresh)
        with patch('public_update.parse_stop_record'),patch('public_update.restore_backup') as restore:
            with self.assertRaisesRegex(Refusal,'still active'):
                self.maintenance.unpack_restore(driver,{'mongo_seal':'seal'})
            self.maintenance.make_restore_volume.assert_not_called()
            restore.assert_not_called()
            driver.prove_retired_target_unattached.side_effect = None
            self.maintenance.unpack_restore(driver,{'mongo_seal':'seal'})
        self.assertEqual(self.intent['restore_target_sequence'],1)
        self.assertTrue(self.intent['restore_unpacked'])
        self.assertEqual(restore.call_args.args[3],fresh)
        self.assertEqual(restore.call_args.args[2],'seal')

    def test_unexpected_post_prepare_failure_returns_a_before_any_candidate_start(self):
        operation = self.maintenance
        operation.intent = None
        operation.graph.side_effect = lambda record, **kwargs: (record, SimpleNamespace(version=self.graph_a['version']))
        operation.observe_current = Mock(return_value={})
        operation.scratch = self.state
        operation.stage = Mock(return_value=SimpleNamespace(archive_name='verified.tar'))
        operation.trust = {}
        operation.verify_infrastructure, operation.restore_mongo_command = Mock(), Mock()
        operation.start_candidate = Mock()
        operation.begin_backup = Mock(side_effect=TypeError('private provider value'))
        operation.return_without_write = Mock()
        operation.installation = {'platform': 'linux/amd64', 'project_name': 'proof'}
        self.engine.context = 'engine'
        operation.begin = Mock(side_effect=lambda *_: setattr(operation, 'intent', self.intent))
        with patch('public_update.published_images'), patch('public_update.record_release', return_value=self.graph_b), \
             patch('public_update.preserve_bundle'), patch.object(updater, 'verify_compose'), \
             patch.object(updater, 'probe_preflight'), patch.object(updater, 'pool_transition', return_value=False):
            with self.assertRaises(TypeError):
                operation.update(self.graph_b['version'])
        operation.return_without_write.assert_called_once_with()
        operation.start_candidate.assert_not_called()
        self.assertEqual(operation.step, 'pre_update_backup')

    def pool_update(self, rooms, steps):
        operation = self.maintenance
        operation.intent = None
        operation.graph.side_effect = lambda record, **kwargs: (record, SimpleNamespace(version=self.graph_a['version']))
        operation.observe_current = Mock(return_value={'mongo': {'Id': 'mongo'}})
        operation.scratch = self.state
        operation.stage = Mock(return_value=SimpleNamespace(archive_name='verified.tar'))
        operation.trust = {}
        operation.verify_infrastructure, operation.restore_mongo_command = Mock(), Mock()
        operation.begin = Mock(side_effect=lambda *_: (steps.append('begin'), setattr(operation, 'intent', self.intent)))
        operation.begin_backup = Mock(side_effect=lambda *_: steps.append('backup'))
        operation.start_candidate = Mock(side_effect=lambda *_: steps.append('start') or 'committed')
        operation.installation = {'platform': 'linux/amd64', 'project_name': 'proof', 'installation_id': 'fixture'}
        self.engine.context = 'engine'
        with patch('public_update.published_images'), patch('public_update.record_release', return_value=self.graph_b), \
             patch('public_update.preserve_bundle'), patch.object(updater, 'verify_compose'), \
             patch.object(updater, 'probe_preflight'), patch.object(updater, 'pool_transition', return_value=True), \
             patch.object(updater, 'open_rooms', side_effect=lambda *args: steps.append('rooms') or rooms) as checked:
            try:
                return operation.update(self.graph_b['version'])
            finally:
                checked.assert_called_once_with(self.engine, operation.installation, 'mongo')

    def test_first_pool_release_refuses_open_rooms_before_any_stop(self):
        steps = []
        with self.assertRaisesRegex(Refusal, 'Please close all rooms'):
            self.pool_update((False, ['sandbox']), steps)
        self.assertEqual(steps, ['rooms'])

    def test_first_pool_release_checks_rooms_before_it_begins(self):
        steps = []
        self.assertEqual(self.pool_update((False, []), steps), 'committed')
        self.assertEqual(steps, ['rooms', 'begin', 'backup', 'start'])

    def test_the_slice_is_checked_before_the_intent_and_the_backup(self):
        steps = []
        def busy(engine, installation, graph):
            steps.append('slice')
            self.assertLessEqual(engine.deadline, deadline - updater.ROLLBACK_SECONDS)
            raise Refusal(updater.ROOMS_OPEN, code=updater.ROOMS_OPEN_CODE)
        deadline = self.engine.deadline = time.monotonic() + 600
        with patch.object(updater, 'check_candidate_slice', side_effect=busy), \
                self.assertRaisesRegex(Refusal, 'Please close all rooms') as caught:
            self.pool_update((False, []), steps)
        self.assertEqual(caught.exception.code, updater.ROOMS_OPEN_CODE)
        self.assertEqual(steps, ['rooms', 'slice'])
        self.assertEqual(self.engine.deadline, deadline)

    def pool_backup(self, rooms, steps):
        operation = self.maintenance
        authority = SimpleNamespace(container=SimpleNamespace(id='mongo'), network_id='network')
        operation.mongo = Mock(return_value=(authority, VolumeIdentity('volume', 'created')))
        operation.quiet = Mock(side_effect=lambda *_: steps.append('quiet'))
        operation.capture_auth = Mock(side_effect=lambda *_: steps.append('capture_auth'))
        operation.seal_backup = Mock(side_effect=lambda *_: steps.append('seal'))
        operation.pool_transition = True
        copy = Mock()
        copy.stop.side_effect = lambda *args, before_mongo_stop, **kwargs: (steps.append('stop'), before_mongo_stop(), SimpleNamespace(mongo='stopped'))[-1]
        operation.copy_engine = Mock(return_value=copy)
        inventory = {service: dict(Id=service, Image='image') for service in ('pandbox', 'tool-worker', 'mongo')}
        with patch.object(updater, 'open_rooms', side_effect=lambda *args: steps.append('rooms') or rooms), \
             patch('public_update.asdict', side_effect=vars):
            operation.begin_backup(self.graph_a, inventory)

    def test_room_opened_before_the_mongo_stop_refuses_the_backup(self):
        steps = []
        with self.assertRaisesRegex(Refusal, 'Please close all rooms'):
            self.pool_backup((True, []), steps)
        self.assertEqual(steps, ['quiet', 'stop', 'quiet', 'rooms'])
        self.assertNotIn('source_stop', self.intent)

    def test_rooms_are_rechecked_after_the_writers_stop_and_before_the_auth_capture(self):
        steps = []
        self.pool_backup((False, []), steps)
        self.assertEqual(steps, ['quiet', 'stop', 'quiet', 'rooms', 'capture_auth', 'seal'])
        self.assertEqual(self.intent['source_stop'], {'mongo': 'stopped'})

    def test_maintenance_auth_uses_exact_release_image_and_private_read_only_inputs(self):
        operation = self.maintenance
        operation.settings = {'baseline': {'key_mount': {'Source': '/private/encryption-key'}}}
        operation.installation.update(engine_id='pinned-engine', platform='linux/amd64', project_name='fixture-project',
                                      state_dir=str(self.state), install_attempt_id='attempt')
        proof = self.state / 'protected-proof'
        operation.maintenance_auth(self.graph_a, 'exact-network', 'restore-reconcile', 'runtime-image',
                                   '/run/pandbox-restore-auth.json', proof=proof)
        command = self.engine.call.call_args.args[0]
        self.assertIn('type=bind,src=/private/encryption-key,dst=/run/secrets/pandbox_encryption_key,readonly', command)
        self.assertIn('type=bind,src='+str(proof)+',dst=/run/pandbox-restore-auth.json,readonly', command)
        self.assertEqual(command[command.index('--network') + 1], 'exact-network')
        self.assertEqual(command[command.index('--entrypoint') + 1], '/app/pandbox')
        self.assertEqual(command[-6:], ['image-a', 'auth', 'restore-reconcile', 'fixture', 'runtime-image',
                                        '/run/pandbox-restore-auth.json'])
        self.assertEqual(self.engine.call.call_args.kwargs['timeout'], 75)

    def test_restore_auth_passes_only_protected_authority_and_never_starts_a_declined_owner(self):
        operation = self.maintenance
        del operation.restore_credentials
        operation.scratch = self.state
        operation.inventory = Mock(return_value={'mongo': {'Id': 'restored-mongo', 'NetworkSettings': {
            'Networks': {'application': {'NetworkID': 'network'}}}}})
        saved = {'codex': {'generation': 'g1', 'keep': True, 'writer': {'ContainerID': 'codex'}}}
        self.intent['restore_auth'] = saved
        operation.restore_codex_home = Mock(return_value=False)
        self.graph_a['images']['sandbox_base'] = 'exact-role-image'
        proofs = []

        def reconcile(graph, network, *args, proof):
            self.assertEqual(graph, self.graph_a)
            self.assertEqual(network, 'network')
            self.assertEqual(args, ('restore-reconcile', 'exact-role-image', '/run/pandbox-restore-auth.json'))
            self.assertEqual(proof.stat().st_mode & 0o777, 0o600)
            observed = json.loads(proof.read_bytes())
            proofs.append(observed)
            return json.dumps({'codex_restart': 'codex' if observed['codex']['keep'] else ''})

        operation.maintenance_auth = Mock(side_effect=reconcile)
        operation.restore_credentials(self.graph_a, Mock(), {'sha256': 'verified'})
        self.assertEqual(proofs, [saved, {'codex': dict(saved['codex'], keep=False)}])
        operation.start_codex.assert_not_called()
        self.assertEqual(list(self.state.iterdir()), [])

    def test_committed_b_does_not_offer_in_place_undo(self):
        self.intent.update(phase='committed',candidate_start_dispatched=True)
        with self.assertRaisesRegex(Refusal,'pre-update backup for restore'):
            self.maintenance.rollback()
        self.maintenance.start_original_mongo.assert_not_called()

    def test_foreign_or_unrecognized_receipt_cannot_authorize_a_public_phase(self):
        receipt=dict(installation_id='fixture',update=self.intent)
        self.assertIs(pending_operation(receipt),self.intent)
        for change in (dict(phase='unknown'),dict(installation_id='other'),dict(candidate_start_dispatched=None)):
            with self.subTest(change=change),self.assertRaises(Refusal):
                pending_operation(dict(installation_id='fixture',update=dict(self.intent,**change)))


class CodexRestartPolicyTest(unittest.TestCase):
    def setUp(self):
        self.evidence = {'codex': {'keep': True, 'writer': {'ContainerID': 'owner-id', 'Running': True}}}
        self.owner = {'Id': 'owner-id', 'HostConfig': {'RestartPolicy': {'Name': 'no'}},
                      'State': {'Running': False, 'Restarting': False}}
        self.engine = SimpleNamespace(call=Mock(side_effect=self.command))
        self.operation = object.__new__(Maintenance)
        self.operation.engine = self.engine
        self.operation.inspect_codex = Mock(side_effect=lambda proof: (self.owner, None))

    def command(self, args):
        if args == ['start', 'owner-id']:
            self.owner['State']['Running'] = True
        elif args == ['update', '--restart=unless-stopped', 'owner-id']:
            self.owner['HostConfig']['RestartPolicy']['Name'] = 'unless-stopped'
        else:
            self.fail(f'unexpected command {args!r}')

    def test_start_restores_the_policy_and_rechecks_the_same_writer(self):
        self.operation.start_codex(self.evidence, expected='owner-id')
        self.assertTrue(self.owner['State']['Running'])
        self.assertEqual(self.owner['HostConfig']['RestartPolicy']['Name'], 'unless-stopped')
        self.assertEqual(self.engine.call.call_args_list, [
            call(['start', 'owner-id']), call(['update', '--restart=unless-stopped', 'owner-id'])
        ])
        self.assertEqual(self.operation.inspect_codex.call_args_list, [call(self.evidence['codex'])] * 2)

    def test_a_running_retry_restores_the_policy_without_starting_again(self):
        self.owner['State']['Running'] = True
        self.operation.start_codex(self.evidence)
        self.engine.call.assert_called_once_with(['update', '--restart=unless-stopped', 'owner-id'])
        self.engine.call.reset_mock()
        self.operation.start_codex(self.evidence)
        self.engine.call.assert_not_called()
        self.assertEqual(self.operation.inspect_codex.call_args_list, [call(self.evidence['codex'])] * 4)

    def test_stopped_declined_or_different_authority_cannot_reenable_restart(self):
        proof = self.evidence['codex']
        proof['predecessor'] = {'ContainerID': 'preceding-owner', 'Running': True}
        proof['writer']['Running'] = False
        self.operation.start_codex(self.evidence)
        proof['writer']['Running'] = True
        proof['keep'] = False
        self.operation.start_codex(self.evidence)
        proof['keep'] = True
        with self.assertRaisesRegex(Refusal, 'does not match the exact live authority'):
            self.operation.start_codex(self.evidence, expected='different-owner')
        self.operation.inspect_codex.assert_not_called()
        self.engine.call.assert_not_called()

    def test_running_alone_does_not_confirm_the_restart_policy(self):
        def start_only(args):
            if args == ['start', 'owner-id']:
                self.owner['State']['Running'] = True

        self.engine.call.side_effect = start_only
        with self.assertRaisesRegex(Refusal, 'restart policy could not be verified'):
            self.operation.start_codex(self.evidence)
        self.assertTrue(self.owner['State']['Running'])
        self.assertEqual(self.owner['HostConfig']['RestartPolicy']['Name'], 'no')


class CodexHomeRecoveryTest(unittest.TestCase):
    def archive(self, unsafe=None):
        raw = io.BytesIO()
        with tarfile.open(fileobj=raw, mode='w') as archive:
            directory = tarfile.TarInfo('./.codex-owner')
            directory.type = tarfile.DIRTYPE
            archive.addfile(directory)
            for name, value in (('./.codex-owner/auth.json', b'fixture-authority'),
                                ('./.codex-owner/config.toml', b'fixture-settings'),
                                ('./outside', b'other-home-content')):
                entry = tarfile.TarInfo(name)
                entry.size = len(value)
                archive.addfile(entry, io.BytesIO(value))
            if unsafe:
                extra = tarfile.TarInfo(unsafe)
                extra.type = tarfile.SYMTYPE
                extra.linkname = '/outside'
                archive.addfile(extra)
        raw.seek(0)
        return raw

    def test_restore_of_exact_private_directory_is_atomic_and_preserves_later_live_contents(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            staged = io.BytesIO()
            self.assertTrue(stage_codex_private_directory(self.archive(), staged, time.monotonic() + 2))
            probe = CODEX_HOME_PROBE.replace('/owner-home', work)
            restore = CODEX_HOME_RESTORE.replace('/owner-home', work)

            def call(script, **kwargs):
                return subprocess.run(['/bin/sh', '-ceu', script], capture_output=True, check=True, **kwargs).stdout

            self.assertEqual(call(probe), b'missing')
            call(restore, input=staged.read())
            self.assertEqual(call(probe), b'present')
            authority = root / '.codex-owner/auth.json'
            self.assertEqual(authority.read_bytes(), b'fixture-authority')
            self.assertEqual(authority.stat().st_mode & 0o777, 0o600)
            self.assertEqual((root / '.codex-owner/config.toml').read_bytes(), b'fixture-settings')
            self.assertFalse((root / 'outside').exists())
            authority.write_bytes(b'later-refresh')
            with self.assertRaises(subprocess.CalledProcessError):
                call(restore, input=staged.getvalue())
            self.assertEqual(authority.read_bytes(), b'later-refresh')

    def test_existing_private_directory_aborts_before_reading_the_archive(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            home = root / '.codex-owner'
            home.mkdir()
            authority = home / 'auth.json'
            authority.write_bytes(b'live-authority')
            restore = CODEX_HOME_RESTORE.replace('/owner-home', work)
            result = subprocess.run(['/bin/sh', '-ceu', restore], input=b'not a tar archive', capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertEqual(result.stderr, b'')
            self.assertEqual(authority.read_bytes(), b'live-authority')

    def test_missing_or_empty_auth_aborts_before_publishing_the_staged_directory(self):
        for present in (False, True):
            with self.subTest(auth_file_present=present), tempfile.TemporaryDirectory() as work:
                raw = io.BytesIO()
                with tarfile.open(fileobj=raw, mode='w') as archive:
                    directory = tarfile.TarInfo('./.codex-owner')
                    directory.type = tarfile.DIRTYPE
                    directory.mode = 0o700
                    archive.addfile(directory)
                    if present:
                        archive.addfile(tarfile.TarInfo('./.codex-owner/auth.json'))
                restore = CODEX_HOME_RESTORE.replace('/owner-home', work)
                result = subprocess.run(['/bin/sh', '-ceu', restore], input=raw.getvalue(), capture_output=True)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((Path(work) / '.codex-owner').exists())
                self.assertEqual(list(Path(work).iterdir()), [])

    def test_staging_refuses_links_and_traversal_within_the_private_directory(self):
        for name in ('./.codex-owner/lure', './.codex-owner/../outside'):
            with self.subTest(name=name):
                self.assertFalse(stage_codex_private_directory(self.archive(name), io.BytesIO(), time.monotonic() + 2))


class SavedReleaseProof(unittest.TestCase):
    def test_saved_archive_is_rechecked_and_materialized_fresh(self):
        with tempfile.TemporaryDirectory() as directory:
            base=Path(directory)
            fixture_root = base/'fixture'
            fixture_root.mkdir()
            fixture=SignedFixture(fixture_root)
            state=base/'state'
            manifest=encoded(fixture.manifest)
            selected=fixture.verified()
            record=record_release(state,selected,{},'test')
            root=Path(record['root'])
            root.mkdir(mode=0o700,parents=True)
            files={MANIFEST_NAME:manifest,SIGNATURES_NAME:fixture.signatures(manifest,'old'),
                   selected.archive_name:(fixture.directory/selected.archive_name).read_bytes()}
            for name,data in files.items():
                (root/name).write_bytes(data)
                (root/name).chmod(0o600)
            first=base/'first'
            load_saved_release(state,record,fixture.public_keys('old'),first)
            self.assertTrue((first/'deploy/install.sh').is_file())
            signed=root/selected.archive_name
            signed.write_bytes(files[selected.archive_name][:-1]+b'X')
            with self.assertRaisesRegex(ValueError,'archive checksum'):
                load_saved_release(state,record,fixture.public_keys('old'),base/'second')
            self.assertFalse((base/'second').exists())


if __name__=='__main__':
    unittest.main()
