#!/usr/bin/env bash
set -euo pipefail

# management uses the guest agent, not a guest-accessible host service or SSH.
[[ $EUID == 0 && $# -gt 0 ]] || { echo 'usage: sudo guest-exec [--stdin] COMMAND [ARG...]' >&2; exit 1; }
input=
if [[ $1 == --stdin ]]; then
  shift
  input=$(base64 -w0)
fi
[[ $# -gt 0 ]] || exit 1
payload=$(jq -cn --arg input "$input" --args \
  '{execute:"guest-exec",arguments:{path:$ARGS.positional[0],arg:$ARGS.positional[1:],"capture-output":true,"input-data":$input}}' -- "$@")
pid=$(virsh -c qemu:///system qemu-agent-command hub-tnl-ci "$payload" | jq -er '.return.pid')
deadline=$((SECONDS + 1800))
while ((SECONDS < deadline)); do
  status=$(virsh -c qemu:///system qemu-agent-command hub-tnl-ci \
    "{\"execute\":\"guest-exec-status\",\"arguments\":{\"pid\":$pid}}")
  if [[ $(jq -r '.return.exited' <<< "$status") == true ]]; then
    jq -r '.return."out-data" // empty' <<< "$status" | base64 --decode
    jq -r '.return."err-data" // empty' <<< "$status" | base64 --decode >&2
    exit "$(jq -r '.return.exitcode // 1' <<< "$status")"
  fi
  sleep 1
done
echo "guest command $pid exceeded 30 minutes; inspect it through the guest agent" >&2
exit 1
