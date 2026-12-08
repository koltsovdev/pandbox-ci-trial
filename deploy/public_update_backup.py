"""Physical Mongo copies for an explicitly selected installation.

The caller owns the installation and deployment locks and excludes new
application writes before stopping the graph. This module never starts Mongo
or application services, chooses a release, or changes a deployment receipt.
"""
from contextlib import contextmanager
from dataclasses import asdict, dataclass
from datetime import datetime, timezone
import hashlib
import json
import math
import os
from pathlib import Path
import re
import stat
import subprocess
import tarfile
import time

from update_diagnostics import Refusal


ARCHIVE = 'mongo.tar'
RECEIPT = 'receipt.json'
ID = re.compile(r'[0-9a-f]{64}')
IMAGE_ID = re.compile(r'sha256:[0-9a-f]{64}')
VOLUME_NAME = re.compile(r'[a-zA-Z0-9][a-zA-Z0-9_.-]*')
STOP_SECONDS = 45
RECEIPT_LIMIT = 4096
NONEMPTY_TARGET_EXIT = 42
MONGO_REF = re.compile(r'(?:docker.io/library/)?mongo(?::[A-Za-z0-9_.-]+)?@(sha256:[0-9a-f]{64})')
MONGO_READY = ('const p=db.adminCommand({ping:1}); const o=db.adminCommand({getCmdLineOpts:1}); '
               'if(p.ok!==1 || o.ok!==1) quit(1); print(JSON.stringify(o.argv));')
RESTORE_ROLE = 'io.pandbox.install.mongo-restore'


@dataclass(frozen=True)
class BackupIdentity:
    installation_id: str
    project_name: str
    install_attempt_id: str
    state_dir: str
    engine_id: str
    platform: str
    source_manifest_sha256: str
    operation_id: str

    def validate(self):
        if (any(not isinstance(value, str) or not value or len(value) > 256 for value in asdict(self).values())
                or not VOLUME_NAME.fullmatch(self.project_name)
                or not re.fullmatch(r'[0-9a-f]{32}', self.install_attempt_id)
                or not re.fullmatch(r'/[A-Za-z0-9_./-]+', self.state_dir)
                or any(part in ('', '.', '..') for part in self.state_dir.split('/')[1:])
                or self.platform not in ('linux/amd64', 'linux/arm64')
                or not ID.fullmatch(self.source_manifest_sha256)
                or not re.fullmatch(r'[0-9a-f]{24}', self.operation_id)):
            raise Refusal('invalid physical backup identity')


@dataclass(frozen=True)
class VolumeIdentity:
    name: str
    created_at: str


@dataclass(frozen=True)
class ContainerIdentity:
    id: str
    image: str


@dataclass(frozen=True)
class TrustedMongo:
    """Resolved by the caller from the verified old Compose graph and its baseline."""
    container: ContainerIdentity
    image_ref: str
    network_id: str


@dataclass(frozen=True)
class StoppedWriter:
    container: ContainerIdentity
    started_at: str
    finished_at: str
    was_running: bool


@dataclass(frozen=True)
class StoppedMongo:
    volume: VolumeIdentity
    mongo: ContainerIdentity
    writers: tuple[StoppedWriter, ...]
    cutoff: str


@dataclass(frozen=True)
class BackupSeal:
    receipt_sha256: str
    stopped: StoppedMongo


