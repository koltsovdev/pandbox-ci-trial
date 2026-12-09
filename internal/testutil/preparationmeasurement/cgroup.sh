read_cgroup_sample() {
  cd /sys/fs/cgroup
  read -r cpu_quota cpu_period < cpu.max
  read -r memory < memory.max
  swap=unavailable
  if [ -r memory.swap.max ]; then read -r swap < memory.swap.max; fi
  read -r pids < pids.max
  read -r memory_peak < memory.peak
  pids_source=kernel
  if [ -r pids.peak ]; then
    read -r pids_peak < pids.peak
  else
    pids_source=sampled
    read -r pids_current < pids.current
    pids_peak=${pids_peak:-0}
    if [ "$pids_current" -gt "$pids_peak" ]; then pids_peak=$pids_current; fi
  fi
  while read -r stat value; do
    case $stat in
      usage_usec) cpu_usage=$value ;;
      throttled_usec) throttled=$value ;;
    esac
  done < cpu.stat
  printf '%s %s %s %s %s %s %s %s %s %s\n' "$cpu_quota" "$cpu_period" "$memory" "$swap" "$pids" "$memory_peak" "$pids_peak" "$cpu_usage" "$pids_source" "${throttled:-0}"
}
