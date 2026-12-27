"""Install one persistent slice for the local systemd Docker Engine."""
import contextvars
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import time

UNITS = Path('/etc/systemd/system')
CGROUPS = Path('/sys/fs/cgroup')
MOUNT = '/run/pandbox-slice'
GIB = 1 << 30
MIB = 1 << 20
LABEL = 'io.pandbox.sandbox-slice'

# The budget matches NewResourcePoolBudget in internal/runtime. CPU values
# here are percent of one CPU, as in the systemd CPUQuota= setting.
CPU_PERCENT = 100
POOL_RESERVE_MIN_CPU_PERCENT = CPU_PERCENT  # poolReserveMinNanoCPUs
POOL_RESERVE_CPU_DIVISOR = 4                # poolReserveCPUPercent, 25 %
POOL_RESERVE_MIN_MEMORY_BYTES = 2 * GIB     # poolReserveMinMemoryBytes
POOL_RESERVE_MEMORY_DIVISOR = 5             # poolReserveMemoryPercent, 20 %
POOL_RESERVE_MAX_DIVISOR = 2                # poolReserveMaxPercent, 50 %
# The Manager's admission floors: ResourcePoolMinNanoCPUs and
# ResourcePoolMinMemoryBytes.
POOL_MIN_QUOTA_MICROSECONDS = 25_000
POOL_MIN_MEMORY_BYTES = GIB
# The slice runs at the kernel's default 100 ms period. CPUQuota= is set in
# whole percent, so a quota is a multiple of 1 % of that period.
CPU_PERIOD_MICROSECONDS = 100_000
CPU_QUOTA_STEP_MICROSECONDS = CPU_PERIOD_MICROSECONDS // CPU_PERCENT
SYSTEMCTL_TIMEOUT_SECONDS = 10
# A write or an activation starts only with time for daemon-reload, enable
# and the read-back left, so it is not cut short halfway.
ACTIVATION_RESERVE_SECONDS = SYSTEMCTL_TIMEOUT_SECONDS


def local_systemd():
    # Job-owned Engines have their own parent assigned by the CI host.
    return (sys.platform == 'linux' and Path('/run/systemd/system').is_dir()
            and os.environ.get('PANDBOX_RESOURCE_MANAGED') != 'true')


