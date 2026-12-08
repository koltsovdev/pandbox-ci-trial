#!/usr/bin/env python3
"""Test the physical-copy boundary with file-backed fixtures and a fake Engine."""
import copy
from dataclasses import asdict, replace
import hashlib
import io
import json
import os
import shlex
from pathlib import Path
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest
from unittest.mock import patch

import public_update_backup as backup


IMAGE = 'sha256:' + 'a' * 64
IMAGE_REF = 'mongo:7.0.30@sha256:' + 'c' * 64
IMAGE_PIN = 'mongo@sha256:' + 'c' * 64
NETWORK = 'b' * 64
HELPER = '5' * 64
MANAGER = backup.ContainerIdentity('1' * 64, IMAGE)
WORKER = backup.ContainerIdentity('2' * 64, IMAGE)
MONGO = backup.ContainerIdentity('3' * 64, IMAGE)
TRUSTED = backup.TrustedMongo(MONGO, IMAGE_REF, NETWORK)
FOREIGN = backup.ContainerIdentity('4' * 64, IMAGE)
SOURCE = backup.VolumeIdentity('owned-mongo', '2026-01-01T12:00:00Z')
TARGET = backup.VolumeIdentity('owned-restored-mongo', '2026-01-01T12:01:00Z')
STARTED = '2026-01-01T12:01:00.000000001Z'
FINISHED = '2026-01-01T12:01:55.000000002Z'
PAYLOAD = b'fixture WiredTiger bytes\x00\xff\n'


def new_tar():
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode='w', format=tarfile.GNU_FORMAT) as archive:
        root = tarfile.TarInfo('.')
        root.type = tarfile.DIRTYPE
        archive.addfile(root)
        file = tarfile.TarInfo('./WiredTiger')
        file.size = len(PAYLOAD)
        file.mode = 0o600
        file.uid = file.gid = 999
        archive.addfile(file, io.BytesIO(PAYLOAD))
    return stream.getvalue()


class FixtureEngine:
    def __init__(self):
        self.context = 'disposable'
        self.deadline = time.monotonic() + 60
        self.engine = ('engine-a', 'linux/amd64')
        self.containers = {}
        self.volumes = {}
        self.attached = {SOURCE.name: [MONGO.id], TARGET.name: []}
        self.stop_order = []
        self.reads = 0
        self.mongo_argv = ['mongod', '--bind_ip_all']
        self.signals = []

    def identity(self):
        self.reads += 1
        return self.engine

    def inspect(self, kind, name):
        if kind == 'image':
            if name != IMAGE_PIN:
                raise AssertionError('helper image must be resolved by the trusted digest')
            return dict(Id=IMAGE, Os='linux', Architecture=self.engine[1].split('/')[1])
        return copy.deepcopy((self.volumes if kind == 'volume' else self.containers)[name])

    def call(self, argv, timeout=30):
        if (len(argv) == 7 and argv[:4] == ['ps', '--all', '--no-trunc', '--filter']
                and argv[5:] == ['--format', '{{.ID}}']):
            if argv[4].startswith('volume='):
                return '\n'.join(self.attached[argv[4].split('=', 1)[1]])
            if argv[4].startswith('name=^/'):
                name = argv[4].removeprefix('name=^').removesuffix('$')
                return '\n'.join(key for key, item in self.containers.items() if item.get('Name') == name)
        if argv[:3] == ['exec', MONGO.id, 'mongosh'] and argv[-1] == backup.MONGO_READY:
            return json.dumps(self.mongo_argv)
        if argv[:5] == ['stop', '--signal', 'SIGTERM', '--time', str(backup.STOP_SECONDS)] and len(argv) == 6:
            container = argv[5]
            self.stop_order.append(container)
            self.signals.append(argv[2])
            self.containers[container]['State'].update(Running=False, Status='exited', FinishedAt=FINISHED)
            return container
        if argv == ['rm', HELPER]:
            if self.containers[HELPER]['State']['Status'] != 'exited':
                raise AssertionError('removal of a non-terminal helper')
            del self.containers[HELPER]
            self.attached[TARGET.name].remove(HELPER)
            return HELPER
        raise AssertionError(argv)


