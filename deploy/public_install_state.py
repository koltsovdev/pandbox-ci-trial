"""Keep the first authenticated public release in the locked installation state."""

import fcntl
import json
import os
from pathlib import Path
import re
import shutil
import stat
import sys
import tempfile

from public_release import IMAGE_REPOSITORIES, MANIFEST_NAME, SIGNATURES_NAME, protected_bytes
from release import atomic_bytes, atomic_json, sync_directory


CONFIG_FIELDS = {'project_name', 'state_dir', 'public_url', 'bind_address', 'port', 'bootstrap_owner'}


def require_install_lock(state, fd):
    supplied = os.fstat(fd)
    expected = (state / 'install.lock').lstat()
    if (not stat.S_ISREG(expected.st_mode) or expected.st_uid != os.geteuid()
            or (supplied.st_dev, supplied.st_ino) != (expected.st_dev, expected.st_ino)):
        raise ValueError('foreign installation lock descriptor')
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
    except BlockingIOError as exc:
        raise ValueError('another installation operation owns the state lock') from exc


def private_directory(path):
    path.mkdir(mode=0o700, exist_ok=True)
    require_private_directory(path)


def require_private_directory(path):
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o077:
        raise ValueError('public installation directory must be private and owned')


def read_private(path):
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o077:
        raise ValueError('public installation state file must be private and owned')
    return path.read_bytes()


def keep_exact(path, data, mode=0o600):
    try:
        current = read_private(path)
    except FileNotFoundError:
        current = None
    if current is not None:
        if current != data:
            raise ValueError('existing public installation data differs from the verified release')
        return
    atomic_bytes(path, data, mode)


def current_receipt(state):
    path = state / 'deployment.json'
    try:
        receipt = json.loads(read_private(path))
    except FileNotFoundError:
        return None
    if not isinstance(receipt, dict) or receipt.get('schema') != 1:
        raise ValueError('invalid installation deployment receipt')
    return receipt


def release_root(state, selected):
    if not re.fullmatch(r'[a-f0-9]{64}', selected.manifest_sha256):
        raise ValueError('invalid public release identity')
    return state / 'public/releases' / selected.manifest_sha256


def require_manager_directory(public):
    path = public / 'manager'
    info = path.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid() or info.st_mode & 0o022:
        raise ValueError('public Manager identity directory must be owned and read-only to other users')
    return path


def manager_identity_directory(public):
    (public / 'manager').mkdir(mode=0o755, exist_ok=True)
    path = require_manager_directory(public)
    path.chmod(0o755)
    return path


def publish_manager_identity(state, receipt):
    current = receipt['current']
    identity = {field: current[field] for field in ('kind', 'version', 'manifest_sha256', 'platform')}
    identity.update(schema=1, installation_id=receipt['installation_id'], state_dir=str(state))
    atomic_json(manager_identity_directory(state / 'public') / 'identity.json', identity, mode=0o644)


def assert_same_public_release(receipt, selected):
    if receipt is None:
        return
    pending = receipt.get('update')
    if pending is not None and (not isinstance(pending, dict) or pending.get('kind') != 'public'
                                or pending.get('phase') not in ('committed', 'rolled_back', 'restored')):
        raise ValueError('finish the recorded public update or restore before repeating installation')
    current = receipt.get('current')
    if (not isinstance(current, dict) or current.get('kind') != 'public' or current.get('version') != selected.version
            or current.get('manifest_sha256') != selected.manifest_sha256):
        raise ValueError('use the public updater to change an existing installation')


def verify_preserved_bundle(destination, scratch, archive):
    require_private_directory(destination)
    names = (MANIFEST_NAME, SIGNATURES_NAME, archive)
    if {path.name for path in destination.iterdir()} != set(names):
        raise ValueError('existing public release files are incomplete or unexpected')
    for name in names:
        if read_private(destination / name) != read_private(scratch / name):
            raise ValueError('existing public release bytes differ from the verified bundle')


def preserve_bundle(destination, scratch, archive):
    private_directory(destination)
    for name in (MANIFEST_NAME, SIGNATURES_NAME, archive):
        keep_exact(destination / name, read_private(scratch / name))
    sync_directory(destination.parent)


