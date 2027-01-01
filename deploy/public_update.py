"""Explicit public maintenance under the canonical Engine and installation locks."""
from dataclasses import asdict
import base64
import hashlib
import importlib.util
import json
import os
import re
from pathlib import Path
import secrets
import shlex
import stat
import subprocess
import sys
import tarfile
import tempfile
import time

from public_install_state import current_receipt, manager_identity_directory, preserve_bundle, publish_manager_identity
from public_release import PUBLIC_IDENTITY_BIND, load_saved_release, protected_bytes, read_owned, stage_release
from public_update_backup import (BackupIdentity, ContainerIdentity, MongoCopy, TrustedMongo, VolumeIdentity,
                                  archive_digest, create_backup, open_private_file, parse_stop_record, reopen_backup,
                                  require_time, restore_backup, stopped_writer, stream_docker, verified_backup)
from update_diagnostics import Refusal, operation_id

spec = importlib.util.spec_from_file_location('canonical_update', Path(__file__).with_name('prepared-update.py'))
updater = importlib.util.module_from_spec(spec)
spec.loader.exec_module(updater)

TERMINAL = {'committed': 'desired', 'rolled_back': 'previous', 'restored': 'previous'}
PHASES = {'prepared', 'submitted', 'returning', 'restoring', *TERMINAL}
BACKUP_FILES = {'installation': 'installation.json', 'settings': 'settings.json',
                'applied': 'applied-release.json', 'public-config': 'public/config.json',
                'public-engine': 'public/engine.json'}
KEY_TARGET = '/run/secrets/pandbox_encryption_key'
AUTH_ABSENT = '''const d=db.getSiblingDB("pandbox");
print(JSON.stringify(!d.credentials.find({_id:{$in:["codex:connection","codex:default","claude:default"]}},
  {_id:1}).limit(1).maxTimeMS(2000).hasNext()));'''
CODEX_PRIVATE_DIRECTORY = '.codex-owner'
CODEX_HOME_LIMIT = 32 * 1024 * 1024
CODEX_HOME_PROBE = """
home=/owner-home/.codex-owner
if [ -L "$home" ]; then
    printf unusable
elif [ -d "$home" ] && [ -f "$home/auth.json" ] && [ ! -L "$home/auth.json" ] && [ -s "$home/auth.json" ]; then
    printf present
elif [ ! -e "$home" ]; then
    printf missing
else
    printf unusable
fi
"""
CODEX_HOME_RESTORE = """
home=/owner-home/.codex-owner
[ ! -e "$home" ]
[ ! -L "$home" ]
umask 077
stage=$(mktemp -d /owner-home/.pandbox-home-restore.XXXXXXXX)
trap 'rm -r -- "$stage"' EXIT
tar -xf - -C "$stage" --no-same-owner
[ -f "$stage/.codex-owner/auth.json" ]
[ -s "$stage/.codex-owner/auth.json" ]
mv -nT "$stage/.codex-owner" "$home"
[ ! -e "$stage/.codex-owner" ]
sync -f "$home"
"""
MONGO_TARGET = '/data/db'
QUIET = '''const d=db.getSiblingDB("pandbox");
const has=(c,q)=>d.getCollection(c).find(q,{_id:1}).limit(1).maxTimeMS(2000).hasNext();
print(JSON.stringify(!has("executions",{status:{$in:["queued","dispatching","running","retry_waiting","canceling"]}})
  && !has("terminals",{state:{$in:["starting","running","stopping"]}})));'''


def hash_bytes(data):
    return hashlib.sha256(data).hexdigest()


def record_release(state, selected, images, context):
    return dict(kind='public', version=selected.version, manifest_sha256=selected.manifest_sha256,
                source_sha=selected.source_sha, platform=selected.platform, context=context,
                assets_digest=selected.assets_digest, refs=selected.images, images=images,
                root=str(state / 'public/releases' / selected.manifest_sha256))


def runtime_release(state, record, trust, directory, *, saved_root=None):
    if set(record.get('images') or {}) != set(updater.COMPONENTS):
        raise Refusal('invalid saved public component identities')
    if any(not re.fullmatch(r'sha256:[0-9a-f]{64}', value) for value in record['images'].values()):
        raise Refusal('invalid saved public component image ID')
    selected = load_saved_release(state, record, trust, directory, saved_root=saved_root)
    return dict(record, root=str(directory)), selected


def published_images(engine, selected, installation):
    value = dict(selected.images, source_sha=selected.source_sha, platform=selected.platform)
    return updater.release_images(engine, value, installation=installation, prefer_local=True)


def pinned_images(engine, record, selected, installation):
    if published_images(engine, selected, installation) != record['images']:
        raise Refusal('resolved signed images differ from the saved release')


def safe_command(state, *args):
    command = ['python3', '-I', str(state/'public/install.py'), *args, '--state-dir', str(state)]
    if sys.platform != 'darwin':
        command = ['sudo', '--preserve-env=DOCKER_CONTEXT', *command]
    return shlex.join(command)


def pending_operation(receipt):
    pending = receipt.get('update')
    if pending is None:
        return None
    if (not isinstance(pending, dict) or pending.get('kind') != 'public' or pending.get('phase') not in PHASES
            or pending.get('installation_id') != receipt.get('installation_id')
            or type(pending.get('candidate_start_dispatched')) is not bool):
        raise Refusal('unrecognized public deployment operation')
    return pending