class PhysicalCopyContract(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name)
        self.destination = self.path / 'backup'
        # The caller has already authenticated the exact release. The helper
        # gets that manifest digest, without a release verifier or network.
        manifest = hashlib.sha256(b'fixture authenticated manifest bytes').hexdigest()
        self.identity = backup.BackupIdentity(
            'installed-id', 'owned', 'a' * 32, '/var/lib/pandbox-example',
            'engine-a', 'linux/amd64', manifest, 'b' * 24)
        self.engine = FixtureEngine()
        self.copy = backup.MongoCopy(self.engine, self.identity, TRUSTED, return_reserve=5)
        for container in (MANAGER, WORKER, MONGO, FOREIGN):
            self.engine.containers[container.id] = dict(Id=container.id, Image=container.image,
                Config=dict(Labels=self.copy.labels.copy()), Mounts=[],
                State=dict(Running=True, Restarting=False, Status='running', StartedAt=STARTED,
                           FinishedAt='0001-01-01T00:00:00Z', ExitCode=0, OOMKilled=False, Error=''))
        mongo = self.engine.containers[MONGO.id]
        mongo['Config'].update(Entrypoint=['docker-entrypoint.sh'], Cmd=['mongod'])
        mongo.update(Path='docker-entrypoint.sh', Args=['mongod'],
                     NetworkSettings=dict(Networks={'application': {'NetworkID': NETWORK}}))
        mongo['State']['Health'] = {'Status': 'healthy'}
        self.engine.containers[MONGO.id]['Mounts'].append(
            dict(Type='volume', Name=SOURCE.name, Destination='/data/db', RW=True))
        for volume in (SOURCE, TARGET):
            self.engine.volumes[volume.name] = dict(Name=volume.name, CreatedAt=volume.created_at,
                Labels=self.copy.labels.copy(), Driver='local', Scope='local', Options=None)
        self.original_bytes = new_tar()
        self.restored_bytes = None
        self.target_clean = True
        self.transfers = []
        process = patch.object(backup.subprocess, 'run', side_effect=self.transfer)
        self.addCleanup(process.stop)
        self.process = process.start()

    def helper(self, name, *, status='exited', code=0):
        self.engine.containers[HELPER] = dict(
            Id=HELPER, Name='/' + name, Image=IMAGE,
            Config=dict(Labels={**self.copy.labels, backup.RESTORE_ROLE: self.identity.operation_id}),
            HostConfig=dict(NetworkMode='none', RestartPolicy={'Name': 'no'}),
            Mounts=[dict(Type='volume', Name=TARGET.name, Destination='/volume', RW=True)],
            State=dict(Running=status == 'running', Restarting=False, Status=status, StartedAt=STARTED,
                       FinishedAt=FINISHED if status == 'exited' else '0001-01-01T00:00:00Z',
                       ExitCode=code, OOMKilled=False, Error=''))
        self.engine.attached[TARGET.name].append(HELPER)

    def transfer(self, args, **io_options):
        self.assertEqual(args[:5], ['docker', '--context', 'disposable', 'run', '--pull=never'])
        self.assertIn('--network=none', args)
        self.assertIn('--read-only', args)
        self.assertIn('--security-opt=no-new-privileges', args)
        self.assertEqual(io_options['stderr'], subprocess.DEVNULL)
        mounted = args[args.index('--mount') + 1]
        self.transfers.append(mounted)
        if '--interactive' in args:
            self.assertNotIn('--rm', args)
            name = args[args.index('--name') + 1]
            self.assertEqual(name, self.copy.restore_helper_name(TARGET))
            self.assertEqual(mounted, 'type=volume,src=owned-restored-mongo,dst=/volume,volume-nocopy')
            self.assertEqual(args[-4:-1], ['/bin/sh', IMAGE, '-ceu'])
            self.assertIn('entry=$(find /volume -mindepth 1 -maxdepth 1 -printf x -quit); [ -z "$entry" ]', args[-1])
            self.assertIn('tar --numeric-owner -xpf - -C /volume; sync -f /volume', args[-1])
            if not self.target_clean:
                self.helper(name, code=backup.NONEMPTY_TARGET_EXIT)
                return subprocess.CompletedProcess(args, backup.NONEMPTY_TARGET_EXIT)
            self.restored_bytes = io_options['stdin'].read()
            self.helper(name)
        else:
            self.assertIn('--rm', args)
            self.assertEqual(mounted, 'type=volume,src=owned-mongo,dst=/volume,volume-nocopy,readonly')
            self.assertEqual(args[-8:], ['/bin/tar', IMAGE, '--format=gnu', '-C', '/volume', '-cf', '-', '.'])
            io_options['stdout'].write(self.original_bytes)
            io_options['stdout'].flush()
        return subprocess.CompletedProcess(args, 0)

    def stop(self):
        return self.copy.stop(SOURCE, (MANAGER, WORKER), timeout=15)

    def backup(self):
        return backup.create_backup(self.copy, self.destination, self.stop(), timeout=15)

    def restore(self, receipt, *, target=TARGET):
        backup.restore_backup(self.copy, self.destination, receipt, target, timeout=15)

    def test_copy_and_restore_preserve_bytes_and_confirm_stop_order(self):
        receipt = self.backup()
        self.assertEqual(self.engine.stop_order, [MANAGER.id, WORKER.id, MONGO.id])
        self.assertTrue(self.engine.containers[FOREIGN.id]['State']['Running'])
        self.assertEqual(stat.S_IMODE(self.destination.stat().st_mode), 0o700)
        for name in (backup.ARCHIVE, backup.RECEIPT):
            self.assertEqual(stat.S_IMODE((self.destination / name).stat().st_mode), 0o600)
        body = (self.destination / backup.RECEIPT).read_bytes()
        self.assertEqual(receipt, hashlib.sha256(body).hexdigest())
        recorded = json.loads(body)
        self.assertEqual(recorded['stopped']['volume']['name'], SOURCE.name)
        self.assertEqual(recorded['archive']['bytes'], len(self.original_bytes))
        self.assertEqual(recorded['archive']['sha256'], hashlib.sha256(self.original_bytes).hexdigest())

        self.restore(receipt)
        self.assertEqual(self.restored_bytes, self.original_bytes)
        self.assertEqual((self.destination / backup.ARCHIVE).read_bytes(), self.original_bytes)
        self.assertFalse(self.engine.containers[MONGO.id]['State']['Running'])

    def test_completed_copy_is_never_replaced(self):
        stopped = self.stop()
        receipt = backup.create_backup(self.copy, self.destination, stopped, timeout=15)
        original_bytes = self.original_bytes
        self.original_bytes = b'newer data'
        with self.assertRaises(FileExistsError):
            backup.create_backup(self.copy, self.destination, stopped, timeout=15)
        self.assertEqual(self.process.call_count, 1)
        self.restore(receipt)
        self.assertEqual(self.restored_bytes, original_bytes)

    def test_restart_during_copy_prevents_completion(self):
        def restarted(args, **kwargs):
            result = self.transfer(args, **kwargs)
            self.engine.containers[MONGO.id]['State']['StartedAt'] = FINISHED
            return result

        stopped = self.stop()
        self.process.side_effect = restarted
        with self.assertRaisesRegex(backup.Refusal, 'changed after shutdown'):
            backup.create_backup(self.copy, self.destination, stopped, timeout=15)
        self.assertFalse((self.destination / backup.RECEIPT).exists())

    def test_foreign_engine_mount_and_container_fail_before_first_stop(self):
        checks = (
            ('Engine', lambda: setattr(self.engine, 'engine', ('engine-b', 'linux/amd64'))),
            ('platform', lambda: setattr(self.engine, 'engine', ('engine-a', 'linux/arm64'))),
            ('identity', lambda: self.engine.volumes[SOURCE.name].update(CreatedAt=TARGET.created_at)),
            ('installation', lambda: self.engine.volumes[SOURCE.name]['Labels'].update(
                {'io.pandbox.install.attempt': 'f' * 32})),
            ('mount', lambda: self.engine.containers[MONGO.id]['Mounts'][0].update(Name=TARGET.name)),
            ('manager', lambda: self.engine.containers[MANAGER.id]['Config'].update(Labels={'foreign': 'yes'})),
            ('writer', lambda: self.engine.attached[SOURCE.name].append(FOREIGN.id)),
        )
        for name, change in checks:
            with self.subTest(name=name):
                old = copy.deepcopy(self.engine)
                change()
                try:
                    with self.assertRaises(backup.Refusal):
                        self.stop()
                    self.assertEqual(self.engine.stop_order, [])
                    self.process.assert_not_called()
                finally:
                    self.engine = self.copy.engine = old

    def test_live_standard_mongo_and_health_must_be_proven_before_any_stop(self):
        for field, update in (
            ('stale stop', lambda mongo: mongo['State'].update(Running=False, Status='exited', FinishedAt=FINISHED)),
            ('argv', lambda mongo: mongo['Config'].update(Cmd=['sh', '-c', 'exit 0'])),
            ('readiness', lambda mongo: mongo['State'].update(Health={'Status': 'starting'})),
            ('binding', lambda mongo: mongo.update(HostConfig={'PortBindings': {'27017/tcp': []}})),
            ('wire argv', lambda mongo: setattr(self.engine, 'mongo_argv', ['mongod', '--fork'])),
        ):
            with self.subTest(field=field):
                original = copy.deepcopy(self.engine)
                update(self.engine.containers[MONGO.id])
                try:
                    with self.assertRaises(backup.Refusal):
                        self.stop()
                    self.assertEqual(self.engine.stop_order, [])
                    self.process.assert_not_called()
                finally:
                    self.engine = self.copy.engine = original

    def test_resume_reads_back_only_the_fenced_mongo_shutdown_after_a_lost_reply(self):
        call = self.engine.call
        fence = {}

        def lose_stop_reply(args, **kwargs):
            result = call(args, **kwargs)
            if args[0] == 'stop' and args[-1] == MONGO.id:
                self.assertEqual(fence['mongo_started_at'], STARTED)
                raise subprocess.TimeoutExpired(args, 1)
            return result

        def save(started, stopped):
            fence.update(mongo_started_at=started, writers=[asdict(writer) for writer in stopped])

        with patch.object(self.engine, 'call', side_effect=lose_stop_reply):
            with self.assertRaises(subprocess.TimeoutExpired):
                self.copy.stop(SOURCE, (MANAGER, WORKER), timeout=15, fence_mongo_stop=save)
        self.assertFalse(self.engine.containers[MONGO.id]['State']['Running'])
        with patch.object(self.engine, 'call', wraps=call) as observed:
            stopped = self.copy.resume_stop(SOURCE, (MANAGER, WORKER), fence, timeout=15,
                                            before_retry_stop=lambda: self.fail('Mongo already stopped'))
            self.copy.verify_stopped(stopped)
            self.assertEqual(self.engine.stop_order, [MANAGER.id, WORKER.id, MONGO.id])
            self.assertNotIn('exec', [entry.args[0][0] for entry in observed.call_args_list])
        for field, invalid in (('StartedAt', FINISHED), ('ExitCode', 137), ('OOMKilled', True)):
            with self.subTest(field=field):
                state = self.engine.containers[MONGO.id]['State']
                old, state[field] = state[field], invalid
                try:
                    with self.assertRaises(backup.Refusal):
                        self.copy.resume_stop(SOURCE, (MANAGER, WORKER), fence, timeout=15,
                                              before_retry_stop=lambda: self.fail('Mongo already stopped'))
                finally:
                    state[field] = old

    def test_seal_ack_readback_preserves_stopped_worker_and_rejects_new_start(self):
        self.engine.containers[WORKER.id]['State'].update(Running=False, Status='exited', FinishedAt=FINISHED)
        stopped = self.stop()
        self.assertEqual(self.engine.stop_order, [MANAGER.id, MONGO.id])
        self.assertEqual(self.engine.signals, ['SIGTERM', 'SIGTERM'])
        receipt = backup.create_backup(self.copy, self.destination, stopped, timeout=15)
        seal = backup.reopen_backup(self.copy, self.destination, stopped, timeout=15)
        self.assertEqual(seal.receipt_sha256, receipt)
        self.assertEqual(seal.stopped.cutoff, stopped.cutoff)
        self.assertEqual([writer.was_running for writer in seal.stopped.writers], [True, False, True])
        self.assertEqual(self.process.call_count, 1)
        with self.assertRaisesRegex(backup.Refusal, 'does not match the operation shutdown'):
            backup.reopen_backup(self.copy, self.destination, replace(stopped, cutoff='2026-01-01T00:00:00+00:00'), timeout=15)
        self.engine.containers[MONGO.id]['State']['StartedAt'] = FINISHED
        with self.assertRaisesRegex(backup.Refusal, 'changed after shutdown'):
            backup.reopen_backup(self.copy, self.destination, stopped, timeout=15)

    def test_nonzero_or_unknown_mongo_stop_cannot_seal(self):
        call = self.engine.call
        for outcome in ('killed', 'unknown'):
            with self.subTest(outcome=outcome):
                original = copy.deepcopy(self.engine)

                def stop(args, **kwargs):
                    result = call(args, **kwargs)
                    if args[0] == 'stop' and args[-1] == MONGO.id:
                        if outcome == 'unknown':
                            raise backup.Refusal('unknown stop outcome')
                        self.engine.containers[MONGO.id]['State']['ExitCode'] = 137
                    return result

                with patch.object(self.engine, 'call', side_effect=stop):
                    with self.assertRaises(backup.Refusal):
                        self.backup()
                self.assertFalse(self.destination.exists())
                self.process.assert_not_called()
                self.engine = self.copy.engine = original
                call = self.engine.call

    def test_return_reserve_and_local_reads_share_the_deadline(self):
        reserve = self.engine.deadline
        self.copy.return_reserve = 90
        with self.assertRaisesRegex(backup.Refusal, 'return reserve'):
            self.stop()
        self.assertEqual(self.engine.deadline, reserve)
        self.assertEqual(self.engine.stop_order, [])
        path = self.path / 'archive'
        path.write_bytes(self.original_bytes)
        with path.open('rb') as raw:
            for verify in (backup.archive_digest, backup.verify_mongo_archive):
                with self.assertRaisesRegex(backup.Refusal, 'return reserve'):
                    verify(raw, time.monotonic() - 1)

    def test_mongo_kill_or_restart_can_never_seal_a_copy(self):
        self.engine.containers[MONGO.id]['State']['OOMKilled'] = True
        with self.assertRaisesRegex(backup.Refusal, 'clean Mongo shutdown'):
            self.stop()
        self.engine.containers[MONGO.id]['State'].update(OOMKilled=False, Running=True, Status='running')
        stopped = self.stop()
        self.engine.containers[MONGO.id]['State']['StartedAt'] = FINISHED
        with self.assertRaisesRegex(backup.Refusal, 'changed after shutdown'):
            backup.create_backup(self.copy, self.destination, stopped, timeout=15)
        self.assertFalse(self.destination.exists())
        self.process.assert_not_called()

    def test_failed_transfer_cannot_publish_and_explicit_retry_never_overwrites(self):
        stopped = self.stop()
        with patch.object(backup.subprocess, 'run', side_effect=OSError('disk full')):
            with self.assertRaisesRegex(backup.Refusal, 'transfer was interrupted or unavailable'):
                backup.create_backup(self.copy, self.destination, stopped, timeout=15)
        self.assertFalse((self.destination / backup.RECEIPT).exists())
        with self.assertRaisesRegex(backup.Refusal, 'incomplete'):
            self.restore('e' * 64)
        with self.assertRaises(FileExistsError):
            backup.create_backup(self.copy, self.destination, stopped, timeout=15)
        self.process.assert_not_called()

    def test_lost_worker_shutdown_ack_leaves_mongo_and_copy_alone(self):
        call = self.engine.call

        def lost_ack(args, **kwargs):
            result = call(args, **kwargs)
            if args[0] == 'stop' and args[-1] == WORKER.id:
                raise backup.Refusal('unknown command outcome')
            return result

        with patch.object(self.engine, 'call', side_effect=lost_ack):
            with self.assertRaisesRegex(backup.Refusal, 'unknown command outcome'):
                self.backup()
        self.assertEqual(self.engine.stop_order, [MANAGER.id, WORKER.id])
        self.assertTrue(self.engine.containers[MONGO.id]['State']['Running'])
        self.assertFalse(self.destination.exists())
        self.process.assert_not_called()

    def test_corrupt_backup_or_foreign_receipt_refuses_before_any_engine_read(self):
        receipt = self.backup()
        reads = self.engine.reads
        for name in (backup.ARCHIVE, backup.RECEIPT):
            with self.subTest(name=name):
                path = self.destination / name
                original = path.read_bytes()
                path.write_bytes(original[:-1])
                with self.assertRaisesRegex(backup.Refusal, 'does not match'):
                    self.restore(receipt)
                path.write_bytes(original)
        for field, value in [('installation_id', 'other-install'), ('operation_id', 'f' * 24),
                             ('source_manifest_sha256', 'f' * 64)]:
            with self.subTest(field=field):
                foreign = backup.MongoCopy(self.engine, replace(self.identity, **{field: value}),
                                           TRUSTED, return_reserve=5)
                with self.assertRaisesRegex(backup.Refusal, 'belongs to another'):
                    backup.restore_backup(foreign, self.destination, receipt, TARGET, timeout=15)
        self.assertEqual(self.engine.reads, reads)
        self.assertEqual(self.process.call_count, 1)

    def test_symlink_broad_mode_and_partial_copy_are_not_read(self):
        receipt = self.backup()
        path = self.destination / backup.ARCHIVE
        other = self.path / 'other'
        path.rename(other)
        path.symlink_to(other)
        with self.assertRaises(backup.Refusal):
            self.restore(receipt)
        path.unlink()
        other.rename(path)
        path.chmod(0o640)
        with self.assertRaisesRegex(backup.Refusal, 'private and regular'):
            self.restore(receipt)
        self.assertEqual(self.process.call_count, 1)

    def test_receipted_unsafe_archive_refuses_before_engine_observation(self):
        receipt = self.backup()
        stream = io.BytesIO()
        with tarfile.open(fileobj=stream, mode='w') as archive:
            root = tarfile.TarInfo('.')
            root.type = tarfile.DIRTYPE
            archive.addfile(root)
            archive.addfile(tarfile.TarInfo('./../not-mongo'))
        raw = stream.getvalue()
        (self.destination / backup.ARCHIVE).write_bytes(raw)
        path = self.destination / backup.RECEIPT
        body = json.loads(path.read_bytes())
        body['archive'] = dict(bytes=len(raw), sha256=hashlib.sha256(raw).hexdigest())
        updated = backup.encoded(body)
        path.write_bytes(updated)

        self.assertNotEqual(receipt, hashlib.sha256(updated).hexdigest())
        reads = self.engine.reads
        with self.assertRaisesRegex(backup.Refusal, 'unsupported file'):
            self.restore(hashlib.sha256(updated).hexdigest())
        self.assertEqual(self.engine.reads, reads)
        self.assertEqual(self.process.call_count, 1)

    def test_hard_linked_archive_is_not_accepted(self):
        receipt = self.backup()
        os.link(self.destination / backup.ARCHIVE, self.path / 'mutable-alias')
        with self.assertRaisesRegex(backup.Refusal, 'private and regular'):
            self.restore(receipt)
        self.assertEqual(self.process.call_count, 1)

    def test_restore_refuses_attachment_after_checking_helper_image(self):
        receipt = self.backup()
        inspect = self.engine.inspect

        def attach(kind, name):
            if kind == 'image':
                self.engine.attached[TARGET.name] = [FOREIGN.id]
            return inspect(kind, name)

        with patch.object(self.engine, 'inspect', side_effect=attach):
            with self.assertRaisesRegex(backup.Refusal, 'already attached'):
                self.restore(receipt)
        self.assertEqual(self.process.call_count, 1)

    def test_restore_waits_for_timed_out_named_writer_to_exit(self):
        receipt = self.backup()

        def timeout(args, **kwargs):
            self.helper(args[args.index('--name') + 1], status='running')
            raise subprocess.TimeoutExpired(args[0], 1)

        self.process.side_effect = timeout
        with self.assertRaisesRegex(backup.Refusal, 'interrupted'):
            self.restore(receipt)
        self.process.side_effect = self.transfer
        with self.assertRaisesRegex(backup.Refusal, 'still active'):
            self.restore(receipt)
        self.assertEqual(self.process.call_count, 2)
        self.assertIn(HELPER, self.engine.containers)

        # The old daemon-side worker finally exits, but its target is already
        # altered. A new transfer refuses it before writing even one file.
        self.engine.containers[HELPER]['State'].update(Running=False, Status='exited', FinishedAt=FINISHED)
        self.target_clean = False
        with self.assertRaisesRegex(backup.Refusal, 'volume is not empty'):
            self.restore(receipt)
        self.assertIsNone(self.restored_bytes)

    def test_restore_rejects_a_local_image_that_differs_from_the_trusted_release(self):
        receipt = self.backup()
        inspect = self.engine.inspect

        def changed(kind, value):
            result = inspect(kind, value)
            if kind == 'image':
                result['Id'] = 'sha256:' + 'f' * 64
            return result

        with patch.object(self.engine, 'inspect', side_effect=changed):
            with self.assertRaisesRegex(backup.Refusal, 'trusted Mongo image'):
                self.restore(receipt)
        self.assertEqual(self.process.call_count, 1)

    def test_restore_requires_different_unused_owned_and_empty_target(self):
        receipt = self.backup()
        with self.assertRaisesRegex(backup.Refusal, 'different Mongo volume'):
            self.restore(receipt, target=SOURCE)

        self.engine.volumes[TARGET.name]['Labels']['io.pandbox.install.state'] = '/var/lib/other'
        with self.assertRaisesRegex(backup.Refusal, 'ownership changed'):
            self.restore(receipt)
        self.engine.volumes[TARGET.name]['Labels'] = self.copy.labels.copy()

        self.engine.attached[TARGET.name] = [FOREIGN.id]
        with self.assertRaisesRegex(backup.Refusal, 'already attached'):
            self.restore(receipt)
        self.engine.attached[TARGET.name] = []
        self.assertEqual(self.process.call_count, 1)

        self.target_clean = False
        with self.assertRaisesRegex(backup.Refusal, 'volume is not empty'):
            self.restore(receipt)
        self.assertIsNone(self.restored_bytes)
        self.assertEqual(self.process.call_count, 2)

    @unittest.skipUnless(sys.platform == 'linux' and shutil.which('tar'),
                         'Linux tar and sync required for archive format fixture')
    def test_native_tar_format_matches_the_mongo_volume_contract(self):
        fixture = self.path / 'filesystem'
        fixture.mkdir()
        (fixture / 'WiredTiger').write_bytes(PAYLOAD)
        path = self.path / 'native.tar'
        with path.open('w+b') as raw:
            _REAL_SUBPROCESS(['tar', '--format=gnu', '-cf', '-', '-C', str(fixture), '.'],
                             stdout=raw, check=True)
            backup.verify_mongo_archive(raw, self.engine.deadline)
        restored = self.path / 'restored'
        restored.mkdir()

        def restore_with_host_tar(args, **kwargs):
            command = args[-1].replace('/volume', shlex.quote(str(restored)))
            result = _REAL_SUBPROCESS(['/bin/sh', '-ceu', command], stdin=kwargs['stdin'])
            self.helper(args[args.index('--name') + 1], code=result.returncode)
            return result

        self.original_bytes = path.read_bytes()
        receipt = self.backup()
        self.process.side_effect = restore_with_host_tar
        self.restore(receipt)
        restored_file = restored / 'WiredTiger'
        self.assertEqual(restored_file.read_bytes(), PAYLOAD)
        restored_file.unlink()
        existing = restored / '\n'
        existing.write_bytes(b'existing target contents')
        with self.assertRaisesRegex(backup.Refusal, 'volume is not empty'):
            self.restore(receipt)
        self.assertEqual(existing.read_bytes(), b'existing target contents')
        self.assertFalse(restored_file.exists())

    def test_paths_that_escape_and_links_refuse_before_backup_is_complete(self):
        for name, member_type in (('../foreign', tarfile.REGTYPE), ('/foreign', tarfile.REGTYPE),
                                  ('./link', tarfile.SYMTYPE), ('./link', tarfile.LNKTYPE)):
            with self.subTest(path=name, member_type=member_type):
                stream = io.BytesIO()
                with tarfile.open(fileobj=stream, mode='w') as archive:
                    root = tarfile.TarInfo('.')
                    root.type = tarfile.DIRTYPE
                    archive.addfile(root)
                    entry = tarfile.TarInfo(name)
                    entry.type = member_type
                    entry.linkname = '/foreign'
                    archive.addfile(entry)
                self.original_bytes = stream.getvalue()
                with self.assertRaisesRegex(backup.Refusal, 'unsupported file'):
                    self.backup()
                self.assertFalse((self.destination / backup.RECEIPT).exists())
                shutil.rmtree(self.destination)
                for container in (MANAGER, WORKER, MONGO):
                    self.engine.containers[container.id]['State'].update(Running=True, Status='running')


_REAL_SUBPROCESS = subprocess.run

if __name__ == '__main__':
    unittest.main()