PREPARATION_MARKER = '.pandbox-public-prepare'


def preparation_marker(state):
    return (str(state) + '\n').encode()


def fresh_preparations(state, entries):
    """Recognize only private scratch roots of an apply interrupted before commit."""
    abandoned = []
    for name in entries - {'install.lock'}:
        if not re.fullmatch(r'\.public-install-[a-z0-9_]{8}', name):
            return None
        root = state / name
        require_private_directory(root)
        contents = {path.name for path in root.iterdir()}
        if contents - {'public', PREPARATION_MARKER}:
            return None
        if PREPARATION_MARKER in contents:
            marker = read_private(root / PREPARATION_MARKER)
        else:
            marker = None
        if 'public' in contents:
            require_private_directory(root / 'public')
            if marker != preparation_marker(state):
                return None
        abandoned.append(root)
    return abandoned


# deploy/install.sh creates this layout before the first installation intent.
# v0.1.3 recorded mktemp failures via the EXIT trap. Explicit ACL failures
# have their own code. Never treat a rejected symlink as a retry signal.
DESKTOP_PREPARATION = {'install.lock', 'public', 'install-status.json', 'diagnostics', 'worker', 'secrets'}
EMPTY_WORKER_DIRS = {'buildx', 'cache', 'tmp', 'docker-config'}
DESKTOP_RETRY_REASONS = ('state_operation_failed', 'diagnostics_access_denied')


def failed_desktop_preparation(state, entries, engine):
    if sys.platform != 'darwin' or entries != DESKTOP_PREPARATION:
        return False
    status = json.loads(read_private(state / 'install-status.json'))
    return (isinstance(status, dict) and status.get('status') == 'failed' and status.get('stage') == 'state'
            and status.get('reason_code') in DESKTOP_RETRY_REASONS and status.get('engine_id') == engine['engine_id']
            and empty_desktop_preparation(state))


def empty_desktop_preparation(state):
    # The container owns diagnostics. The Desktop user cannot enumerate it.
    if not stat.S_ISDIR((state / 'diagnostics').lstat().st_mode):
        return False
    worker = state / 'worker'
    require_private_directory(worker)
    if {path.name for path in worker.iterdir()} != EMPTY_WORKER_DIRS:
        return False
    for directory in (state / 'secrets', *worker.iterdir()):
        require_private_directory(directory)
        if any(directory.iterdir()):
            return False
    return not any(require_manager_directory(state / 'public').iterdir())


def validate_public_state(state, scratch, selected):
    data = read_private(scratch / 'config.json')
    config = json.loads(data)
    if not isinstance(config, dict) or config.keys() != CONFIG_FIELDS or config['state_dir'] != str(state):
        raise ValueError('invalid public installation configuration')
    selection = json.loads(read_private(scratch / 'selection.json'))
    engine = {field: selection[field] for field in ('engine_id', 'context', 'platform')}
    if not state.exists():
        return data, engine, False
    entries = {entry.name for entry in state.iterdir()}
    if 'install.lock' in entries and read_private(state / 'install.lock') != b'':
        raise ValueError('public state directory contains an unrecognized installation lock')
    if fresh_preparations(state, entries) is not None:
        return data, engine, False

    public = state / 'public'
    try:
        require_private_directory(public)
        saved_config = read_private(public / 'config.json')
        saved_engine = json.loads(read_private(public / 'engine.json'))
    except FileNotFoundError as exc:
        raise ValueError('public state directory is not empty and has no prepared installation') from exc
    if saved_config != data or saved_engine != engine:
        raise ValueError('public state belongs to another configuration or Docker Engine/context/platform')
    receipt = current_receipt(state)
    assert_same_public_release(receipt, selected)
    if receipt is not None:
        settings_path = state / 'settings.json'
        settings = json.loads(read_private(settings_path))
        binding = settings['baseline'].get('mongo_volume', config['project_name'] + '_pandbox-mongo-data')
        update = receipt.get('update') or {}
        if update.get('phase') == 'restored' or binding != config['project_name'] + '_pandbox-mongo-data':
            raise ValueError('repeat installation is unavailable after switching to a restored Mongo volume')
    destination = release_root(state, selected)
    require_private_directory(destination.parent)
    if os.path.lexists(destination):
        verify_preserved_bundle(destination, scratch, selected.archive_name)
    elif not failed_desktop_preparation(state, entries, engine):
        raise ValueError('retry the original public release for this installation')
    if read_private(public / 'install.py') != read_private(scratch / 'bootstrap.py'):
        raise ValueError('existing public installation data differs from the verified release')
    return data, engine, True