class Maintenance:
    def __init__(self, state, engine, installation, receipt, trust, scratch, *, stage=stage_release):
        self.state, self.engine, self.installation = state, engine, installation
        self.receipt, self.trust, self.scratch = receipt, trust, scratch
        self.intent = pending_operation(receipt)
        self.step = 'preflight'
        self.pool_transition = False
        self.stage = stage
        self.settings = updater.read_settings(state, installation)

    def save(self):
        updater.assert_cutover_authority(self.engine, self.installation)
        updater.atomic_json(self.state / 'deployment.json', self.receipt)

    def graph(self, record, *, saved_root=None):
        if record.get('context') != self.engine.context or record.get('platform') != self.installation['platform']:
            raise Refusal('saved public graph belongs to another Engine context or platform')
        staging = Path(tempfile.mkdtemp(dir=self.scratch))
        return runtime_release(self.state, record, self.trust, staging / 'release', saved_root=saved_root)

    def inventory(self):
        return updater.cutover_inventory(self.engine, self.installation, recovery=True)

    def observe_current(self, graph):
        inventory = self.inventory()
        inventory = updater.runtime_bind_snapshot(self.engine, self.installation, self.settings, inventory, graph)
        updater.verify_runtime_snapshot(self.installation, self.settings, inventory, graph, engine=self.engine)
        if any(inventory.get(service, {}).get('Image') != graph['images'][component]
               for service, component in updater.SERVICES_TO_COMPONENTS.items()):
            raise Refusal('the observed application graph differs from the confirmed release')
        self.owner(inventory['pandbox'])
        return inventory

    def owner(self, manager):
        status = json.loads(self.engine.call(['exec', manager['Id'], '/app/pandbox', 'auth', 'bootstrap-status', '--output', 'json']))
        if (status.get('setup_state'), status.get('installation_id'), status.get('username')) != (
                'active', self.installation['installation_id'], self.installation['username']):
            raise Refusal('the initialized installation owner could not be confirmed')

    def hide_identity(self):
        directory = manager_identity_directory(self.state / 'public')
        (directory / 'identity.json').unlink(missing_ok=True)

    def finish(self, phase):
        self.intent['phase'] = phase
        target = self.intent[TERMINAL[phase]]
        self.receipt.update(current=target, rollback=self.intent['previous'] if phase == 'committed' else None)
        self.save()
        self.repair_terminal()
        return phase

    def repair_terminal(self):
        expected = self.intent[TERMINAL[self.intent['phase']]]
        if self.receipt['current'] != expected:
            raise Refusal('the public terminal receipt differs from the confirmed release')
        updater.clear_deploy_hold(self.state, self.intent)
        publish_manager_identity(self.state, self.receipt)

    def mongo(self, graph, inventory):
        mongo = inventory['mongo']
        if mongo['Id'] != self.settings['baseline']['infrastructure'].get('mongo'):
            raise Refusal('the saved Mongo container binding changed')
        rendered = json.loads(updater.compose(self.engine, self.settings, graph, ['config', '--format', 'json']))
        image_ref = rendered['services']['mongo']['image']
        networks = mongo['NetworkSettings']['Networks']
        if len(networks) != 1:
            raise Refusal('the Mongo network is ambiguous')
        network_name, network = next(iter(networks.items()))
        expected_networks = {value['name'] for value in rendered['networks'].values()}
        if network_name not in expected_networks:
            raise Refusal('Mongo is outside the signed application network')
        volume_name = updater.writable_volume_name(mongo, MONGO_TARGET)
        if self.settings['baseline'].get('mongo_volume', volume_name) != volume_name:
            raise Refusal('the saved Mongo volume binding changed')
        volume = self.engine.inspect('volume', volume_name)
        authority = TrustedMongo(ContainerIdentity(mongo['Id'], mongo['Image']), image_ref, network['NetworkID'])
        return authority, VolumeIdentity(volume_name, volume['CreatedAt'])

    def copy_engine(self, graph, authority):
        identity = BackupIdentity(self.installation['installation_id'], self.installation['project_name'],
                                  self.installation['install_attempt_id'], str(self.state),
                                  self.installation['engine_id'], self.installation['platform'],
                                  graph['manifest_sha256'], operation_id(self.intent))
        return MongoCopy(self.engine, identity, authority, return_reserve=updater.ROLLBACK_SECONDS)

    def quiet(self, authority, authorized):
        network = self.engine.inspect('network', authority.network_id)
        if network.get('Id') != authority.network_id or not set(network.get('Containers') or {}) <= authorized:
            raise Refusal('another container is attached to the installation Mongo network')
        result = self.engine.call(['exec', authority.container.id, 'mongosh', '--quiet', '--norc', '--eval', QUIET], timeout=10)
        if json.loads(result) is not True:
            raise Refusal('finish active conversations, executions and terminals before public maintenance')

    def backup_directory(self):
        return self.state / 'backups' / operation_id(self.intent)

    def begin_backup(self, graph, inventory):
        authority, volume = self.mongo(graph, inventory)
        self.intent['mongo_graph'] = asdict(authority)
        self.intent['mongo_volume'] = asdict(volume)
        self.save()
        allowed = {item['Id'] for item in inventory.values()}
        self.quiet(authority, allowed)
        copy = self.copy_engine(graph, authority)
        writers = tuple(ContainerIdentity(inventory[svc]['Id'], inventory[svc]['Image']) for svc in updater.SERVICES)
        def stop_other_writers():
            self.quiet(authority, allowed)
            if self.pool_transition:
                updater.require_closed_rooms(self.engine, self.installation, authority.container.id)
            self.capture_auth(graph, authority, 'backup')

        stopped = copy.stop(volume, writers, timeout=160, before_mongo_stop=stop_other_writers)
        self.intent['source_stop'] = asdict(stopped)
        self.save()
        self.seal_backup(graph, copy, stopped)

    def seal_backup(self, graph, copy, stopped):
        root = self.backup_directory()
        private_directory(root.parent)
        private_directory(root)
        if (root / 'mongo').exists():
            mongo_seal = reopen_backup(copy, root / 'mongo', stopped, timeout=150).receipt_sha256
        else:
            mongo_seal = create_backup(copy, root / 'mongo', stopped, timeout=150)
        contents = {name: read_owned(self.state / path, 1024 * 1024) for name, path in BACKUP_FILES.items()}
        contents['deployment'] = read_owned(self.state / 'deployment.json', 1024 * 1024)
        contents['key'] = read_key(Path(self.settings['baseline']['key_mount']['Source']))
        old_archive = Path(self.intent['previous']['root'])
        for name, data in contents.items():
            keep_backup_file(root / name, data)
        signed = root / 'release'
        private_directory(signed)
        for source in old_archive.iterdir():
            keep_backup_file(signed / source.name, read_owned(source, 64 * 1024 * 1024))
        graph_check, _ = self.graph(self.intent['previous'], saved_root=signed)
        if graph_check['manifest_sha256'] != graph['manifest_sha256']:
            raise Refusal('the backup signed graph changed')
        home = self.copy_codex_home(root, copy)
        seal = dict(schema=1, operation_id=operation_id(self.intent), installation_id=self.installation['installation_id'],
                    cutoff=stopped.cutoff, mongo_seal=mongo_seal, codex_home=home,
                    files={name: dict(bytes=len(data),sha256=hash_bytes(data)) for name, data in contents.items()})
        keep_backup_file(root / 'receipt.json', (json.dumps(seal, sort_keys=True) + '\n').encode())
        self.intent['backup'] = dict(path=str(root / 'receipt.json'), sha256=hash_bytes(read_owned(root / 'receipt.json', 16384)))
        self.save()

    def backup(self, requested):
        root = self.backup_directory()
        bound = self.intent.get('backup')
        if not bound or requested != root / 'receipt.json' or bound.get('path') != str(requested):
            raise Refusal('select the recorded pre-update backup receipt for this operation')
        private_directory(root.parent, create=False)
        private_directory(root, create=False)
        raw = read_owned(requested, 16384)
        if hash_bytes(raw) != bound.get('sha256'):
            raise Refusal('the full backup receipt differs from the recorded seal')
        value = json.loads(raw)
        stopped = parse_stop_record(self.intent['source_stop'])
        if (value.get('schema'), value.get('operation_id'), value.get('installation_id'), value.get('cutoff')) != (
                1, operation_id(self.intent), self.installation['installation_id'], stopped.cutoff):
            raise Refusal('the backup belongs to another installation or operation')
        names = {*BACKUP_FILES, 'key', 'deployment'}
        if set(value['files']) != names:
            raise Refusal('the backup metadata inventory is incomplete')
        files = {name: read_owned(root / name, 1024 * 1024) for name in names}
        if any(dict(bytes=len(data),sha256=hash_bytes(data)) != value['files'][name] for name, data in files.items()):
            raise Refusal('a protected backup file failed its checksum')
        validate_key(files['key'])
        old, selected = self.graph(self.intent['previous'], saved_root=root / 'release')
        authority = trusted_mongo(self.intent['mongo_graph'])
        copy = self.copy_engine(old, authority)
        with copy.budget(150) as deadline, verified_backup(root/'mongo', copy.identity, value['mongo_seal'], deadline) as (seal, _):
            if seal.stopped != stopped:
                raise Refusal('the physical backup cutoff or shutdown proof changed')
            home = value.get('codex_home')
            if (self.intent.get('backup_auth', {}).get('codex') is None) != (home is None):
                raise Refusal('the Codex HOME backup inventory changed')
            if home is not None:
                with open_archive(root/'codex-home.tar') as archive:
                    if archive_digest(archive, deadline) != home:
                        raise Refusal('the Codex HOME backup failed its checksum')
        return value, files, old, selected, copy

    def verify_infrastructure(self, before, after):
        old, new = (json.loads(updater.compose(self.engine, self.settings, graph, ['config','--format','json']))
                    for graph in (before, after))
        for field in ('mongo','docker-proxy'):
            if old['services'].get(field) != new['services'].get(field) or not old['services'].get(field):
                raise Refusal('public update changes the protected infrastructure: ' + field)
        if (old['networks'] != new['networks'] or old['volumes'] != new['volumes']
                or 'public-gateway' in old['services'] or 'public-gateway' in new['services']):
            raise Refusal('public update changes the protected network or volume graph')
        for release, rendered in ((before, old), (after, new)):
            mounts = rendered['services']['pandbox']['volumes']
            identity = [item for item in mounts if item.get('target') == '/var/lib/pandbox/public-release']
            source = (Path(release['root']) / 'deploy/compose.yaml').read_text(encoding='utf-8')
            manager, _, _ = source.partition('\n  tool-worker:\n')
            # Compose versions can omit create_host_path from JSON. The
            # verified archive declares it explicitly on the Manager bind.
            if (len(identity) != 1 or identity[0].get('type') != 'bind' or identity[0].get('read_only') is not True
                    or identity[0].get('source') != str(self.state/'public/manager')
                    or identity[0].get('bind', {}).get('create_host_path', False) is not False
                    or manager.count(PUBLIC_IDENTITY_BIND) != 1):
                raise Refusal('the signed public Manager identity mount changed')

    def begin(self, desired, previous_inventory):
        previous = self.receipt['current']
        self.intent = dict(kind='public', schema=1, phase='prepared', installation_id=self.installation['installation_id'],
                           previous=previous, desired=desired, candidate_start_dispatched=False, started_at=time.time(),
                           candidate_generation=secrets.token_hex(16),
                           previous_slice=updater.systemd_pool.mounted(previous_inventory['pandbox']),
                           previous_containers={service: previous_inventory[service]['Id'] for service in updater.SERVICES},
                           previous_worker={'running': previous_inventory['tool-worker']['State']['Running']})
        self.receipt['update'] = self.intent
        self.save()
        updater.ensure_deploy_hold(self.state, self.intent)
        self.hide_identity()

    def update(self, version):
        if self.intent and self.intent['phase'] not in TERMINAL:
            if self.intent['phase'] == 'returning':
                raise Refusal('finish the earlier no-write return: ' + safe_command(self.state, 'rollback'))
            if self.intent['desired']['version'] != version or self.intent['phase'] == 'restoring':
                raise Refusal('finish the exact recorded public operation first')
            return self.resume_update()
        previous, selected = self.graph(self.receipt['current'])
        if self.intent:
            self.repair_terminal()
        inventory = self.observe_current(previous)
        if previous['version'] == version:
            return 'already_current'
        if tuple(map(int, version[1:].split('.'))) <= tuple(map(int, selected.version[1:].split('.'))):
            raise Refusal('use the recorded restore command to return to the previous version')
        directory = self.scratch / 'candidate'
        directory.mkdir(mode=0o700)
        self.step = 'candidate_bundle'
        candidate = self.stage(version, self.installation['platform'], self.trust, directory)
        self.step = 'candidate_images'
        images = published_images(self.engine, candidate, self.installation)
        desired = record_release(self.state, candidate, images, self.engine.context)
        self.step = 'candidate_infrastructure'
        preserve_bundle(Path(desired['root']), directory, candidate.archive_name)
        graph, _ = self.graph(desired)
        self.verify_infrastructure(previous, graph)
        self.restore_mongo_command(previous, self.installation['project_name'] + '-restore-preflight')
        probe_volume = updater.verify_compose(self.engine, self.installation, self.settings, graph, previous=previous)
        self.step = 'candidate_ipc'
        updater.probe_preflight(self.engine, self.installation, self.settings, graph, probe_volume)
        self.pool_transition = updater.pool_transition(self.engine, previous['images'], graph['images'], self.installation)
        if self.pool_transition:
            updater.require_closed_rooms(self.engine, self.installation, inventory['mongo']['Id'])
        # Decide on the slice, without changes, before the backup stops the
        # writers. The candidate start prepares it again after its own stop.
        with updater.bounded_deadline(self.engine, self.engine.deadline - updater.ROLLBACK_SECONDS):
            updater.check_candidate_slice(self.engine, self.installation, graph)
        prior_intent = self.intent
        try:
            self.begin(desired, inventory)
            self.step = 'pre_update_backup'
            self.begin_backup(previous, inventory)
            return self.start_candidate(graph, probe_volume)
        except Exception:
            if self.intent is not prior_intent and self.intent.get('candidate_start_dispatched') is False:
                failed_step = self.step
                self.return_without_write()
                self.step = failed_step
            raise

    def resume_update(self):
        graph, _ = self.graph(self.intent['desired'])
        if self.intent['candidate_start_dispatched']:
            inventory = self.inventory()
            if len(updater.pending_candidates(inventory, self.intent)) != len(updater.SERVICES):
                raise Refusal('candidate start outcome is unconfirmed; the old release requires restore')
            return self.confirm_candidate(graph)
        if 'source_stop' not in self.intent:
            raise Refusal('the pre-update shutdown was not confirmed; repeat the recorded rollback command')
        if 'backup' not in self.intent:
            previous, _ = self.graph(self.intent['previous'])
            copy = self.copy_engine(previous, trusted_mongo(self.intent['mongo_graph']))
            self.seal_backup(previous, copy, parse_stop_record(self.intent['source_stop']))
        previous, _ = self.graph(self.intent['previous'])
        probe = updater.verify_compose(self.engine, self.installation, self.settings, graph,
                                       recovery=True, previous=previous, inventory=self.inventory())
        return self.start_candidate(graph, probe)

    def prove_a_still_quiet(self):
        snapshot = parse_stop_record(self.intent['source_stop'])
        for prior in snapshot.writers:
            if prior.container == snapshot.mongo:
                continue
            item = self.engine.inspect('container', prior.container.id)
            try:
                checked = stopped_writer(prior.container, item, was_running=prior.was_running, clean_mongo=False)
            except Refusal:
                checked = None
            if item.get('Id') != prior.container.id or item.get('Image') != prior.container.image or checked != prior:
                raise Refusal('A may have served writes after the snapshot; close this attempt: ' +
                              safe_command(self.state, 'rollback'))

    def start_candidate(self, graph, probe_volume):
        self.step = 'candidate_first_start'
        with updater.bounded_deadline(self.engine, self.engine.deadline - updater.ROLLBACK_SECONDS):
            updater.require_cutover_time(self.engine.deadline, updater.MIN_CANDIDATE_SECONDS)
            self.prove_a_still_quiet()
            self.start_original_mongo()
            self.start_codex(self.intent.get('backup_auth'))
            self.intent['candidate_probe_volume'] = probe_volume

            def first_start():
                updater.require_cutover_time(self.engine.deadline, updater.MIN_READINESS_ATTEMPT_SECONDS)
                self.intent.update(candidate_start_dispatched=True, phase='submitted')
                self.save()

            updater.replace_services(self.engine, self.installation, self.settings,
                                     dict(graph, cutover_generation=self.intent['candidate_generation']),
                                     before_start=first_start)
        return self.confirm_candidate(graph)

    def confirm_candidate(self, graph):
        self.step = 'candidate_readiness'
        inventory = self.inventory()
        ids = updater.candidate_container_ids(inventory, graph, self.intent)
        previous_ids = self.intent.get('candidate_containers', {})
        if any(ids.get(service) != identifier for service, identifier in previous_ids.items()):
            raise Refusal('an exact public candidate container changed')
        self.intent['candidate_containers'] = ids
        self.save()
        updater.verify_candidate_running(self.engine, self.installation, self.settings,
                                                    dict(self.intent, desired=graph), self.intent['candidate_probe_volume'],
                                                    updater.ensure_deploy_hold(self.state, self.intent))
        self.owner(self.inventory()['pandbox'])
        return self.finish('committed')

    def start_original_mongo(self):
        inventory = self.inventory()
        item = inventory['mongo']
        if item['Id'] != self.settings['baseline']['infrastructure'].get('mongo'):
            raise Refusal('the original Mongo container is unavailable')
        if self.intent.get('mongo_graph') and item['Id'] != self.intent['mongo_graph']['container']['id']:
            raise Refusal('the original Mongo container changed')
        if not item['State']['Running']:
            self.engine.call(['start', item['Id']])
        wait_mongo(self.engine, item['Id'])

    def rollback(self):
        if self.intent and self.intent['phase'] == 'rolled_back':
            self.repair_terminal()
            return 'rolled_back'
        if not self.intent or self.intent.get('candidate_start_dispatched') is not False or self.intent['phase'] not in ('prepared','returning'):
            raise Refusal('ordinary rollback requires proof the candidate never started; use the pre-update backup for restore')
        return self.return_without_write()

    def return_without_write(self):
        self.step = 'no_write_return'
        if self.intent.get('candidate_start_dispatched') is not False or self.intent['phase'] not in ('prepared','returning'):
            raise Refusal('cannot prove that the newer public release never wrote')
        previous, selected = self.graph(self.intent['previous'])
        inventory = self.inventory()
        for service, component in updater.SERVICES_TO_COMPONENTS.items():
            item = inventory.get(service)
            if item is None or item['Image'] != previous['images'][component] or item['Id'] != self.intent['previous_containers'][service]:
                raise Refusal('the no-write return cannot prove the unchanged previous services')
        pinned_images(self.engine, self.intent['previous'], selected, self.installation)
        self.intent['phase'] = 'returning'
        self.save()
        self.start_original_mongo()
        self.start_codex(self.intent.get('backup_auth'))
        hold = updater.ensure_deploy_hold(self.state, self.intent)
        for service in updater.SERVICES:
            if service == 'tool-worker' and not self.intent['previous_worker']['running']:
                continue
            if not inventory[service]['State']['Running']:
                self.engine.call(['start', inventory[service]['Id']])
        self.verify_old(previous, hold)
        return self.finish('rolled_back')

    def verify_old(self, graph, hold):
        inventory = self.inventory()
        probe = updater.verify_compose(self.engine, self.installation, self.settings, graph, recovery=True,
                                       previous=graph, inventory=inventory, retained=True)
        intent = dict(self.intent, previous=graph)
        confirmed = updater.verify_running(self.engine, self.installation, self.settings, graph, phase='rollback',
                                           intent=intent, probe_volume=probe, hold_id=hold)
        self.owner(confirmed['pandbox'])

    def restore(self, requested, confirmation):
        if self.intent and self.intent['phase'] == 'restored':
            if requested != self.backup_directory()/'receipt.json':
                raise Refusal('select the original public backup receipt')
            self.repair_terminal()
            return 'restored'
        if not self.intent or not self.intent.get('candidate_start_dispatched') or self.intent['phase'] not in ('submitted','committed','restoring'):
            raise Refusal('no potentially written public update can be restored')
        self.step = 'restore_backup_verification'
        value, files, graph, selected, copy = self.backup(requested)
        cutoff = value['cutoff']
        if confirmation != cutoff:
            raise Refusal('restore loses records written after ' + cutoff + '. Confirm by repeating: ' +
                          safe_command(self.state, 'restore', '--backup', str(requested), '--confirm-loss-after', cutoff))
        pinned_images(self.engine, self.intent['previous'], selected, self.installation)
        hold = updater.ensure_deploy_hold(self.state, self.intent)
        self.hide_identity()
        self.step = 'restore_mongo'
        self.restore_mongo(copy, value, graph)
        self.step = 'restore_credentials'
        key_path = Path(self.settings['baseline']['key_mount']['Source'])
        if not self.intent.get('restore_auth_verified'):
            restore_key(key_path, files['key'], graph)
            restart = self.restore_credentials(graph, copy, value.get('codex_home'))
            self.intent['restore_auth_verified'] = True
            if restart:
                self.intent['restore_codex_restart'] = restart
            self.save()
        elif read_key(key_path) != files['key']:
            raise Refusal('the restored encryption key changed after maintenance')
        self.step = 'restored_first_start'
        if not self.intent.get('restore_a_dispatched'):
            restart = self.intent.get('restore_codex_restart')
            if restart:
                self.start_codex(self.intent.get('restore_auth'), expected=restart)

            def first_restore_start():
                self.intent['restore_a_dispatched'] = True
                self.save()

            replacement = dict(graph, keep_worker_stopped=not self.intent['previous_worker']['running'],
                               restore_slice=self.intent.get('previous_slice', False))
            updater.replace_services(self.engine, self.installation, self.settings, replacement,
                                     before_start=first_restore_start)
        self.step = 'restored_readiness'
        self.verify_old(graph, hold)
        return self.finish('restored')

    def prove_restore_writers(self, inventory):
        for service, component in updater.SERVICES_TO_COMPONENTS.items():
            observed = inventory.get(service)
            if observed is None:
                continue
            if (observed['Id'] == self.intent['previous_containers'].get(service)
                    and observed['Image'] == self.intent['previous']['images'][component]):
                continue
            known = updater.candidate_container_id(inventory, self.intent['desired'], self.intent, service)
            if self.intent.get('candidate_containers', {}).get(service, known) != known:
                raise Refusal('the restore cannot prove the exact candidate writer')

    def restore_mongo(self, copy, value, graph):
        if self.intent['phase'] != 'restoring':
            inventory = self.inventory()
            self.prove_restore_writers(inventory)
            current, _ = self.graph(self.receipt['current'])
            inventory = updater.runtime_bind_snapshot(self.engine, self.installation, self.settings, inventory, current)
            updater.validate_runtime(self.engine, self.installation, self.settings, recovery=True, inventory=inventory)
            if inventory['mongo']['Id'] != copy.trusted.container.id:
                raise Refusal('the live Mongo no longer matches the recorded installation')
            self.intent.update(phase='restoring', restore_pre_ids={name: item['Id'] for name,item in inventory.items()})
            self.save()
        if not self.intent.get('restore_stop'):
            self.stop_for_restore(copy)
        if not self.intent.get('restore_unpacked'):
            self.unpack_restore(copy, value)
        self.switch_mongo(graph, copy, VolumeIdentity(**self.intent['restore_target']))

    def unpack_restore(self, copy, value):
        copy.verify_stopped(parse_stop_record(self.intent['restore_stop']))
        if self.intent.get('restore_transfer_dispatched'):
            previous = VolumeIdentity(**self.intent['restore_target'])
            copy.prove_retired_target_unattached(previous)
            self.intent['restore_target_sequence'] = self.intent.get('restore_target_sequence', 0) + 1
            self.intent.pop('restore_target')
            self.intent.pop('restore_transfer_dispatched')
            self.save()
        if 'restore_target' not in self.intent:
            self.intent['restore_target'] = asdict(self.make_restore_volume())
            self.save()
        target = VolumeIdentity(**self.intent['restore_target'])
        self.intent['restore_transfer_dispatched'] = True
        self.save()
        restore_backup(copy, self.backup_directory()/'mongo', value['mongo_seal'], target, timeout=150)
        self.intent['restore_unpacked'] = True
        self.save()

    def stop_for_restore(self, copy):
        inventory = self.inventory()
        if ({name:item['Id'] for name,item in inventory.items()} != self.intent['restore_pre_ids']
                or inventory['mongo']['Id'] != copy.trusted.container.id):
            raise Refusal('the original restore graph changed')
        volume = VolumeIdentity(**self.intent['mongo_volume'])
        writers = tuple(ContainerIdentity(inventory[svc]['Id'], inventory[svc]['Image'])
                        for svc in updater.SERVICES if svc in inventory)
        current_record = self.receipt['current']
        graph, _ = self.graph(current_record)
        allowed = {item['Id'] for item in inventory.values()}

        def quiet():
            self.quiet(copy.trusted, allowed)

        def stop_other_writers():
            quiet()
            self.capture_auth(graph, copy.trusted, 'restore')

        def fence_stop(started, stopped):
            self.intent['restore_mongo_stop_fence'] = dict(mongo_started_at=started,
                                                          writers=[asdict(writer) for writer in stopped])
            self.save()

        fence = self.intent.get('restore_mongo_stop_fence')
        if fence is None:
            quiet()
            stop = copy.stop(volume, writers, timeout=160, before_mongo_stop=stop_other_writers, fence_mongo_stop=fence_stop)
        else:
            stop = copy.resume_stop(volume, writers, fence, timeout=160, before_retry_stop=quiet)
        self.intent['restore_stop'] = asdict(stop)
        self.save()

    def make_restore_volume(self):
        sequence = self.intent.get('restore_target_sequence', 0)
        if type(sequence) is not int or sequence < 0:
            raise Refusal('invalid recorded restore target sequence')
        name = self.installation['project_name'] + '-restore-' + operation_id(self.intent) + '-' + str(sequence)
        labels = updater.installation_labels(self.installation)
        labels['io.pandbox.install.restore'] = operation_id(self.intent)
        self.engine.call(['volume', 'create', *[arg for k,v in labels.items() for arg in ('--label',k+'='+v)], name])
        item = self.engine.inspect('volume', name)
        if item.get('Name') != name or any((item.get('Labels') or {}).get(key) != label for key,label in labels.items()):
            raise Refusal('the restore target volume is not owned by this operation')
        return VolumeIdentity(name, item['CreatedAt'])

    def inventory_for_switch(self):
        updater.assert_cutover_authority(self.engine, self.installation)
        return updater.observe(self.engine, self.installation, recovery=True, missing_mongo=True)

    def switch_mongo(self, graph, copy, target):
        copy.inspect_volume(target)
        inventory = self.inventory_for_switch()
        original = self.intent['restore_pre_ids']
        for name, identifier in original.items():
            if name not in (*updater.SERVICES, 'mongo') and inventory.get(name,{}).get('Id') != identifier:
                raise Refusal('unrelated installation infrastructure changed during restore')
        item = inventory.get('mongo')
        if item and item['Id'] == original['mongo']:
            copy.verify_stopped(parse_stop_record(self.intent['restore_stop']))
            self.engine.call(['rm', item['Id']])
            item = None
        if item is None:
            if self.intent.get('restore_mongo_after') or self.intent.get('restore_a_dispatched'):
                raise Refusal('the confirmed restored Mongo container is missing')
            if copy.volume_users(target):
                raise Refusal('the restored Mongo volume still has an unconfirmed writer')
            self.create_mongo(graph, target)
            item = self.inventory()['mongo']
        if (item['Image'] != copy.trusted.container.image
                or updater.writable_volume_name(item, MONGO_TARGET) != target.name
                or (self.intent.get('restore_mongo_after') or item['Id']) != item['Id']):
            raise Refusal('the new Mongo binding cannot be proved')
        wait_mongo(self.engine, item['Id'])
        self.intent['restore_mongo_after'] = item['Id']
        self.save()
        self.settings['baseline']['infrastructure']['mongo'] = item['Id']
        self.settings['baseline']['mongo_volume'] = target.name
        observed = self.inventory()
        normalized = updater.runtime_bind_snapshot(self.engine, self.installation, self.settings, observed,
                                                   graph, verify_socket=False)
        updater.validate_runtime(self.engine, self.installation, self.settings, recovery=True, inventory=normalized)
        updater.atomic_json(self.state/'settings.json', self.settings)

    def restore_mongo_command(self, graph, volume_name):
        overlay = self.scratch / 'restore-compose.yaml'
        # Replace the owned volume declaration. A merge would retain its
        # creation labels, which are forbidden on an external volume.
        overlay.write_text('volumes:\n  pandbox-mongo-data: !override\n    external: true\n'
                           '    name: ' + json.dumps(volume_name) + '\n', encoding='utf-8')
        command = ['compose','--env-file','/dev/null','--project-name',self.settings['project'],
                   '--file',str(Path(graph['root'])/'deploy/compose.yaml'),'--file',str(overlay),'--profile','managed-mongo']
        env = updater.compose_environment(self.settings, graph)
        rendered = json.loads(self.engine.call([*command,'config','--format','json'],env=env))
        mongo_mounts = [mount for mount in rendered['services']['mongo']['volumes'] if mount.get('target') == MONGO_TARGET]
        volume = rendered['volumes'].get('pandbox-mongo-data', {})
        if (len(mongo_mounts) != 1 or mongo_mounts[0].get('source') != 'pandbox-mongo-data'
                or volume.get('name') != volume_name or volume.get('external') is not True):
            raise Refusal('the prepared Mongo graph does not select only the exact restore target')
        return command, env

    def create_mongo(self, graph, target):
        command, env = self.restore_mongo_command(graph, target.name)
        self.engine.call([*command,'up','-d','--no-deps','--no-build','mongo'],env=env,timeout=90)
        item = self.inventory()['mongo']
        if updater.writable_volume_name(item, MONGO_TARGET) != target.name:
            raise Refusal('the restored Mongo container does not bind the exact target')
        wait_mongo(self.engine, item['Id'])
        return item['Id']

    def maintenance_auth(self, graph, network, *args, proof=None):
        key = self.settings['baseline']['key_mount']['Source']
        name = 'pandbox-auth-maintenance-' + operation_id(self.intent)
        command = ['run', '--rm', '--name', name, '--pull=never', '--network', network, '--read-only',
                   '--user', '0:0', '--security-opt', 'no-new-privileges', '--tmpfs', '/tmp',
                   '--entrypoint', '/app/pandbox',
                   '--mount', 'type=bind,src='+key+',dst='+KEY_TARGET+',readonly',
                   '--env', 'PANDBOX_ENCRYPTION_KEY_FILE='+KEY_TARGET,
                   '--env', 'PANDBOX_MONGO_URI=mongodb://mongo:27017/pandbox',
                   '--env', 'DOCKER_HOST=tcp://docker-proxy:2375',
                   '--env', 'PANDBOX_TOOL_PLATFORM='+self.installation['platform'],
                   '--env', 'PANDBOX_ENGINE_ID='+self.installation['engine_id']]
        for label, value in updater.installation_labels(self.installation).items():
            command.extend(['--label', label+'='+value])
        if proof is not None:
            command.extend(['--mount','type=bind,src='+str(proof)+',dst=/run/pandbox-restore-auth.json,readonly'])
        return self.engine.call([*command, graph['images']['manager'], 'auth', args[0],
                                 self.installation['installation_id'], *args[1:]], timeout=75)

    def auth_absent(self, mongo_id):
        absent = self.engine.call(['exec', mongo_id, 'mongosh', '--quiet', '--norc',
                                   '--eval', AUTH_ABSENT], timeout=10)
        if json.loads(absent) is not True:
            return False
        prefix = 'pandbox-' + self.installation['installation_id']
        volumes = self.engine.call(['volume','ls','-q']).splitlines()
        return not any(name == prefix+'-codex-auth' or name.startswith(prefix+'-claude-') for name in volumes)

    def capture_auth(self, graph, authority, mode):
        key = mode+'_auth'
        if key not in self.intent:
            if self.auth_absent(authority.container.id):
                evidence = {}
            else:
                evidence = json.loads(self.maintenance_auth(graph, authority.network_id, 'maintenance-observe', mode))
            self.intent[key] = evidence
            self.save()
        observation = self.intent[key]
        codex = observation.get('codex')
        if codex and any(writer and writer.get('ContainerID') for writer in (codex.get('writer'), codex.get('predecessor'))):
            self.maintenance_auth(graph, authority.network_id, 'maintenance-stop-codex', codex['generation'])

    def inspect_codex(self, proof):
        home, writer = proof['home'], proof['writer']
        name = home['volume']
        if (not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9_.-]*', name)
                or home['engine_id'] != self.installation['engine_id']
                or home['installation_id'] != self.installation['installation_id']
                or home['generation'] != proof['generation']):
            raise Refusal('the recorded Codex HOME does not belong to this installation')
        observed = self.engine.inspect('volume', name)
        if (observed['Name'] != name or observed['CreatedAt'] != home['created_at']
                or observed['Driver'] != 'local' or observed['Scope'] != 'local' or observed.get('Options')):
            raise Refusal('the private Codex HOME volume changed')
        item = self.engine.inspect('container', writer['ContainerID'])
        labels = item['Config']['Labels']
        if (item['Id'] != writer['ContainerID'] or item['Image'] != writer['ImageID']
                or labels.get('io.pandbox.installation-id') != self.installation['installation_id']
                or labels.get('io.pandbox.role') != 'login'
                or labels.get('io.pandbox.operation-id') != writer['OperationID']
                or labels.get('io.pandbox.spec-fingerprint') != writer['SpecFingerprint']
                or updater.writable_volume_name(item, '/home/sandbox') != name):
            raise Refusal('the exact Codex owner or its HOME mount changed')
        return item, VolumeIdentity(name, home['created_at'])

    def copy_codex_home(self, root, copy):
        codex = self.intent.get('backup_auth', {}).get('codex')
        if codex is None:
            return None
        writer, volume = self.inspect_codex(codex)
        if writer['State']['Running'] or writer['State']['Restarting'] or copy.volume_users(volume) != {writer['Id']}:
            raise Refusal('the private Codex HOME still has an unconfirmed writer')
        path = root/'codex-home.tar'
        with copy.budget(120) as deadline:
            if not path.exists():
                with tempfile.TemporaryDirectory(dir=root) as stage:
                    staged = Path(stage)/'home'
                    with staged.open('xb') as archive:
                        os.fchmod(archive.fileno(), 0o600)
                        command = ['run','--rm','--pull=never','--network=none','--read-only','--user=0:0',
                                   '--mount','type=volume,src='+volume.name+',dst=/home-copy,volume-nocopy,readonly',
                                   '--tmpfs','/data/db','--tmpfs','/data/configdb',
                                   '--entrypoint','/bin/tar',copy.verify_image(),'-C','/home-copy','-cf','-','.']
                        stream_docker(self.engine, command, archive, restore=False)
                        os.fsync(archive.fileno())
                    reread, after = self.inspect_codex(codex)
                    if after != volume or reread['State'] != writer['State'] or copy.volume_users(volume) != {writer['Id']}:
                        raise Refusal('the private Codex HOME changed during its copy')
                    os.link(staged, path)
                sync_directory(root)
            with open_archive(path) as archive:
                result = archive_digest(archive, deadline)
                if result['bytes'] == 0:
                    raise Refusal('the private Codex HOME copy is empty')
                return result

    def start_codex(self, evidence, *, expected=None):
        codex = (evidence or {}).get('codex')
        if not codex or codex.get('keep') is not True or codex['writer']['Running'] is not True:
            return
        if expected is not None and codex['writer']['ContainerID'] != expected:
            raise Refusal('the restored Codex writer does not match the exact live authority')
        item, _ = self.inspect_codex(codex)
        if not item['State']['Running']:
            self.engine.call(['start', item['Id']])
        if item['HostConfig']['RestartPolicy']['Name'] != 'unless-stopped':
            self.engine.call(['update', '--restart=unless-stopped', item['Id']])
        confirmed, _ = self.inspect_codex(codex)
        if (confirmed['State']['Running'] is not True or confirmed['State']['Restarting'] is not False
                or confirmed['HostConfig']['RestartPolicy']['Name'] != 'unless-stopped'):
            raise Refusal('the retained Codex owner restart policy could not be verified')

    def restore_codex_home(self, evidence, copy, home_seal):
        live = evidence['codex']
        saved = self.intent.get('backup_auth', {}).get('codex')
        if not saved or not home_seal or (live['generation'], live['home']) != (saved['generation'], saved['home']):
            return False

        def verify_fenced_home():
            copy.verify_engine()
            writer, volume = self.inspect_codex(live)
            if (writer['State']['Running'] or writer['State']['Restarting']
                    or copy.volume_users(volume) != {writer['Id']}):
                raise Refusal('the private Codex HOME restore has an unconfirmed writer')
            return volume

        volume = verify_fenced_home()
        command = ['run', '--rm', '--name', 'pandbox-codex-home-restore-' + operation_id(self.intent),
                   '--pull=never', '--network=none', '--read-only', '--user=1000:1000', '--cap-drop=ALL',
                   '--security-opt=no-new-privileges', '--tmpfs', '/data/db', '--tmpfs', '/data/configdb']
        for name, value in copy.labels.items():
            command.extend(['--label', name + '=' + value])
        target = 'type=volume,src=' + volume.name + ',dst=/owner-home,volume-nocopy'
        shell = ['--entrypoint', '/bin/sh', copy.verify_image(), '-ceu']
        probe = [*command, '--mount', target + ',readonly', *shell, CODEX_HOME_PROBE]
        with copy.budget(60) as deadline:
            status = self.engine.call(probe, timeout=10).strip()
            if status == 'present':
                return True
            if status == 'unusable':
                return False
            if status != 'missing':
                raise Refusal('the private Codex HOME contents could not be verified')
            with open_archive(self.backup_directory() / 'codex-home.tar') as source, tempfile.TemporaryFile(dir=self.scratch) as staged:
                if archive_digest(source, deadline) != home_seal:
                    raise Refusal('the private Codex HOME backup changed before restore')
                if not stage_codex_private_directory(source, staged, deadline):
                    return False
                verify_fenced_home()
                restore = [*command, '--interactive', '--mount', target, *shell, CODEX_HOME_RESTORE]
                stream_docker(self.engine, restore, staged, restore=True)
            verify_fenced_home()
            if self.engine.call(probe, timeout=10).strip() != 'present':
                raise Refusal('the restored private Codex HOME could not be verified')
            return True

    def restore_credentials(self, graph, copy, home_seal):
        mongo = self.inventory()['mongo']
        evidence = self.intent.get('restore_auth', {})
        if not evidence and self.auth_absent(mongo['Id']):
            return
        network = next(iter(mongo['NetworkSettings']['Networks'].values()))['NetworkID']

        def reconcile(observation):
            with tempfile.TemporaryDirectory(dir=self.scratch) as directory:
                path = Path(directory) / 'restore-auth.json'
                protected_bytes(path, json.dumps(observation).encode())
                return json.loads(self.maintenance_auth(graph, network, 'restore-reconcile', graph['images']['sandbox_base'],
                                                        '/run/pandbox-restore-auth.json', proof=path))

        result = reconcile(evidence)
        restart = result.get('codex_restart')
        if restart:
            if evidence.get('codex', {}).get('writer', {}).get('ContainerID') != restart:
                raise Refusal('the restored Codex writer does not match the exact live authority')
            if self.restore_codex_home(evidence, copy, home_seal):
                return restart
            declined = dict(evidence, codex=dict(evidence['codex'], keep=False))
            if reconcile(declined).get('codex_restart'):
                raise Refusal('the Codex owner disconnect could not be verified')
        return None


