"$@" &
payload=$!
if [ ! -r /sys/fs/cgroup/pids.peak ]; then
  pids_peak=0
  while kill -0 "$payload" 2>/dev/null; do
    read -r pids_current < /sys/fs/cgroup/pids.current
    if [ "$pids_current" -gt "$pids_peak" ]; then pids_peak=$pids_current; fi
    sleep 0.02
  done
fi
status=0
wait "$payload" || status=$?
sample=$(read_cgroup_sample) || exit 1
printf 'PANDBOX_PREPARATION_CGROUP %s\n' "$sample"
exit "$status"
