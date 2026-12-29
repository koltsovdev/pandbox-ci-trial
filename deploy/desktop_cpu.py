"""Add trusted Mac capacity to the runtime services at launch."""
from functools import lru_cache
import json
import subprocess
import sys

from update_diagnostics import Refusal

SYSCTL = '/usr/sbin/sysctl'
SYSCTL_TIMEOUT_SECONDS = 3
# hw.physicalcpu is a positive decimal count; six digits bound a sane value.
MAX_CPU_COUNT_DIGITS = 6


@lru_cache(maxsize=1)
def mac_physical_cpus():
    """One observation per installer invocation, shared by both services."""
    if sys.platform != 'darwin':
        return ''
    try:
        value = subprocess.check_output([SYSCTL, '-n', 'hw.physicalcpu'],
                                        timeout=SYSCTL_TIMEOUT_SECONDS, text=True).strip()
    except (OSError, subprocess.SubprocessError) as error:
        raise Refusal('could not read physical Mac CPU count') from error
    if not value.isascii() or not value.isdecimal() or value.startswith('0') or len(value) > MAX_CPU_COUNT_DIGITS:
        raise Refusal('invalid physical Mac CPU count')
    return value


def service_overrides(cores):
    if not cores:
        return {}
    return {service: {'environment': {'PANDBOX_MAC_PHYSICAL_CPUS': cores}}
            for service in ('pandbox', 'tool-worker')}


if __name__ == '__main__':
    try:
        services = service_overrides(mac_physical_cpus())
        if not services:
            sys.exit('Mac CPU observation requires a local Mac')
        print(json.dumps({'services': services}))
    except Refusal as error:
        sys.exit(str(error))