def stage_codex_private_directory(source, staged, deadline):
    """Copy safe regular files from only the exact private HOME subtree."""
    seen = set()
    total = 0
    auth_path = CODEX_PRIVATE_DIRECTORY + '/auth.json'
    try:
        with tarfile.open(fileobj=source, mode='r:') as backup, tarfile.open(fileobj=staged, mode='w:') as selected:
            for index, member in enumerate(backup):
                require_time(deadline)
                if index >= 100_000:
                    return False
                name = member.name.removeprefix('./')
                if name != CODEX_PRIVATE_DIRECTORY and not name.startswith(CODEX_PRIVATE_DIRECTORY + '/'):
                    continue
                if (any(piece in ('', '.', '..') for piece in name.split('/')) or name in seen
                        or not (member.isdir() or member.isreg()) or member.issparse()):
                    return False
                total += member.size
                if total > CODEX_HOME_LIMIT or member.size < 0:
                    return False
                if name == auth_path and (not member.isreg() or member.size == 0):
                    return False
                seen.add(name)
                safe = tarfile.TarInfo(name)
                safe.size = member.size
                safe.type = tarfile.DIRTYPE if member.isdir() else tarfile.REGTYPE
                safe.mode = 0o700 if member.isdir() else 0o600
                safe.uid = safe.gid = 1000
                selected.addfile(safe, backup.extractfile(member) if member.isreg() else None)
    except (tarfile.TarError, EOFError):
        return False
    staged.seek(0)
    return auth_path in seen and CODEX_PRIVATE_DIRECTORY in seen


