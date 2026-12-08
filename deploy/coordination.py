"""Shared existing Engine maintenance/deployment file leases."""
import contextlib
from datetime import datetime, timezone
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys
import time


def state_root(engine):
    return Path(os.environ.get('PANDBOX_CI_CAPACITY_DIR', '/tmp/pandbox-ci-capacity-v1')) / hashlib.sha256(engine.encode()).hexdigest()[:32]


def _event(event, kind, mode, **fields):
    record = dict(event=event, lock=kind, mode=mode, **fields)
    for variable, key in (('CI_RUNNER_ID', 'runner_id'), ('CI_PROJECT_ID', 'project_id'),
                          ('CI_PIPELINE_ID', 'pipeline_id'), ('CI_JOB_ID', 'job_id'),
                          ('PANDBOX_CI_ENGINE_ID', 'engine_id')):
        if os.environ.get(variable):
            record[key] = os.environ[variable]
    print(json.dumps(record, sort_keys=True), file=sys.stderr, flush=True)
    _local_event(record)


def _local_event(record):
    # Existing user Telegraf can tail this bounded user-owned JSON log.
    # No root, ASL rule, subprocess, credentials or arbitrary message.
    # A failed diagnostic sink must never fail a production lock/workload.
    if sys.platform != 'darwin' or os.environ.get('CI') != 'true':
        return
    try:
        if (record.get('event') not in ('production_lock_wait', 'production_lock_acquired', 'production_lock_released')
                or record.get('lock') not in ('production-admission', 'maintenance', 'deployment')
                or record.get('mode') not in ('shared', 'exclusive')):
            return
        safe = {name: record[name] for name in ('event', 'lock', 'mode')}
        safe['time'] = datetime.now(timezone.utc).isoformat(timespec='milliseconds').replace('+00:00', 'Z')
        for name in ('wait_ms', 'held_ms'):
            if type(record.get(name)) is int and record[name] >= 0:
                safe[name] = record[name]
        for name in ('runner_id', 'project_id', 'pipeline_id', 'job_id'):
            if isinstance(record.get(name), str) and re.fullmatch(r'[0-9]{1,20}', record[name]):
                safe[name] = record[name]
        if isinstance(record.get('engine_id'), str) and re.fullmatch(
                r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}', record['engine_id']):
            safe['engine_id'] = record['engine_id']
        _append_event(safe)
    except Exception:
        pass


def _log_open(path):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_APPEND | os.O_NOFOLLOW, 0o600)
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode) or info.st_uid != os.geteuid() or info.st_nlink != 1:
            raise ValueError('private log file required')
        os.fchmod(fd, 0o600)
        return fd
    except BaseException:
        os.close(fd)
        raise


def _append_event(record):
    directory = Path.home()/'Library/Logs/pandbox-ci'
    directory.mkdir(parents=True, exist_ok=True, mode=0o700)
    info = directory.lstat()
    if not stat.S_ISDIR(info.st_mode) or info.st_uid != os.geteuid():
        raise ValueError('private log directory required')
    directory.chmod(0o700)
    # A native log-only lock bounds append+rotation across CI processes. It
    # never waits, participates in admission or owns workload reservations.
    lock = _log_open(directory/'native.lock')
    try:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        path, backup = directory/'native.jsonl', directory/'native.jsonl.1'
        line = (json.dumps(record, sort_keys=True)+'\n').encode('utf-8')
        fd = _log_open(path)
        try:
            if os.fstat(fd).st_size + len(line) > 5 * 1024 * 1024:
                if backup.exists() or backup.is_symlink():
                    checked = _log_open(backup)
                    os.close(checked)
                os.replace(path, backup)
                os.close(fd)
                fd = None
                fd = _log_open(path)
            os.write(fd, line)
        finally:
            if fd is not None:
                os.close(fd)
    finally:
        os.close(lock)


@contextlib.contextmanager
def _acquired(stream, exclusive, wait, kind):
    mode = 'exclusive' if exclusive else 'shared'
    started = time.monotonic()
    operation = fcntl.LOCK_EX if exclusive else fcntl.LOCK_SH
    try:
        fcntl.flock(stream, operation | fcntl.LOCK_NB)
    except BlockingIOError:
        if not wait:
            raise
        _event('production_lock_wait', kind, mode)
        # Native kernel wait, not job retry or a second admission controller.
        # GitLab's existing job deadline/cancellation also bounds this wait.
        fcntl.flock(stream, operation)
    acquired = time.monotonic()
    if wait:
        _event('production_lock_acquired', kind, mode, wait_ms=round((acquired-started)*1000))
    try:
        yield
    finally:
        if wait:
            _event('production_lock_released', kind, mode, held_ms=round((time.monotonic()-acquired)*1000))