class MongoCopy:
    """Stop and copy exact local Docker resources without using host volume paths."""

    def __init__(self, engine, identity, trusted, *, return_reserve):
        self.engine = engine
        self.identity = identity
        self.trusted = trusted
        self.return_reserve = return_reserve
        identity.validate()
        match = MONGO_REF.fullmatch(trusted.image_ref)
        if not match or not ID.fullmatch(trusted.network_id) or not IMAGE_ID.fullmatch(trusted.container.image):
            raise Refusal('a pinned Mongo image and network from the trusted graph are required')
        if not math.isfinite(return_reserve) or return_reserve < 0:
            raise Refusal('invalid physical backup return reserve')
        self.image_ref = 'mongo@' + match[1]
        self.labels = {
            'io.pandbox.install.managed': 'true',
            'io.pandbox.install.project': identity.project_name,
            'io.pandbox.install.attempt': identity.install_attempt_id,
            'io.pandbox.install.state': identity.state_dir,
        }

    @contextmanager
    def budget(self, timeout):
        if not math.isfinite(timeout) or timeout <= 0:
            raise Refusal('invalid physical backup work timeout')
        original = self.engine.deadline
        self.engine.deadline = min(original - self.return_reserve, time.monotonic() + timeout)
        try:
            require_time(self.engine.deadline)
            yield self.engine.deadline
            require_time(self.engine.deadline)
        finally:
            self.engine.deadline = original

    def verify_image(self):
        image = self.engine.inspect('image', self.image_ref)
        if (image.get('Id') != self.trusted.container.image
                or image.get('Os', '') + '/' + image.get('Architecture', '') != self.identity.platform):
            raise Refusal('trusted Mongo image identity or platform changed')
        return self.trusted.container.image

    def owns(self, labels):
        return bool(labels) and all(labels.get(name) == value for name, value in self.labels.items())

    def verify_engine(self):
        if self.engine.identity() != (self.identity.engine_id, self.identity.platform):
            raise Refusal('physical backup requires the original Docker Engine and platform')

    def inspect_volume(self, volume):
        if not VOLUME_NAME.fullmatch(volume.name) or not volume.created_at:
            raise Refusal('invalid physical backup volume identity')
        item = self.engine.inspect('volume', volume.name)
        if (item.get('Name') != volume.name or item.get('CreatedAt') != volume.created_at
                or item.get('Driver') != 'local' or item.get('Scope') != 'local' or item.get('Options')
                or not self.owns(item.get('Labels'))):
            raise Refusal('physical backup volume identity or ownership changed')

    def inspect_container(self, expected):
        if not ID.fullmatch(expected.id) or not IMAGE_ID.fullmatch(expected.image):
            raise Refusal('invalid physical backup container identity')
        item = self.engine.inspect('container', expected.id)
        if (item.get('Id') != expected.id or item.get('Image') != expected.image
                or not self.owns(item.get('Config', {}).get('Labels'))):
            raise Refusal('physical backup container identity or ownership changed')
        return item

    def volume_users(self, volume):
        result = self.engine.call(['ps', '--all', '--no-trunc', '--filter', 'volume=' + volume.name,
                                   '--format', '{{.ID}}'])
        ids = result.splitlines()
        if len(ids) > 128 or any(not ID.fullmatch(container) for container in ids) or len(set(ids)) != len(ids):
            raise Refusal('unconfirmed physical backup volume users')
        return set(ids)

    def verify_source(self, volume, mongo, writers):
        self.verify_engine()
        self.inspect_volume(volume)
        item = self.inspect_container(mongo)
        config, host = item.get('Config') or {}, item.get('HostConfig') or {}
        networks = (item.get('NetworkSettings') or {}).get('Networks') or {}
        attached_network = (len(networks) == 1 and
                            {network.get('NetworkID') for network in networks.values()} == {self.trusted.network_id})
        if (mongo != self.trusted.container or config.get('Entrypoint') != ['docker-entrypoint.sh']
                or config.get('Cmd') != ['mongod'] or item.get('Path') != 'docker-entrypoint.sh'
                or item.get('Args') != ['mongod'] or host.get('PortBindings')
                or (item['State'].get('Running') is True and not attached_network)
                or (networks and not attached_network)):
            raise Refusal('physical backup requires the exact standard Mongo graph')
        mounts = [mount for mount in item.get('Mounts', []) if mount.get('Destination') == '/data/db']
        if (len(mounts) != 1 or mounts[0].get('Type') != 'volume' or mounts[0].get('Name') != volume.name
                or mounts[0].get('RW') is not True):
            raise Refusal('Mongo does not use the selected physical backup volume')
        users = self.volume_users(volume)
        if mongo.id not in users or not users <= {writer.id for writer in writers}:
            raise Refusal('unconfirmed writers for the selected Mongo volume')
        return item

    def stop(self, volume, application_writers, *, timeout, before_mongo_stop=None, fence_mongo_stop=None):
        """Prove a running standard Mongo before stopping any service. Mongo stops last."""
        with self.budget(timeout):
            return self.stop_writers(volume, application_writers, before_mongo_stop, fence_mongo_stop)

    def stop_writers(self, volume, application_writers, before_mongo_stop, fence_mongo_stop):
        mongo = self.trusted.container
        containers = (*application_writers, mongo)
        if len({container.id for container in containers}) != len(containers):
            raise Refusal('duplicate physical backup writer')
        item = self.verify_source(volume, mongo, containers)
        self.verify_image()
        started = self.ready_mongo(item)
        for container in application_writers:
            self.inspect_container(container)
        stopped = tuple(self.stop_one(container, None) for container in application_writers)
        if before_mongo_stop is not None:
            before_mongo_stop()
        if fence_mongo_stop is not None:
            fence_mongo_stop(started, stopped)
        return self.complete_stop(volume, started, stopped)

    def resume_stop(self, volume, application_writers, fence, *, timeout, before_retry_stop):
        with self.budget(timeout):
            if set(fence) != {'mongo_started_at', 'writers'} or not nonzero_timestamp(fence['mongo_started_at']):
                raise Refusal('invalid recorded Mongo shutdown fence')
            stopped = tuple(parse_writer_record(writer) for writer in fence['writers'])
            if tuple(writer.container for writer in stopped) != application_writers:
                raise Refusal('the recorded Mongo shutdown writer set changed')
            return self.complete_stop(volume, fence['mongo_started_at'], stopped, before_retry_stop)

    def complete_stop(self, volume, started, stopped, before_retry_stop=None):
        mongo = self.trusted.container
        item = self.verify_source(volume, mongo, [*(writer.container for writer in stopped), mongo])
        self.verify_image()
        if item['State'].get('StartedAt') != started:
            raise Refusal('Mongo changed after its running readiness observation')
        for proof in stopped:
            if stopped_writer(proof.container, self.inspect_container(proof.container),
                              was_running=proof.was_running, clean_mongo=False) != proof:
                raise Refusal('physical backup writer changed after shutdown')
        if item['State'].get('Running') is True:
            if before_retry_stop is not None:
                before_retry_stop()
            mongo_stop = self.stop_one(mongo, started)
        else:
            if before_retry_stop is None:
                raise Refusal('Mongo stopped before maintenance dispatched its shutdown')
            mongo_stop = stopped_writer(mongo, item, was_running=True, clean_mongo=True)
        snapshot = StoppedMongo(volume, mongo, (*stopped, mongo_stop), datetime.now(timezone.utc).isoformat())
        self.verify_stopped(snapshot)
        return snapshot

    def ready_mongo(self, item):
        state = item['State']
        started = state.get('StartedAt')
        if (state.get('Running') is not True or state.get('Restarting') is not False
                or state.get('Status') != 'running' or (state.get('Health') or {}).get('Status') != 'healthy'
                or not started or started.startswith('0001-')):
            raise Refusal('physical backup requires a running, healthy Mongo before shutdown')
        argv = self.engine.call(['exec', item['Id'], 'mongosh', '--quiet', '--norc', '--host', '127.0.0.1',
                                 '--port', '27017', '--eval', MONGO_READY], timeout=5)
        try:
            standard = json.loads(argv) == ['mongod', '--bind_ip_all']
        except ValueError:
            standard = False
        if not standard:
            raise Refusal('running Mongo arguments do not match the standard graph')
        return started

    def stop_one(self, container, mongo_started):
        self.verify_engine()
        item = self.inspect_container(container)
        state = item['State']
        started, running = state.get('StartedAt'), state.get('Running')
        if mongo_started is not None and self.ready_mongo(item) != mongo_started:
            raise Refusal('Mongo changed after its running readiness observation')
        if running is True:
            self.engine.call(['stop', '--signal', 'SIGTERM', '--time', str(STOP_SECONDS), container.id],
                             timeout=STOP_SECONDS + 15)
            item = self.inspect_container(container)
        proof = stopped_writer(container, item, was_running=running, clean_mongo=mongo_started is not None)
        if proof.started_at != started:
            raise Refusal('physical backup writer restarted during shutdown')
        return proof

    def verify_stopped(self, snapshot):
        writers = [writer.container for writer in snapshot.writers]
        if snapshot.mongo not in writers or len({writer.id for writer in writers}) != len(writers):
            raise Refusal('incomplete physical backup shutdown proof')
        self.verify_source(snapshot.volume, snapshot.mongo, writers)
        for proof in snapshot.writers:
            item = self.inspect_container(proof.container)
            if stopped_writer(proof.container, item, was_running=proof.was_running,
                              clean_mongo=proof.container == snapshot.mongo) != proof:
                raise Refusal('physical backup writer changed after shutdown')

    def run_tar(self, volume, archive, *, restore):
        self.verify_engine()
        self.inspect_volume(volume)
        image = self.verify_image()
        mount = 'type=volume,src=' + volume.name + ',dst=/volume,volume-nocopy'
        command = ['run', '--pull=never', '--network=none', '--read-only', '--user=0:0',
                   '--security-opt=no-new-privileges',
                   '--tmpfs', '/data/db:nosuid,nodev,noexec',
                   '--tmpfs', '/data/configdb:nosuid,nodev,noexec']
        for key, value in self.labels.items():
            command.extend(['--label', key + '=' + value])
        if restore:
            name = self.restore_helper_name(volume)
            self.clear_restore_helper(volume, name, image)
            if self.volume_users(volume):
                raise Refusal('physical restore volume is already attached')
            command += ['--name', name, '--label', RESTORE_ROLE + '=' + self.identity.operation_id,
                        '--restart=no', '--interactive', '--mount', mount, '--entrypoint', '/bin/sh', image, '-ceu',
                        f'entry=$(find /volume -mindepth 1 -maxdepth 1 -printf x -quit); [ -z "$entry" ] || exit {NONEMPTY_TARGET_EXIT}; '
                        'tar --numeric-owner -xpf - -C /volume; sync -f /volume']
        else:
            command += ['--rm', '--mount', mount + ',readonly', '--entrypoint', '/bin/tar', image,
                        '--format=gnu', '-C', '/volume', '-cf', '-', '.']
        stream_docker(self.engine, command, archive, restore=restore)
        self.verify_engine()
        self.inspect_volume(volume)
        if restore:
            self.clear_restore_helper(volume, name, image, completed=True)
            if self.volume_users(volume):
                raise Refusal('physical restore volume users changed')

    def prove_retired_target_unattached(self, volume):
        """Observe the prior unpack fence before selecting another target."""
        self.verify_engine()
        self.inspect_volume(volume)
        image = self.verify_image()
        self.clear_restore_helper(volume, self.restore_helper_name(volume), image)
        if self.volume_users(volume):
            raise Refusal('the prior restore target still has an unconfirmed writer')

    def restore_helper_name(self, volume):
        identity = encoded([self.identity.installation_id, self.identity.operation_id, asdict(volume)])
        return 'pandbox-mongo-restore-' + hashlib.sha256(identity).hexdigest()[:32]

    def clear_restore_helper(self, volume, name, image, *, completed=False):
        # A timed-out docker CLI is not evidence that the Engine stopped the
        # named writer. Leave unknown and non-terminal helpers intact.
        result = self.engine.call(['ps', '--all', '--no-trunc', '--filter', 'name=^/' + name + '$',
                                   '--format', '{{.ID}}'])
        if not result and not completed:
            return
        ids = result.splitlines()
        if len(ids) != 1 or not ID.fullmatch(ids[0]):
            raise Refusal('physical restore helper identity is unconfirmed')
        helper = self.inspect_container(ContainerIdentity(ids[0], image))
        mounts = [m for m in helper.get('Mounts', []) if m.get('Destination') == '/volume']
        config, host, state = helper['Config'], helper.get('HostConfig') or {}, helper['State']
        if (helper.get('Name') != '/' + name or config['Labels'].get(RESTORE_ROLE) != self.identity.operation_id
                or host.get('NetworkMode') != 'none' or (host.get('RestartPolicy') or {}).get('Name') != 'no'
                or len(mounts) != 1 or mounts[0].get('Name') != volume.name
                or mounts[0].get('Type') != 'volume' or mounts[0].get('RW') is not True):
            raise Refusal('physical restore helper does not match the recorded target')
        if (state.get('Status') != 'exited' or state.get('Running') is not False
                or state.get('Restarting') is not False or not nonzero_timestamp(state.get('FinishedAt'))):
            raise Refusal('physical restore helper is still active or its outcome is unknown')
        if completed and (state.get('ExitCode') != 0 or state.get('OOMKilled') is not False or state.get('Error') != ''):
            raise Refusal('physical restore helper did not complete successfully')
        if self.volume_users(volume) != {helper['Id']}:
            raise Refusal('physical restore volume users changed')
        self.engine.call(['rm', helper['Id']])