def trusted_mongo(value):
    return TrustedMongo(ContainerIdentity(**value['container']), value['image_ref'], value['network_id'])


def wait_mongo(engine, identifier):
    deadline = min(engine.deadline, time.monotonic()+40)
    while time.monotonic() < deadline:
        item = engine.inspect('container', identifier)
        if item['Id'] != identifier:
            break
        if item['State']['Running'] and item['State'].get('Health', {}).get('Status') == 'healthy':
            return
        time.sleep(.25)
    raise Refusal('the selected Mongo did not become healthy')


def private_directory(path, *, create=True):
    if create:
        path.mkdir(mode=0o700, exist_ok=True)
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o077:
        raise Refusal('backup directory is not private')


def open_archive(path):
    return open_private_file(path, 'backup archive is not private and regular')


def sync_directory(path):
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def keep_backup_file(path, data):
    if path.exists():
        if read_owned(path, 64 * 1024 * 1024) != data:
            raise Refusal('a recorded backup file changed')
        return
    with tempfile.TemporaryDirectory(dir=path.parent) as directory:
        staging = Path(directory)/'content'
        with staging.open('xb') as stream:
            os.fchmod(stream.fileno(), 0o600)
            stream.write(data)
            stream.flush()
            os.fsync(stream.fileno())
        os.link(staging, path)
    sync_directory(path.parent)


