package preparationlimits

import (
	"fmt"
	"strconv"
	"strings"
)

type Events struct {
	PIDDenials uint64
	OOMKills   uint64
	OOMKilled  bool
}

func (after Events) Since(before Events) Events {
	return Events{
		PIDDenials: after.PIDDenials - min(after.PIDDenials, before.PIDDenials),
		OOMKills:   after.OOMKills - min(after.OOMKills, before.OOMKills),
		OOMKilled:  after.OOMKilled && !before.OOMKilled,
	}
}

func (e Events) Failure() (code, message string) {
	switch {
	case e.OOMKilled || e.OOMKills > 0:
		return "preparation_memory_limit", "Environment verification exceeded its memory limit."
	case e.PIDDenials > 0:
		return "preparation_pid_limit", "Environment verification reached its process and thread limit."
	default:
		return "", ""
	}
}

// These reads use shell builtins so they can still run when the cgroup will
// not admit an additional process. Missing files leave no counter evidence.
const readEvents = `pandbox_preparation_events() {
  pandbox_pids= pandbox_oom=
  if [ -r /sys/fs/cgroup/pids.events ]; then
    while read -r key count; do
      if [ "$key" = max ]; then pandbox_pids=$count; break; fi
    done < /sys/fs/cgroup/pids.events
  fi
  if [ -r /sys/fs/cgroup/memory.events ]; then
    while read -r key count; do
      if [ "$key" = oom_kill ]; then pandbox_oom=$count; break; fi
    done < /sys/fs/cgroup/memory.events
  fi
}
`

const ReadEventsCommand = readEvents + `pandbox_preparation_events
printf '%s %s\n' "$pandbox_pids" "$pandbox_oom"`

const EvidenceNonceEnv = "PANDBOX_PREPARATION_EVIDENCE_NONCE"
const evidencePrefix = "PANDBOX_PREPARATION_EVENTS "
const cpuEvidencePrefix = "PANDBOX_PREPARATION_CPU "

type CPUCounters struct {
	Usage, Periods, ThrottledPeriods, Throttled uint64
}

func (after CPUCounters) Since(before CPUCounters) (CPUCounters, bool) {
	if after.Usage < before.Usage || after.Periods < before.Periods ||
		after.ThrottledPeriods < before.ThrottledPeriods || after.Throttled < before.Throttled {
		return CPUCounters{}, false
	}
	return CPUCounters{after.Usage - before.Usage, after.Periods - before.Periods,
		after.ThrottledPeriods - before.ThrottledPeriods, after.Throttled - before.Throttled}, true
}

const readCPU = `pandbox_preparation_cpu() {
  pandbox_usage= pandbox_periods= pandbox_throttled= pandbox_throttled_usec=
  if [ -r /sys/fs/cgroup/cpu.stat ]; then
    while read -r key count; do
      case "$key" in
        usage_usec) pandbox_usage=$count ;;
        nr_periods) pandbox_periods=$count ;;
        nr_throttled) pandbox_throttled=$count ;;
        throttled_usec) pandbox_throttled_usec=$count ;;
      esac
    done 2>/dev/null < /sys/fs/cgroup/cpu.stat || :
  fi
}
`

const observeStart = `pandbox_nonce=$PANDBOX_PREPARATION_EVIDENCE_NONCE
unset PANDBOX_PREPARATION_EVIDENCE_NONCE
pandbox_preparation_events
pandbox_pids_before=$pandbox_pids pandbox_oom_before=$pandbox_oom
`
const observeRun = `pandbox_exit=0
"$@" || pandbox_exit=$?
pandbox_preparation_events
printf '\n` + evidencePrefix + `%s %s %s %s %s\n' "$pandbox_nonce" "$pandbox_pids_before" "$pandbox_oom_before" "$pandbox_pids" "$pandbox_oom"
`

// ObserveCommand wraps a worker verification and preserves its exit status.
// The final receipt names only counters from this command's own cgroup.
const ObserveCommand = readEvents + observeStart + observeRun + `exit "$pandbox_exit"`

// ObserveCPUCommand also takes optional cgroup v2 samples around the child.
const ObserveCPUCommand = readEvents + readCPU + observeStart + `pandbox_preparation_cpu
pandbox_cpu_before="$pandbox_usage $pandbox_periods $pandbox_throttled $pandbox_throttled_usec"
` + observeRun + `pandbox_preparation_cpu
printf '\n` + cpuEvidencePrefix + `%s %s %s %s %s %s\n' "$pandbox_nonce" "$pandbox_cpu_before" "$pandbox_usage" "$pandbox_periods" "$pandbox_throttled" "$pandbox_throttled_usec"
exit "$pandbox_exit"`

func ParseEvents(output string) (Events, error) {
	fields := strings.Fields(output)
	if len(fields) != 2 {
		return Events{}, fmt.Errorf("incomplete preparation resource counters")
	}
	pids, pidErr := strconv.ParseUint(fields[0], 10, 64)
	oom, oomErr := strconv.ParseUint(fields[1], 10, 64)
	if pidErr != nil || oomErr != nil {
		return Events{}, fmt.Errorf("invalid preparation resource counters")
	}
	return Events{PIDDenials: pids, OOMKills: oom}, nil
}

func evidenceFields(output, prefix string) []string {
	var receipt string
	for line := range strings.SplitSeq(output, "\n") {
		if fields, found := strings.CutPrefix(line, prefix); found {
			// The launcher reports after its child returns.
			receipt = fields
		}
	}
	return strings.Fields(receipt)
}

func ReadEvidence(output, nonce string) Events {
	fields := evidenceFields(output, evidencePrefix+nonce+" ")
	if len(fields) != 4 {
		return Events{}
	}
	before, beforeErr := ParseEvents(strings.Join(fields[:2], " "))
	after, afterErr := ParseEvents(strings.Join(fields[2:], " "))
	if beforeErr != nil || afterErr != nil {
		return Events{}
	}
	return after.Since(before)
}

func ReadCPUEvidence(output, nonce string) (before, after CPUCounters, ok bool) {
	fields := evidenceFields(output, cpuEvidencePrefix+nonce+" ")
	counters := []*uint64{&before.Usage, &before.Periods, &before.ThrottledPeriods, &before.Throttled,
		&after.Usage, &after.Periods, &after.ThrottledPeriods, &after.Throttled}
	if len(fields) != len(counters) {
		return before, after, false
	}
	for i, counter := range counters {
		var err error
		*counter, err = strconv.ParseUint(fields[i], 10, 64)
		if err != nil {
			return before, after, false
		}
	}
	return before, after, true
}