def preserve_retry_bundle(destination, scratch, archive):
    """Keep the old bundle intact and publish only a complete verified retry."""
    with tempfile.TemporaryDirectory(dir=destination.parent) as staging:
        pending = Path(staging) / 'bundle'
        preserve_bundle(pending, scratch, archive)
        pending.rename(destination)
        sync_directory(destination.parent)


def prepare_public_state(state, scratch, selected, fd):
    """Preserve authenticated inputs before applying the prepared bundle."""
    require_install_lock(state, fd)
    data, engine, existing = validate_public_state(state, scratch, selected)
    public = state / 'public'
    if existing:
        destination = release_root(state, selected)
        if not os.path.lexists(destination):
            preserve_retry_bundle(destination, scratch, selected.archive_name)
        manager_identity_directory(public)
        return
    abandoned = fresh_preparations(state, {entry.name for entry in state.iterdir()})
    if abandoned is None:
        raise ValueError('public state changed before release preparation')
    for directory in abandoned:
        shutil.rmtree(directory)
    with tempfile.TemporaryDirectory(dir=state, prefix='.public-install-') as staging:
        root = Path(staging)
        protected_bytes(root / PREPARATION_MARKER, preparation_marker(state))
        pending = root / 'public'
        releases = pending / 'releases'
        private_directory(pending)
        private_directory(releases)
        manager_identity_directory(pending)
        preserve_bundle(releases / selected.manifest_sha256, scratch, selected.archive_name)
        keep_exact(pending / 'install.py', read_private(scratch / 'bootstrap.py'), 0o700)
        atomic_json(pending / 'engine.json', engine)
        keep_exact(pending / 'config.json', data)
        pending.rename(public)
        sync_directory(state)


def finish_public_state(state, scratch, selected, engine, images, fd):
    """Publish the first public deployment baseline after canonical readiness."""
    require_install_lock(state, fd)
    installation = json.loads(read_private(state / 'installation.json'))
    if (installation.get('install_stage') != 'complete' or installation.get('engine_id') != engine['engine_id']
            or installation.get('docker_context') != engine['context'] or installation.get('platform') != selected.platform
            or installation.get('state_dir') != str(state) or not isinstance(installation.get('installation_id'), str)):
        raise ValueError('completed installation does not match the selected Engine')
    if images.keys() != IMAGE_REPOSITORIES.keys() or any(not re.fullmatch(r'sha256:[a-f0-9]{64}', image) for image in images.values()):
        raise ValueError('missing exact installed image identities')
    target = release_root(state, selected)
    verify_preserved_bundle(target, scratch, selected.archive_name)
    current = dict(kind='public', version=selected.version, manifest_sha256=selected.manifest_sha256,
                   source_sha=selected.source_sha, platform=selected.platform, context=engine['context'],
                   assets_digest=selected.assets_digest, refs=selected.images, images=images, root=str(target))
    receipt = current_receipt(state)
    assert_same_public_release(receipt, selected)
    if receipt is not None:
        if (receipt.get('installation_id') != installation['installation_id'] or receipt.get('engine') != engine['engine_id']
                or receipt['current'] != current):
            raise ValueError('public installation receipt changed')
    else:
        receipt = dict(schema=1, installation_id=installation['installation_id'], engine=engine['engine_id'],
                       current=current, rollback=None, update=None)
        atomic_json(state / 'deployment.json', receipt)
    publish_manager_identity(state, receipt)