def validate_key(data):
    if len(data) > 128 or len(base64.b64decode(data.strip(), validate=True)) != 32:
        raise Refusal('the backed-up encryption key is invalid')


def read_key(path, *, validate=True):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or (info.st_uid, info.st_gid, stat.S_IMODE(info.st_mode)) != (65532,65532,0o440):
        raise Refusal('the installed encryption key has unexpected ownership or mode')
    if sys.platform == 'darwin':
        data = subprocess.run(['sudo','-n','cat',str(path)], check=True, stdout=subprocess.PIPE, timeout=10).stdout
    else:
        data = path.read_bytes()
    if validate:
        validate_key(data)
    return data


def restore_key(path, data, graph):
    if read_key(path, validate=False) == data:
        return
    with tempfile.TemporaryDirectory(dir=path.parent) as directory:
        staging = Path(directory) / 'key'
        protected_bytes(staging, data, 0o440)
        adapter = str(Path(graph['root'])/'deploy/host-adapter.sh')
        command = 'set -e; INSTALL_HOST=$(uname -s); source "$1"; host_chown 65532:65532 "$2"; host_chmod_owned 0440 "$2"; host_allow_user_read "$2"'
        subprocess.run(['bash','-c',command,'restore-key',adapter,str(staging)], check=True, timeout=20)
        os.replace(staging, path)
        sync_directory(path.parent)
    if read_key(path) != data:
        raise Refusal('the restored encryption key did not verify')