def nonzero_timestamp(value):
    return isinstance(value, str) and bool(value) and not value.startswith('0001-')


def stopped_writer(container, item, *, was_running, clean_mongo):
    state = item['State']
    started, finished = state.get('StartedAt'), state.get('FinishedAt')
    if (state.get('Running') is not False or state.get('Restarting') is not False
            or state.get('Status') not in ('created', 'exited') or not started or not finished
            or type(was_running) is not bool):
        raise Refusal('physical backup writer did not stop')
    if clean_mongo and (not was_running or state.get('Status') != 'exited' or state.get('ExitCode') != 0
                        or state.get('OOMKilled') is not False or state.get('Error') != ''
                        or not nonzero_timestamp(started) or not nonzero_timestamp(finished)):
        raise Refusal('clean Mongo shutdown could not be confirmed')
    return StoppedWriter(container, started, finished, was_running)


def stream_docker(engine, command, archive, *, restore):
    """Keep binary data and Docker error text out of the operation log."""
    remaining = engine.deadline - time.monotonic()
    if remaining <= 0:
        raise Refusal('physical backup transfer deadline exceeded')
    try:
        result = subprocess.run(['docker', '--context', engine.context, *command], timeout=remaining,
                                stdin=archive if restore else subprocess.DEVNULL,
                                stdout=subprocess.DEVNULL if restore else archive, stderr=subprocess.DEVNULL,
                                pass_fds=tuple(getattr(engine, 'lock_fds', ())), check=False)
    except (OSError, subprocess.TimeoutExpired) as error:
        raise Refusal('physical backup transfer was interrupted or unavailable') from error
    if restore and result.returncode == NONEMPTY_TARGET_EXIT:
        raise Refusal('physical restore volume is not empty')
    if result.returncode:
        raise Refusal('physical backup transfer failed')