@contextlib.contextmanager
def _export(values):
    previous = {name: os.environ.get(name) for name in values}
    for name, value in values.items():
        os.environ[name] = str(value)
        if name.endswith('_FD'):
            os.set_inheritable(int(value), True)
    try:
        yield
    finally:
        for name, value in previous.items():
            if value is None:
                os.environ.pop(name, None)
            else:
                os.environ[name] = value


def _same_file(fd, path):
    return (os.fstat(fd).st_dev, os.fstat(fd).st_ino) == (path.stat().st_dev, path.stat().st_ino)


def exclusive_lease_held(fd, path):
    """Prove the existing descriptor holds the lock on the current path."""
    try:
        with path.open('r+b') as probe:
            if path.is_symlink() or not _same_file(fd, path) or not _same_file(probe.fileno(), path):
                return False
            try:
                fcntl.flock(probe, fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                return True
            return False
    except OSError:
        return False


@contextlib.contextmanager
def maintenance_lock(root, exclusive=False, wait=False):
    root.mkdir(parents=True, exist_ok=True)
    path = root / 'maintenance.lock'
    inherited = os.environ.get('PANDBOX_MAINTENANCE_LEASE_FD')
    if inherited:
        fd = int(inherited)
        if not _same_file(fd, path):
            raise ValueError('foreign maintenance lease')
        mode = os.environ.get('PANDBOX_MAINTENANCE_LEASE_MODE', 'shared')
        if mode not in ('shared', 'exclusive') or exclusive and mode != 'exclusive':
            # Upgrading SH releases the old lock on BSD. Never attempt it.
            raise ValueError('maintenance lease cannot be upgraded')
        with os.fdopen(os.dup(fd), 'a') as stream:
            yield stream
    else:
        with path.open('a') as stream:
            with _acquired(stream, exclusive, wait, 'maintenance'):
                yield stream


@contextlib.contextmanager
def _file_lease(root, filename, inherited_name, wait):
    root.mkdir(parents=True, exist_ok=True)
    path = root / filename
    inherited = os.environ.get(inherited_name)
    if inherited:
        fd = int(inherited)
        if not _same_file(fd, path):
            raise ValueError('foreign production lease')
        yield fd
    else:
        with path.open('a') as stream:
            with _acquired(stream, True, wait, filename.removesuffix('.lock')):
                yield stream.fileno()


def deployment_lock(root, wait=False):
    return _file_lease(root, 'deployment.lock', 'PANDBOX_DEPLOY_LEASE_FD', wait)


def admission_lock(root, wait=False):
    # Separate from the legacy transaction lock: old builds may need that
    # transaction lock while a new deployment waits for maintenance EX.
    return _file_lease(root, 'production-admission.lock', 'PANDBOX_PRODUCTION_GATE_FD', wait)


@contextlib.contextmanager
def build_lease(root, wait=True):
    """Enter through the writer turnstile, retain only maintenance SH."""
    if os.environ.get('PANDBOX_MAINTENANCE_LEASE_FD'):
        with maintenance_lock(root) as stream:
            yield stream
        return
    with contextlib.ExitStack() as held:
        with admission_lock(root, wait=wait):
            stream = held.enter_context(maintenance_lock(root, wait=wait))
        with _export({'PANDBOX_MAINTENANCE_LEASE_FD': stream.fileno(),
                      'PANDBOX_MAINTENANCE_LEASE_MODE': 'shared'}):
            yield stream


@contextlib.contextmanager
def deployment_lease(root, wait=True):
    """Writer turnstile precedes maintenance EX; no reader-to-writer upgrade."""
    with admission_lock(root, wait=wait) as gate:
        with maintenance_lock(root, exclusive=True, wait=wait) as stream:
            with deployment_lock(root, wait=wait) as fd:
                with _export({'PANDBOX_PRODUCTION_GATE_FD': gate,
                              'PANDBOX_DEPLOY_LEASE_FD': fd,
                              'PANDBOX_MAINTENANCE_LEASE_FD': stream.fileno(),
                              'PANDBOX_MAINTENANCE_LEASE_MODE': 'exclusive'}):
                    yield stream, fd


def inherited_lease_fds():
    """Carry only explicit coordination leases through subprocess boundaries."""
    fds = tuple(sorted({int(os.environ[name]) for name in
                        ('PANDBOX_MAINTENANCE_LEASE_FD', 'PANDBOX_DEPLOY_LEASE_FD', 'PANDBOX_PRODUCTION_GATE_FD')
                        if os.environ.get(name)}))
    for fd in fds:
        os.fstat(fd)  # A stale descriptor must fail before dispatch.
    return fds