def run(args, trust, scratch, bootstrap_manifest, *, stage=stage_release):
    state = args.state_dir
    try:
        engine = updater.stored_engine(state)
        with updater.operation_locks(state, engine):
            installation = updater.metadata(state, engine)
            receipt = current_receipt(state)
            if (not receipt or (receipt.get('current') or {}).get('kind') != 'public'
                    or receipt.get('installation_id') != installation['installation_id']
                    or receipt.get('engine') != installation['engine_id']
                    or receipt.get('current', {}).get('manifest_sha256') != bootstrap_manifest):
                raise Refusal('the public installation changed while taking its lock; repeat this command')
            operation = Maintenance(state, engine, installation, receipt, trust, scratch, stage=stage)
            if args.action == 'update':
                status = operation.update(args.version)
            elif args.action == 'rollback':
                status = operation.rollback()
            else:
                status = operation.restore(args.backup, args.confirm_loss_after)
            print(json.dumps(dict(status=status, version=receipt['current']['version'])))
            return 0
    except Exception as exc:
        step = operation.step if 'operation' in locals() else 'preflight'
        print('Pandbox public operation stage: ' + step, file=sys.stderr)
        print('Pandbox public operation error type: ' + type(exc).__name__, file=sys.stderr)
        safe_error = str(exc) if isinstance(exc, Refusal) else 'unexpected operation failure'
        print('Pandbox public operation refused: ' + safe_error, file=sys.stderr)
        parameters = [args.action]
        if args.action == 'update':
            parameters.extend(['--version', args.version])
        elif args.action == 'restore':
            parameters.extend(['--backup', str(args.backup)])
            if args.confirm_loss_after:
                parameters.extend(['--confirm-loss-after', args.confirm_loss_after])
        print('Repeat to check the recorded outcome: ' + safe_command(state,*parameters), file=sys.stderr)
        if 'operation' in locals() and operation.intent:
            intent = operation.intent
            if intent.get('phase') in ('prepared', 'returning') and intent.get('candidate_start_dispatched') is False:
                print('Recorded no-write return: ' + safe_command(state, 'rollback'), file=sys.stderr)
            elif intent.get('candidate_start_dispatched') and intent.get('backup'):
                print('Recorded backup restore: ' + safe_command(state, 'restore', '--backup', intent['backup']['path']), file=sys.stderr)
        return 1