def encoded(value):
    return (json.dumps(value, sort_keys=True, separators=(',', ':')) + '\n').encode('ascii')


def require_time(deadline):
    if time.monotonic() >= deadline:
        raise Refusal('physical backup work exceeded its deadline before the return reserve')


def archive_digest(stream, deadline):
    stream.seek(0)
    size = os.fstat(stream.fileno()).st_size
    digest = hashlib.sha256()
    while True:
        require_time(deadline)
        chunk = stream.read(1024 * 1024)
        if not chunk:
            break
        digest.update(chunk)
    stream.seek(0)
    return dict(bytes=size, sha256=digest.hexdigest())


def verify_mongo_archive(stream, deadline):
    # The fixed producer uses GNU tar. Parse each 512-byte header without
    # letting archive-supplied extension lengths drive unbounded reads.
    stream.seek(0)
    size = os.fstat(stream.fileno()).st_size
    seen, wiredtiger, long_name = set(), False, None
    while True:
        require_time(deadline)
        header = stream.read(512)
        if len(header) != 512:
            raise Refusal('truncated physical Mongo archive')
        if not any(header):
            if long_name is not None or stream.read(512) != bytes(512):
                raise Refusal('invalid physical Mongo archive trailer')
            break
        try:
            member = tarfile.TarInfo.frombuf(header, 'utf-8', 'surrogateescape')
        except tarfile.HeaderError as error:
            raise Refusal('invalid physical Mongo archive header') from error
        next_header = stream.tell() + (member.size + 511) // 512 * 512
        if member.size < 0 or next_header > size:
            raise Refusal('invalid physical Mongo archive member size')
        if member.type == tarfile.GNUTYPE_LONGNAME and long_name is None:
            if not 1 <= member.size <= 4096:
                raise Refusal('invalid physical Mongo archive long name')
            raw = stream.read(member.size)
            if not raw.endswith(b'\0') or b'\0' in raw[:-1]:
                raise Refusal('invalid physical Mongo archive long name')
            long_name = raw[:-1].decode('utf-8', 'surrogateescape')
        else:
            name = (long_name or member.name).removeprefix('./').rstrip('/')
            long_name = None
            if (name in seen or (name != '.' and any(part in ('', '.', '..') for part in name.split('/')))
                    or (name == '.' and not member.isdir()) or (member.isdir() and member.size)
                    or member.type not in (tarfile.DIRTYPE, tarfile.REGTYPE, tarfile.AREGTYPE)
                    or member.mode & 0o7000):
                raise Refusal('unsupported file in physical Mongo backup')
            seen.add(name)
            if name == 'WiredTiger' and member.isfile() and member.size > 0:
                wiredtiger = True
        stream.seek(next_header)
    if '.' not in seen or not wiredtiger:
        raise Refusal('physical Mongo archive has no WiredTiger database')
    while True:
        require_time(deadline)
        padding = stream.read(1024 * 1024)
        if not padding:
            break
        if padding != bytes(len(padding)):
            raise Refusal('unexpected data after physical Mongo archive trailer')
    stream.seek(0)