def limits(info):
    """Match NewResourcePoolBudget. The Manager independently checks both values."""
    cores, memory = info['NCPU'], info['MemTotal']
    if type(cores) is not int or type(memory) is not int or cores < 1 or memory <= 0:
        raise ValueError('Docker capacity is unknown')
    cpu = cores * CPU_PERCENT
    cpu -= min(cpu // POOL_RESERVE_MAX_DIVISOR,
               max(POOL_RESERVE_MIN_CPU_PERCENT, cpu // POOL_RESERVE_CPU_DIVISOR))
    memory -= min(memory // POOL_RESERVE_MAX_DIVISOR,
                  max(POOL_RESERVE_MIN_MEMORY_BYTES, memory // POOL_RESERVE_MEMORY_DIVISOR))
    return cpu, memory // MIB * MIB


class SystemctlError(ValueError):
    """A systemctl call failed. The message names only the verb and its outcome."""

    def __init__(self, verb, reason, detail=''):
        self.verb, self.reason = verb, reason
        super().__init__(f'systemctl {verb} {detail or reason}')


# A caller's monotonic deadline for all systemctl calls of one preparation.
# Each call gets at most the time that remains, so the calls together never
# use more than the caller's budget.
DEADLINE = contextvars.ContextVar('systemctl_deadline', default=None)


def control(*args):
    # systemctl output is not checked here: keep it out of the reason.
    verb = args[0]
    timeout, clipped = SYSTEMCTL_TIMEOUT_SECONDS, False
    deadline = DEADLINE.get()
    if deadline is not None:
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise SystemctlError(verb, 'deadline', 'was not started: the deadline has passed')
        timeout, clipped = min(timeout, remaining), remaining < timeout
    try:
        return subprocess.run(['systemctl', *args], timeout=timeout, capture_output=True,
                              text=True, check=True).stdout.strip()
    except subprocess.CalledProcessError as error:
        raise SystemctlError(verb, 'failed', f'failed with exit status {error.returncode}') from None
    except subprocess.TimeoutExpired:
        if clipped:
            raise SystemctlError(verb, 'deadline', 'timed out at the deadline') from None
        raise SystemctlError(verb, 'timed out') from None
    except OSError:
        raise SystemctlError(verb, 'could not run') from None


def slice_name(installation):
    if not re.fullmatch('[a-f0-9]{32}', installation):
        raise ValueError('invalid installation ID')
    return 'pandbox' + installation + '.slice'


def mounted(manager):
    return any(item.get('Destination') == MOUNT for item in manager.get('Mounts', []))


def bindings(installation):
    # Derive the only allowed path locally, also on rollback. Compose refuses
    # a missing cgroup instead of creating an ordinary directory in its place.
    mount = dict(type='bind', source=str(CGROUPS / slice_name(installation)), target=MOUNT,
                 read_only=True, bind=dict(create_host_path=False))
    return {service: dict(volumes=[mount]) for service in ('pandbox', 'tool-worker')}


class BusySlice(ValueError):
    """A new host budget would require resizing an occupied slice."""


def quota(cpu):
    return cpu * CPU_QUOTA_STEP_MICROSECONDS


def keep_running_limits(group, unit, cpu, memory):
    # Keep the existing unit only when Docker gained capacity and its live
    # limits still agree with the installed unit. Use the Go admission floors.
    live_quota, period = (group / 'cpu.max').read_text().split()
    limit = (group / 'memory.max').read_text().strip()
    return (period == str(CPU_PERIOD_MICROSECONDS) and live_quota.isdecimal()
            and POOL_MIN_QUOTA_MICROSECONDS <= int(live_quota) <= quota(cpu)
            and int(live_quota) % CPU_QUOTA_STEP_MICROSECONDS == 0
            and f'CPUQuota={int(live_quota) // CPU_QUOTA_STEP_MICROSECONDS}%' in unit.splitlines()
            and limit.isdecimal() and POOL_MIN_MEMORY_BYTES <= int(limit) <= memory
            and f'MemoryMax={limit}' in unit.splitlines()
            and (group / 'memory.swap.max').read_text().strip() == '0')


def applies(info):
    """Whether this Engine runs sandboxes under a local systemd slice."""
    if not local_systemd() or info['CgroupDriver'] != 'systemd' or info['CgroupVersion'] != '2':
        return False
    if 'name=rootless' in (info.get('SecurityOptions') or []):
        raise ValueError('the sandbox slice requires a rootful Docker Engine')
    return True


def header(installation):
    return '# Pandbox sandbox pool ' + installation + '\n'


def unit_content(installation, cpu, memory):
    return header(installation) + f'''[Unit]
Description=Pandbox sandbox pool {installation}
Before=docker.service

[Slice]
CPUQuota={cpu}%
CPUQuotaPeriodSec=100ms
MemoryMax={memory}
MemorySwapMax=0
TasksAccounting=yes

[Install]
WantedBy=multi-user.target
'''


def installed_unit(installation, name, group, unit):
    """The installed content of this installation's own unit, or '' when the name is free."""
    if unit.is_symlink() or unit.exists() and not unit.is_file():
        raise ValueError('unexpected systemd unit path')
    if not unit.exists():
        if group.exists() or name in control('list-unit-files', '--type=slice', '--no-legend', '--no-pager').split():
            raise ValueError('the sandbox slice name is already in use')
        return ''
    existing = unit.read_text()
    status = unit.stat()
    if not existing.startswith(header(installation)) or status.st_uid != os.geteuid() or status.st_mode & 0o022:
        raise ValueError('refusing to replace an unmanaged systemd unit')
    return existing


def show(name, prop):
    return control('show', name, '--property=' + prop, '--value')


def populated(group):
    return group.exists() and 'populated 0' not in (group / 'cgroup.events').read_text().splitlines()


def running_unit_kept(name, group, existing, cpu, memory):
    """Whether occupied sandboxes may keep the installed, smaller limits."""
    return (keep_running_limits(group, existing, cpu, memory)
            and show(name, 'ControlGroup') == '/' + name
            and show(name, 'UnitFileState') == 'enabled'
            and show(name, 'NeedDaemonReload') == 'no')


def write_unit(unit, content):
    # Durable replace: the unit is complete on disk before it takes the name,
    # and the new name survives a crash once the directory is synced.
    temporary = None
    try:
        with tempfile.NamedTemporaryFile(dir=unit.parent, mode='w', prefix='.' + unit.name + '.',
                                         delete=False) as handle:
            temporary = handle.name
            handle.write(content)
            handle.flush()
            os.fchmod(handle.fileno(), 0o644)
            os.fsync(handle.fileno())
        os.replace(temporary, unit)
        temporary = None
    finally:
        if temporary is not None:
            Path(temporary).unlink(missing_ok=True)
    directory = os.open(unit.parent, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(directory)
    finally:
        os.close(directory)


def live_limits(group, cpu, memory):
    """Whether the cgroup runs exactly the unit's CPU, period, memory and swap limits."""
    return ((group / 'cpu.max').read_text().split() == [str(quota(cpu)), str(CPU_PERIOD_MICROSECONDS)]
            and (group / 'memory.max').read_text().strip() == str(memory)
            and (group / 'memory.swap.max').read_text().strip() == '0')


def require_activation_time():
    deadline = DEADLINE.get()
    if deadline is not None and deadline - time.monotonic() < ACTIVATION_RESERVE_SECONDS:
        raise SystemctlError('daemon-reload', 'deadline', 'was not started: too little time remains to activate the unit')


def needs_activation(name, group, changed):
    # Retrying after a lost response must complete activation. Ordinary
    # updates only read the running slice and never reload other units.
    return (changed or not group.exists() or show(name, 'UnitFileState') != 'enabled'
            or show(name, 'NeedDaemonReload') != 'no')


def activate(name):
    control('daemon-reload')
    control('enable', '--now', name)


def verify_limits(name, group, cpu, memory):
    if show(name, 'ControlGroup') != '/' + name or not live_limits(group, cpu, memory):
        raise ValueError('systemd did not apply the sandbox pool limits')


def prepare(installation, info, *, apply=True, deadline=None):
    """Return the slice overlay for both services, or {} when no slice is used.

    With apply=False this takes the same decision and raises the same
    refusals, but only reads: it never writes or activates the unit, so a
    check before services stop cannot race with a sandbox starting.
    deadline is a time.monotonic() value that bounds every systemctl call;
    running out of it is a SystemctlError with the reason 'deadline'.
    """
    token = DEADLINE.set(deadline)
    try:
        return decide(installation, info, apply)
    finally:
        DEADLINE.reset(token)


def decide(installation, info, apply):
    if not applies(info):
        return {}
    name = slice_name(installation)
    group, unit = CGROUPS / name, UNITS / name
    cpu, memory = limits(info)
    if memory < POOL_MIN_MEMORY_BYTES:
        if unit.exists():
            raise ValueError('Docker no longer has enough memory for the installed slice')
        return {}
    content = unit_content(installation, cpu, memory)
    existing = installed_unit(installation, name, group, unit)
    changed = existing != content
    occupied = populated(group)
    if changed and occupied:
        if running_unit_kept(name, group, existing, cpu, memory):
            return bindings(installation)
        raise BusySlice('close sandboxes and wait for tool preparation before resizing the slice')
    activation = needs_activation(name, group, changed)
    # The file may already be the target after an interrupted change while
    # the occupied slice still runs other limits. Never reload over them.
    if activation and occupied and not live_limits(group, cpu, memory):
        raise BusySlice('close sandboxes and wait for tool preparation before resizing the slice')
    if apply and (changed or activation):
        require_activation_time()
        if changed:
            write_unit(unit, content)
        if activation:
            activate(name)
    if apply or not activation:
        verify_limits(name, group, cpu, memory)
    return bindings(installation)


def cli_deadline(args):
    """--seconds N gives the remaining budget of the caller, which has no monotonic clock to share."""
    if args[:1] != ['--seconds']:
        return None, args
    seconds = float(args[1])
    if not seconds > 0:
        raise ValueError('no time remains for the sandbox slice')
    return time.monotonic() + seconds, args[2:]


if __name__ == '__main__':
    try:
        info = json.load(sys.stdin)
        deadline, args = cli_deadline(sys.argv[1:])
        # --applies only answers whether the slice is used. --check takes the
        # whole decision without changing the unit; both run before any stop.
        if args[0] == '--applies':
            print('true' if applies(info) else 'false')
            sys.exit(0)
        check = args[0] == '--check'
        overlay = prepare(args[1 if check else 0], info, apply=not check, deadline=deadline)
        if overlay:
            print(json.dumps(dict(services=overlay)))
    except (KeyError, TypeError, OSError, ValueError, subprocess.SubprocessError) as error:
        message = 'Could not prepare the Pandbox systemd slice: ' + str(error)
        # A spent budget exits as timeout(1) does, so the caller names it once.
        if getattr(error, 'reason', None) == 'deadline':
            print(message, file=sys.stderr)
            sys.exit(124)
        sys.exit(message)
