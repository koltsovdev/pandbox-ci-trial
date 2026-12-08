#!/bin/bash
set -eu
dir=${0%/*}
read -r docker < "$dir/docker-path"
if [[ ${1:-} == info && ${3:-} == '{{json .}}' && -f $dir/one-cpu ]]; then
  set -o pipefail
  "$docker" "$@" | sed -E 's/"NCPU":[0-9]+/"NCPU":1/'
  exit
fi
args=("$@")
kind= cidfile= name= entrypoint=
case ${1:-} in
  run|create)
    for ((i=1; i<${#args[@]}; i++)); do
      case ${args[i]} in
        --name) name=${args[i+1]} ;;
        --cidfile) cidfile=${args[i+1]} ;;
        --entrypoint) entrypoint=$i; break ;;
      esac
    done
    if [[ -n $entrypoint && -n $cidfile ]]; then
      case $name in
        pandbox-tool-capability-*) kind=capability ;;
        pandbox-tool-smoke-*)
          kind=ordinary
          if [[ ${args[entrypoint+7]:-} == /opt/pandbox/runtime/process-profile-exec.mjs ]]; then kind=workspace; fi
          ;;
      esac
    fi
    if [[ -n $kind ]]; then
      # Keep the real create/run options and payload, wrapping only the test
      # entrypoint so even a version check that exits instantly leaves a sample.
      script=$(< "$dir/sample")$'\n'$(< "$dir/run-and-sample")
      args=("${args[@]:0:entrypoint}" --entrypoint /bin/sh "${args[entrypoint+2]}"
        -c "$script" sample "${args[entrypoint+1]}" "${args[@]:entrypoint+3}")
    fi
    ;;
  start)
    if [[ ${2:-} == --attach && ${3:-} == pandbox-tool-capability-* ]]; then
      kind=capability
      name=$3
    fi
    ;;
esac
if [[ -z $kind || $1 == create ]]; then exec "$docker" "${args[@]}"; fi

out=$(mktemp "$dir/output.XXXXXX")
trap 'rm -f "$out"' EXIT
status=0
"$docker" "${args[@]}" > "$out" 2>&1 || status=$?
cat "$out"
if [[ -n $cidfile ]]; then
  read -r name < "$cidfile" || true
fi
host=$("$docker" inspect --format '{{.HostConfig.NanoCpus}} {{.HostConfig.CpuShares}} {{.HostConfig.Memory}} {{.HostConfig.MemorySwap}} {{.HostConfig.PidsLimit}}' "$name")
sample=$("$docker" logs "$name" 2>&1 | sed -n 's/^PANDBOX_PREPARATION_CGROUP //p')
printf '%s %s | %s\n' "$kind" "$host" "$sample" >> "$dir/receipts"
exit "$status"