@contextmanager
def private_directory(path, *, parent=None):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW, dir_fd=parent)
    try:
        info = os.fstat(fd)
        if info.st_uid != os.geteuid() or info.st_mode & 0o077:
            raise Refusal('physical backup directory must be private')
        yield fd
    finally:
        os.close(fd)


def open_private_file(path, refusal, *, dir_fd=None):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=dir_fd)
    try:
        info = os.fstat(fd)
        if (not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid()
                or info.st_mode & 0o077 or info.st_nlink != 1):
            raise Refusal(refusal)
        # Docker consumes the file descriptor, including its kernel offset.
        return os.fdopen(fd, 'rb', buffering=0)
    except BaseException:
        os.close(fd)
        raise


def private_read(directory, name):
    return open_private_file(name, 'physical backup file must be private and regular', dir_fd=directory)


def private_create(directory, name):
    fd = os.open(name, os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600, dir_fd=directory)
    return os.fdopen(fd, 'w+b')


def create_backup(copy, destination, stopped, *, timeout):
    """Seal the copy after the caller records the stop proof in its intent."""
    with copy.budget(timeout) as deadline:
        return seal_backup(copy, Path(destination), stopped, deadline)


def seal_backup(copy, destination, stopped, deadline):
    copy.verify_stopped(stopped)
    with private_directory(destination.parent) as parent:
        os.mkdir(destination.name, 0o700, dir_fd=parent)
        os.fsync(parent)
        with private_directory(destination.name, parent=parent) as directory:
            with private_create(directory, ARCHIVE) as archive:
                copy.run_tar(stopped.volume, archive, restore=False)
                require_time(deadline)
                os.fsync(archive.fileno())
                verify_mongo_archive(archive, deadline)
                proof = archive_digest(archive, deadline)
            copy.verify_stopped(stopped)
            receipt = encoded(dict(schema=2, identity=asdict(copy.identity), stopped=asdict(stopped), archive=proof))
            pending = '.' + RECEIPT
            with private_create(directory, pending) as stream:
                stream.write(receipt)
                stream.flush()
                os.fsync(stream.fileno())
            require_time(deadline)
            os.rename(pending, RECEIPT, src_dir_fd=directory, dst_dir_fd=directory)
            os.fsync(directory)
    return hashlib.sha256(receipt).hexdigest()


def parse_writer_record(writer):
    return StoppedWriter(ContainerIdentity(**writer['container']), writer['started_at'],
                         writer['finished_at'], writer['was_running'])


def parse_stop_record(raw):
    writers = tuple(parse_writer_record(writer) for writer in raw['writers'])
    snapshot = StoppedMongo(VolumeIdentity(**raw['volume']), ContainerIdentity(**raw['mongo']), writers, raw['cutoff'])
    timestamp = datetime.fromisoformat(snapshot.cutoff)
    if (timestamp.utcoffset() != timezone.utc.utcoffset(None) or not VOLUME_NAME.fullmatch(snapshot.volume.name)
            or not isinstance(snapshot.volume.created_at, str) or not snapshot.volume.created_at
            or not writers or not writers[-1].was_running or writers[-1].container != snapshot.mongo
            or any(type(writer.was_running) is not bool or not isinstance(writer.started_at, str)
                   or not isinstance(writer.finished_at, str) for writer in writers)
            or len({writer.container.id for writer in writers}) != len(writers)
            or encoded(asdict(snapshot)) != encoded(raw)):
        raise ValueError('invalid physical backup shutdown record')
    return snapshot


@contextmanager
def verified_backup(source, identity, receipt_sha256, deadline):
    """Verify the seal and archive before yielding parsed proof and an open stream."""
    try:
        with private_directory(source) as directory, private_read(directory, RECEIPT) as stream:
            raw = stream.read(RECEIPT_LIMIT + 1)
            digest = hashlib.sha256(raw).hexdigest()
            if len(raw) > RECEIPT_LIMIT or (receipt_sha256 is not None and digest != receipt_sha256):
                raise Refusal('physical backup receipt does not match the selected copy')
            receipt = json.loads(raw)
            if (receipt.keys() != {'schema', 'identity', 'stopped', 'archive'}
                    or encoded(receipt) != raw or type(receipt['schema']) is not int or receipt['schema'] != 2
                    or receipt['identity'] != asdict(identity)):
                raise Refusal('physical backup receipt belongs to another installation or attempt')
            seal = BackupSeal(digest, parse_stop_record(receipt['stopped']))
            archive = private_read(directory, ARCHIVE)
    except (OSError, TypeError, ValueError, AttributeError, KeyError) as error:
        raise Refusal('physical backup is incomplete or unreadable') from error
    with archive:
        if archive_digest(archive, deadline) != receipt['archive']:
            raise Refusal('physical backup archive does not match the receipt')
        verify_mongo_archive(archive, deadline)
        yield seal, archive


def reopen_backup(copy, expected_path, stopped, *, timeout):
    """Recover a seal ACK at the caller's one recorded attempt path."""
    with copy.budget(timeout) as deadline, verified_backup(expected_path, copy.identity, None, deadline) as (seal, _):
        if seal.stopped != stopped:
            raise Refusal('physical backup seal does not match the operation shutdown')
        copy.verify_stopped(stopped)
        return seal


def restore_backup(copy, source, receipt_sha256, target, *, timeout):
    """Restore to an existing, unused and empty owned volume, never the old volume."""
    if not isinstance(receipt_sha256, str) or not ID.fullmatch(receipt_sha256):
        raise Refusal('physical restore requires the bound backup receipt')
    with copy.budget(timeout) as deadline, verified_backup(source, copy.identity, receipt_sha256, deadline) as (seal, archive):
        if target.name == seal.stopped.volume.name:
            raise Refusal('physical restore requires a different Mongo volume')
        if seal.stopped.mongo.image != copy.trusted.container.image:
            raise Refusal('physical restore helper does not match the verified saved Mongo image')
        copy.run_tar(target, archive, restore=True)
